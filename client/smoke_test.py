#!/usr/bin/env python3
"""Local end-to-end smoke test (no microphone or speaker required).

Pipeline, all real: edge-tts voice input -> ffmpeg WAV -> VAD + 
faster-whisper STT (via jarvis_core) -> WebSocket -> local Go server
-> Ollama (muse_512k) -> streamed answer -> edge-tts voice output.

The wake-word/mic stage is bypassed on purpose: synthesized speech is
fed directly as PCM frames, exactly as the client feeds mic frames.
Run with the venv from setup.sh:

    client/venv/bin/python client/smoke_test.py

Exits 0 on PASS, 1 on any failed assertion. Starts and stops its own
Go server on --port (default 18080).
"""

import argparse
import asyncio
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
import wave

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import jarvis_core as core  # noqa: E402


def run(cmd, **kwargs):
    print("+", " ".join(cmd))
    subprocess.run(cmd, check=True, **kwargs)


def synthesize(text, path, voice="en-US-GuyNeural"):
    import edge_tts
    asyncio.run(edge_tts.Communicate(text, voice).save(path))


def mp3_to_wav(mp3_path, wav_path):
    run(["ffmpeg", "-y", "-loglevel", "error", "-i", mp3_path,
         "-ar", "16000", "-ac", "1", "-sample_fmt", "s16", wav_path])


def read_frames(wav_path, chunk=1024):
    with wave.open(wav_path, "rb") as wav:
        frames = []
        while True:
            data = wav.readframes(chunk)
            if not data:
                break
            frames.append(data)
        return frames


async def ask(ws_url, prompt, timeout=180):
    from websockets import connect

    async with connect(ws_url) as ws:
        await ws.send(json.dumps({"type": "prompt", "content": prompt}))
        out = ""
        while True:
            data = json.loads(await asyncio.wait_for(ws.recv(), timeout=timeout))
            if data.get("type") == "response_done":
                return out
            if data.get("type") == "response_token":
                out += data.get("content", "")


def wait_health(port, timeout=30):
    import urllib.request
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(f"http://localhost:{port}/health", timeout=2) as resp:
                if resp.status == 200:
                    return True
        except Exception:
            time.sleep(0.5)
    return False


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--phrase", default="Tell me a short joke about robots.")
    parser.add_argument("--model", default="muse_512k")
    parser.add_argument("--stt-model", default="tiny")
    parser.add_argument("--port", type=int, default=18080)
    args = parser.parse_args()

    if not shutil.which("ffmpeg"):
        sys.exit("ffmpeg is required for the smoke test")
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    workdir = tempfile.mkdtemp(prefix="jarvis-smoke-")
    print(f"workdir: {workdir}")

    # 1. Build and start the Go backend.
    binary = os.path.join(workdir, "jarvis-server")
    run(["go", "build", "-o", binary, "."], cwd=os.path.join(root, "server"))
    env = dict(os.environ, OLLAMA_MODEL=args.model,
               OLLAMA_ENDPOINT="http://localhost:11434",
               JARVIS_PORT=f":{args.port}")
    server = subprocess.Popen([binary], env=env,
                              stdout=open(os.path.join(workdir, "server.log"), "w"),
                              stderr=subprocess.STDOUT)
    try:
        assert wait_health(args.port), "Go server did not become healthy"
        print("[ok] Go server healthy")

        # 2. Synthesize voice input, convert to 16 kHz mono WAV.
        voice_in = os.path.join(workdir, "input.mp3")
        wav_in = os.path.join(workdir, "input.wav")
        synthesize(args.phrase, voice_in)
        mp3_to_wav(voice_in, wav_in)
        frames = read_frames(wav_in)
        assert frames, "no audio frames in synthesized input"

        # 3. VAD sees speech; faster-whisper transcribes via jarvis_core.
        vad = core.EnergyVAD(rms_threshold=500, silence_duration=1.0, max_duration=10.0)
        vad.start(0.0)
        for i, frame in enumerate(frames):
            vad.update(frame, i * 0.064)
        assert vad.speech_seen, "VAD saw no speech in synthesized input"
        from faster_whisper import WhisperModel
        model = WhisperModel(args.stt_model, device="cpu", compute_type="int8")
        transcript = core.transcribe_frames(model, frames, 16000)
        print(f"[ok] transcript: {transcript!r}")
        assert transcript.strip(), "empty transcript"
        for word in ("joke", "robot"):
            assert word in transcript.lower(), f"transcript missing {word!r}"

        # 4. Send the transcript to the Go server; check the LLM answer.
        ws_url = f"ws://localhost:{args.port}/ws"
        answer = asyncio.run(ask(ws_url, transcript))
        print(f"[ok] LLM answer: {answer!r}")
        assert len(answer.strip()) > 20, "LLM answer too short"
        assert "encountered an error" not in answer.lower(), answer

        # 5. Math tool on the same server (no LLM round-trip).
        math = asyncio.run(ask(ws_url, "What is 6 * 7?"))
        print(f"[ok] tool answer: {math!r}")
        assert math.strip() == "The answer is 42.", math

        # 6. Speak the answer back (file only: no sound card on this host).
        voice_out = os.path.join(workdir, "output.mp3")
        synthesize(answer, voice_out)
        assert os.path.getsize(voice_out) > 1000, "voice output file too small"
        probe = subprocess.run(["ffprobe", "-hide_banner", "-i", voice_out],
                               capture_output=True, text=True)
        assert "Duration:" in probe.stderr, probe.stderr
        print("[ok] voice output synthesized and decodable")

        print("SMOKE PASS")
    finally:
        server.terminate()
        try:
            server.wait(timeout=10)
        except subprocess.TimeoutExpired:
            server.kill()
    return 0


if __name__ == "__main__":
    sys.exit(main())
