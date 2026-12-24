"""Jarvis thin client: wake word -> STT -> WebSocket -> streaming TTS.

Heavy dependencies (openwakeword, faster-whisper, PyAudio, edge-tts,
websockets) are imported lazily inside the methods that need them, so
`jarvis_core` and its tests run without any audio hardware installed.
"""

import asyncio
import contextlib
import fcntl
import os
import queue
import signal
import shutil
import subprocess
import sys
import threading
import time
import uuid
import warnings

from jarvis_core import (
    ClientConfig,
    SentenceBuffer,
    encode_prompt,
    parse_config,
    parse_message,
    clean_spoken_text,
    has_cjk,
    split_by_script,
    combine_prompts,
    normalize_language,
    edge_voice_for,
    encode_cancel,
    encode_ping,
    espeak_voice_for,
    player_commands,
    piper_command,
    strip_wake_word,
    is_vision_prompt,
    is_ack_echo,
    is_shutdown_prompt,
    WakeWordDetector,
    espeak_command,
    resolve_piper_voice,
    MathDisplayBuffer,
    tts_engine_order,
    transcribe_frames,
    EnergyVAD,
    wakeword_registry_name,
    select_input_device,
    pcm_to_int16_array,
)

try:
    from dotenv import load_dotenv

    load_dotenv()
except ImportError:  # pragma: no cover - dotenv is in requirements.txt
    pass

from terminal_ui import StatusUI

CONFIG: ClientConfig = parse_config(os.environ)


@contextlib.contextmanager
def _silence_stderr():
    """Redirect fd 2 to /dev/null for the duration of the block.

    libasound writes its PCM probing warnings ("unable to open
    slave", "Unknown PCM ...") straight to fd 2, bypassing Python's
    logging; silencing the descriptor during PyAudio setup keeps
    them out of the terminal. No-op if the descriptor cannot be
    duplicated.
    """
    try:
        devnull = os.open(os.devnull, os.O_WRONLY)
        saved = os.dup(2)
    except OSError:
        yield
        return
    try:
        os.dup2(devnull, 2)
        yield
    finally:
        try:
            os.dup2(saved, 2)
        finally:
            os.close(saved)
            os.close(devnull)


class JarvisClient:
    def __init__(self, config=CONFIG):
        self.config = config
        # ASCII-art status display; diagnostics go to a log file so
        # the terminal only shows status art and conversation.
        self._ui = StatusUI(log_file=self.config.log_file or None)
        self._shutdown = None  # asyncio.Event, created in listen_and_process
        self._keepalive_task = None
        self._shutdown_cleaned = False
        self._closed = False
        self._active_reads = set()
        self._reads_lock = threading.Lock()
        # Callback-fed mic chunks (80 ms each). No Python thread ever
        # except the dedicated reader thread calls the blocking
        # PyAudio read() -- see _audio_reader.
        self._audio_queue = queue.Queue(maxsize=200)
        self._audio_running = False
        self._audio_stop = threading.Event()
        self._audio_reader_thread = None
        # Serializes native stream access: the reader thread's
        # blocking read() and every start/stop/close() from other
        # threads. Stopping a stream another thread is reading
        # segfaults inside libasound (see close()).
        self._stream_lock = threading.Lock()
        self._init_models()
        self._init_audio()

    def _get_stream_lock(self):
        """The native-stream lock; created lazily for bare test clients."""
        return self.__dict__.setdefault("_stream_lock", threading.Lock())

    def _log(self, message):
        """Write a diagnostic to the log file (never to the terminal).

        Safe on bare test clients built with object.__new__, which
        never ran __init__.
        """
        ui = self.__dict__.get("_ui")
        if ui is not None:
            ui.log(message)

    def _show(self, state, detail=""):
        """Update the status art; no-op on bare test clients."""
        ui = self.__dict__.get("_ui")
        if ui is not None:
            ui.show(state, detail)

    def _invalidate(self):
        """Mark the status art stale after printing conversation text.

        The art stays on screen as history; the next _show() draws a
        fresh block below the text instead of moving the cursor up
        and overwriting it. No-op on bare test clients.
        """
        ui = self.__dict__.get("_ui")
        if ui is not None:
            ui.invalidate()

    def _init_models(self):
        import openwakeword
        from faster_whisper import WhisperModel
        from openwakeword.model import Model

        registry_name = wakeword_registry_name(self.config.wake_word)
        if registry_name not in openwakeword.models:
            raise ValueError(
                f"Unknown wake word {self.config.wake_word!r}; "
                f"available: {', '.join(sorted(openwakeword.models))}"
            )
        model_path = openwakeword.models[registry_name]["model_path"]
        # predict() returns scores keyed by the ONNX file stem.
        self.wake_word_key = os.path.basename(model_path)[:-len(".onnx")]
        self._log(f"Loading wake-word model '{registry_name}' ({self.wake_word_key})...")
        with warnings.catch_warnings():
            # onnxruntime warns about unavailable providers (e.g.
            # CUDA on this CPU-only client); harmless, keep it out
            # of the terminal.
            warnings.filterwarnings("ignore", category=UserWarning)
            self.oww_model = Model(wakeword_model_paths=[model_path])
        self._log(f"Loading Whisper '{self.config.stt_model_size}' model...")
        self.stt_model = WhisperModel(self.config.stt_model_size, device="cpu", compute_type="int8")

    def _init_audio(self):
        import pyaudio

        # Open paused: _session starts the stream only after the greeting
        # handshake, otherwise stale chunks pile up in _audio_queue
        # while waiting for the server's first message.
        # One dedicated thread is the only caller of the blocking
        # stream.read(): a read blocked in libasound cannot be
        # cancelled, so close() must join that thread before touching
        # the stream (see close()). A PortAudio stream_callback was
        # tried and rejected: this PyAudio build raises SystemError
        # on Python 3.14 when a callback stream starts.
        # libasound probes several PCM configurations while
        # initialising and logs the failures to fd 2; hide them.
        with _silence_stderr():
            self.p = pyaudio.PyAudio()
            infos = [self.p.get_device_info_by_index(i) for i in range(self.p.get_device_count())]
            index = select_input_device(infos)
            self.stream = self.p.open(
                format=pyaudio.paInt16, channels=1, rate=16000,
                input=True, frames_per_buffer=1280, input_device_index=index,
                start=False,
            )
        self._log(f"Using audio input device: {infos[index]['name']}")
        if getattr(self, "_audio_reader_thread", None) is None or not self._audio_reader_thread.is_alive():
            self._audio_reader_thread = threading.Thread(
                target=self._audio_reader, name="audio-reader", daemon=True)
            self._audio_reader_thread.start()

    def _audio_reader(self):
        """Sole caller of stream.read(); pushes 80 ms chunks to _audio_queue.

        Runs until _audio_stop is set. A read error clears
        _audio_running so the async _read_chunk fails fast and the
        session's recovery path restarts the stream; this thread
        resumes reading once _start_audio sets the flag again.
        """
        while not self._audio_stop.is_set():
            if not getattr(self, "_audio_running", False):
                time.sleep(0.02)
                continue
            # Hold the stream lock for the whole blocking read so a
            # start/stop/close from another thread can never race
            # the native poll: on this ALSA backend that race
            # segfaults inside snd_pcm_poll_descriptors_revents.
            # A buffer is only 80 ms, so stoppers wait briefly.
            with self._get_stream_lock():
                if self._audio_stop.is_set() or not getattr(self, "_audio_running", False):
                    continue
                try:
                    data = self.stream.read(1280)
                except Exception:
                    if self._audio_stop.is_set():
                        break
                    self._audio_running = False
                    continue
            try:
                self._audio_queue.put_nowait(data)
            except queue.Full:
                try:
                    self._audio_queue.get_nowait()  # drop oldest, keep freshest
                    self._audio_queue.put_nowait(data)
                except Exception:
                    pass

    async def _run_local_tts(self, command, text, input_text=True):
        """Run a local TTS subprocess; return True on success.

        Uses asyncio subprocesses (not asyncio.to_thread +
        subprocess.run) so a cancel can terminate the synthesis
        process itself; cancelling a thread would leave piper /
        espeak running to completion. Text is passed as bytes.
        """
        try:
            proc = await asyncio.create_subprocess_exec(
                *command,
                stdin=asyncio.subprocess.PIPE if input_text else asyncio.subprocess.DEVNULL,
                stdout=asyncio.subprocess.DEVNULL,
                stderr=asyncio.subprocess.DEVNULL,
            )
            self._speech_state()["synth"] = proc
            try:
                await asyncio.wait_for(
                    proc.communicate(input=text.encode() if input_text else None),
                    timeout=60,
                )
            except asyncio.TimeoutError:
                await self._stop_proc(proc)  # don't fall back to another engine while this one lives
                return False
            except asyncio.CancelledError:
                if proc is not None:
                    try:
                        await asyncio.shield(self._stop_proc(proc))
                    except asyncio.CancelledError:
                        pass  # shielded cleanup keeps running; re-raise below
                raise
            finally:
                if self._speech_state().get("synth") is proc:
                    self._speech_state()["synth"] = None
            return proc.returncode == 0
        except Exception as exc:
            self._log(f"Local TTS failed ({command[0]}): {exc}")
            return False

    async def _stop_proc(self, proc, timeout=2.0):
        """Terminate a speech subprocess and await its death, escalating
        to SIGKILL. Fire-and-forget terminate() is not enough: a player
        still flushing an audio buffer can outlive the interrupt and
        overlap the next sentence (two TTS voices at once)."""
        if proc is None or proc.returncode is not None:
            return
        try:
            proc.terminate()
        except Exception:
            pass
        wait_fut = asyncio.ensure_future(proc.wait())
        try:
            await asyncio.wait_for(asyncio.shield(wait_fut), timeout=timeout)
        except asyncio.TimeoutError:
            try:
                proc.kill()
            except Exception:
                pass
            try:
                await asyncio.wait_for(asyncio.shield(wait_fut), timeout=timeout)
            except asyncio.TimeoutError:
                pass  # SIGKILL is reliable; don't hang the interrupt path
        except asyncio.CancelledError:
            try:
                proc.kill()
            except Exception:
                pass
            raise

    async def _tts_piper(self, text):
        """Local neural TTS via Piper. Returns (ok, output_path)."""
        if not shutil.which("piper"):
            return False, None
        voice = resolve_piper_voice(self.config)
        if not os.path.isfile(voice):
            self._log(f"Piper voice file not found: {voice} (run setup.sh)")
            return False, None
        path = f"output-{uuid.uuid4().hex}.wav"
        if await self._run_local_tts(piper_command(voice, path), text):
            return True, path
        return False, None

    async def _tts_espeak(self, text, language=None):
        """Local system TTS via espeak-ng/espeak. Returns (ok, path)."""
        binary = shutil.which("espeak-ng") or shutil.which("espeak")
        if not binary:
            return False, None
        path = f"output-{uuid.uuid4().hex}.wav"
        if await self._run_local_tts(
            espeak_command(binary, path, text,
                           espeak_voice_for(language or self.config.language)),
            text, input_text=False,
        ):
            return True, path
        return False, None

    async def _tts_edge(self, text, language=None):
        """Online Microsoft Edge TTS (last resort; can return 503)."""
        import edge_tts
        path = f"output-{uuid.uuid4().hex}.mp3"
        try:
            await edge_tts.Communicate(
                text, edge_voice_for(language or self.config.language)).save(path)
            return True, path
        except asyncio.CancelledError:
            self._discard_audio_file(path)
            raise
        except Exception as exc:
            self._log(f"Error in text-to-speech conversion: {exc}")
            return False, None

    async def _speak_segment(self, text, language):
        """Synthesize and play one script-homogeneous segment.

        Returns True when played. CancelledError propagates so the
        speech worker can be torn down cleanly.
        """
        runners = {
            "piper": self._tts_piper,
            "espeak": self._tts_espeak,
            "edge": self._tts_edge,
        }
        gen = self._speech_state()["gen"]
        order = tts_engine_order(self.config.tts_engine, language)
        if language == "zh" and normalize_language(self.config.language) != "zh":
            # The configured Piper voice is English in this case;
            # never let it read CJK glyphs ("Chinese letter").
            order = [engine for engine in order if engine != "piper"]
        for engine in order:
            if engine == "piper":
                ok, path = await runners[engine](text)
            else:
                ok, path = await runners[engine](text, language)
            if ok and path:
                break
        else:
            self._log(f"Warning: all TTS engines failed for {language!r} segment; skipping.")
            return False
        if self._speech_state()["gen"] != gen:
            self._discard_audio_file(path)
            return False  # superseded by an interrupt during synthesis
        for command in player_commands(path):
            proc = None
            try:
                proc = await asyncio.create_subprocess_exec(
                    *command, stdout=asyncio.subprocess.DEVNULL,
                    stderr=asyncio.subprocess.DEVNULL,
                )
                self._speech_state()["player"] = proc
                await proc.wait()
                if self._speech_state().get("player") is proc:
                    self._speech_state()["player"] = None
            except asyncio.CancelledError:
                if proc is not None:
                    try:
                        await asyncio.shield(self._stop_proc(proc))
                    except asyncio.CancelledError:
                        pass  # shielded cleanup keeps running; re-raise below
                self._discard_audio_file(path)
                raise
            except Exception as exc:
                self._log(f"Failed to play with {command}: {exc}")
                continue
            finally:
                if proc is not None and self._speech_state().get("player") is proc:
                    self._speech_state()["player"] = None
            if self._speech_state()["gen"] != gen:
                self._discard_audio_file(path)
                return False  # interrupted mid-playback; don't try other players
            if proc is not None and proc.returncode == 0:
                self._discard_audio_file(path)
                return True
        self._log("Warning: Could not play audio. Please ensure mpg123 or paplay is installed.")
        self._discard_audio_file(path)
        return False

    async def text_to_speech(self, text):
        """Speak text, preferring local engines over online edge-tts.

        TTS_ENGINE=auto tries piper -> espeak -> edge; a named engine
        (piper/espeak/edge) tries only that one. Mixed-script answers
        (e.g. an English vision reply quoting Chinese) are spoken
        segment by segment, with CJK runs routed to a Mandarin voice
        instead of the English one.
        """
        text = clean_spoken_text(text)
        if not text:
            return
        if normalize_language(self.config.language) == "zh" or not has_cjk(text):
            await self._speak_segment(text, self.config.language)
            return
        gen = self._speech_state()["gen"]
        for segment, language in split_by_script(text):
            if self._speech_state()["gen"] != gen:
                return  # interrupted between segments
            await self._speak_segment(segment, language)

    @staticmethod
    def _discard_audio_file(path):
        try:
            os.remove(path)
        except OSError:
            pass

    def _speech_state(self):
        return self.__dict__.setdefault("_speech", {
            "queue": None, "worker": None, "gen": 0, "player": None,
            "synth": None, "active_gen": None,
        })

    def _queue_speech(self, text):
        """Enqueue a sentence for the background speech worker.

        Never blocks the listening/collecting loop, so a wake word
        during playback is still detected promptly.
        """
        if not text or not text.strip():
            return
        state = self._speech_state()
        if state["queue"] is None:
            state["queue"] = asyncio.Queue()
        worker = state["worker"]
        if worker is None or worker.done():
            state["worker"] = asyncio.create_task(self._speech_worker_loop())
        state["queue"].put_nowait((text, state["gen"]))

    async def _speech_worker_loop(self):
        """Speak queued sentences one at a time, dropping superseded ones."""
        state = self._speech_state()
        while True:
            text, gen = await state["queue"].get()
            if gen != state["gen"]:
                continue
            state["active_gen"] = gen
            try:
                await self.text_to_speech(text)
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                self._log(f"Speech error: {exc}")
            finally:
                # Only clear if this sentence is still the active one;
                # a cancelled worker must not clobber its replacement.
                if state["active_gen"] == gen:
                    state["active_gen"] = None

    async def _terminate_speech_procs(self, timeout=2.0):
        """Stop the current synthesis / player subprocesses and await
        their death (SIGTERM, escalating to SIGKILL)."""
        state = self._speech_state()
        pairs = []
        for key in ("player", "synth"):
            proc = state.get(key)
            if proc is not None:
                pairs.append((key, proc))
        for key, proc in pairs:
            await self._stop_proc(proc, timeout=timeout)
            if state.get(key) is proc:
                state[key] = None

    async def _cancel_speech(self, timeout=5.0):
        """Stop all current and queued speech (called on interrupt).

        Terminates the player / synthesis subprocesses (awaiting their
        death, escalating to SIGKILL), cancels the worker, and *awaits*
        its death before returning, so the next conversation can never
        overlap a still-playing old sentence. The worker reference is
        kept until it is confirmed dead: clearing it early let
        _queue_speech spawn a second worker sharing the queue, so two
        sentences were synthesized and played at once.
        """
        state = self._speech_state()
        state["gen"] += 1
        if state["queue"] is not None:
            while not state["queue"].empty():
                state["queue"].get_nowait()
        await self._terminate_speech_procs()
        worker = state["worker"]
        if worker is not None and not worker.done():
            worker.cancel()
            try:
                await asyncio.wait_for(asyncio.shield(worker), timeout=timeout)
            except (asyncio.CancelledError, asyncio.TimeoutError):
                if not worker.done():
                    # Worker suppressed cancellation (e.g. in a retry
                    # loop): kill its subprocesses and cancel once more.
                    await self._terminate_speech_procs()
                    worker.cancel()
                    try:
                        await asyncio.wait_for(asyncio.shield(worker), timeout=timeout)
                    except (asyncio.CancelledError, asyncio.TimeoutError):
                        pass
        if worker is not None and worker.done() and state["worker"] is worker:
            state["worker"] = None
        # Belt and braces: a subprocess spawned in the same tick as
        # the cancel must not survive the worker.
        await self._terminate_speech_procs()

    async def _drain_speech(self, timeout=30.0):
        """Wait until the speech queue is empty and nothing is playing."""
        state = self._speech_state()
        if state["queue"] is None:
            return
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if state["queue"].empty() and state["active_gen"] is None:
                return
            await asyncio.sleep(0.05)

    def _start_audio(self):
        if getattr(self, "_shutdown_requested", False):
            return
        if getattr(self, "stream", None) is None:
            return
        # Same lock as the reader thread's read(): starting under a
        # live read can race the native poll just like stopping.
        if not self._get_stream_lock().acquire(timeout=2.0):
            self._log("Audio stream busy; deferring start")
            self._audio_running = False
            return
        try:
            if not self.stream.is_active():
                # Drop chunks captured while paused (greeting wait) so
                # the first predictions use fresh audio.
                aq = self.__dict__.get("_audio_queue")
                if aq is not None:
                    while not aq.empty():
                        try:
                            aq.get_nowait()
                        except Exception:
                            break
                with _silence_stderr():
                    self.stream.start_stream()
                self._audio_running = True
        except Exception as exc:
            # A PyAudio start failure (e.g. device busy while the TTS
            # player starts) must not kill the session: leave
            # _audio_running False so _read_chunk fails fast and the
            # recovery loop retries on the next chunk.
            self._log(f"Could not start audio stream: {exc}")
            self._audio_running = False
        finally:
            self._get_stream_lock().release()

    def _restart_audio_stream(self):
        """Recover from overflow/closed stream errors (PyAudio -9981/-9988).

        Stops the stream and leaves it paused; the next _session starts
        it again after the greeting handshake, so the buffer cannot
        overflow during that wait.

        Clearing _audio_running first makes any pending _read_chunk
        fail fast instead of waiting for a frame that will never
        arrive. The stop itself waits on the stream lock, so it
        never runs while the reader thread is inside the blocking
        native read() -- stopping under a live read segfaults in
        libasound. If a read is wedged, leave the stop to close(),
        which exits the process rather than racing it.
        """
        if getattr(self, "stream", None) is None:
            return
        self._audio_running = False
        if not self._get_stream_lock().acquire(timeout=2.0):
            self._log("Audio read in flight; leaving stream stop to close()")
            return
        try:
            self.stream.stop_stream()
        except Exception as exc:
            self._log(f"Could not stop audio stream: {exc}")
        finally:
            self._get_stream_lock().release()

    def _read_chunk(self):
        # Pop the next 80 ms chunk pushed by _audio_reader; run off
        # the event loop in the caller. Polls in short timeouts so a
        # stop (shutdown / stream restart) wakes us within ~100 ms
        # instead of blocking forever inside a native read().
        aq = self.__dict__.get("_audio_queue")
        if aq is None:
            raise IOError(-9988, "Input stream closed")
        while True:
            try:
                return aq.get(timeout=0.1)
            except queue.Empty:
                if not getattr(self, "_audio_running", False):
                    raise IOError(-9988, "Input stream closed")

    def _read_chunk_tracked(self):
        """_read_chunk, recording the calling thread in _active_reads.

        asyncio.to_thread cannot cancel the underlying thread, so
        tracking lets close() wait for in-flight reads to finish
        after stopping the stream. (Reads now poll a queue, so they
        exit within ~100 ms of a stop; tracking is the guarantee.)
        """
        active = self.__dict__.setdefault("_active_reads", set())
        lock = self.__dict__.setdefault("_reads_lock", threading.Lock())
        with lock:
            active.add(threading.get_ident())
        try:
            return self._read_chunk()
        finally:
            with lock:
                active.discard(threading.get_ident())

    def _wait_for_active_reads(self, timeout=3.0):
        """Block (synchronously) until no _read_chunk_tracked is running."""
        active = self.__dict__.get("_active_reads", set())
        lock = self.__dict__.get("_reads_lock")
        if not active or lock is None:
            return
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            with lock:
                if not active:
                    return
            time.sleep(0.02)

    def _audio_recovery_allowed(self):
        """Restarting the stream is wrong once shutdown was requested:
        the read was stopped on purpose, not overflowed."""
        return not getattr(self, "_shutdown_requested", False)

    async def _record_prompt(self):
        """Collect speech until VAD silence (or max duration), then transcribe."""
        vad = EnergyVAD(
            rms_threshold=self.config.vad_rms_threshold,  # 0 => adaptive
            silence_duration=self.config.vad_silence_duration,
            max_duration=self.config.vad_max_duration,
            min_duration=self.config.vad_min_duration,
            min_speech_duration=self.config.vad_min_speech_duration,
            no_speech_timeout=self.config.vad_no_speech_timeout,
        )
        frames = []
        started = time.monotonic()
        vad.start(0.0)  # VAD tracks elapsed seconds
        read_errors = 0
        while True:
            try:
                chunk = await asyncio.to_thread(self._read_chunk_tracked)
            except Exception as exc:
                # Overflow/closed stream (e.g. another process grabbed
                # the device): restart and keep recording instead of
                # crashing the whole session.
                if not self._audio_recovery_allowed():
                    raise asyncio.CancelledError
                self._log(f"Audio stream error while recording: {exc}; restarting...")
                self._restart_audio_stream()
                self._start_audio()
                read_errors += 1
                if read_errors > 3:
                    return ""
                continue
            read_errors = 0
            frames.append(chunk)
            if vad.update(chunk, time.monotonic() - started) == "done":
                break
        if not vad.speech_seen:
            return ""
        text = await asyncio.to_thread(
            transcribe_frames, self.stt_model, frames, 16000, self.config.language)
        return strip_wake_word(text)

    def _snapshot_directory(self):
        if getattr(self.config, "snapshot_dir", ""):
            return self.config.snapshot_dir
        return os.path.join(os.path.dirname(os.path.abspath(__file__)), "snapshots")

    async def _ask_vision(self, user_prompt=""):
        """Capture one webcam frame and POST it to the server's /vision."""
        import json
        import urllib.request

        from vision import VisionCapture, build_vision_prompt, save_snapshot, vision_request_body

        self._show("snapshot")
        self._log("Vision: opening camera...")
        try:
            def _capture():
                capture = VisionCapture()
                try:
                    return capture.capture_jpeg_base64()
                finally:
                    capture.close()

            # Off the event loop: warm-up retries block for ~2 s, and
            # blocking here would also delay signal handling.
            image = await asyncio.to_thread(_capture)
        except Exception as exc:
            # Missing cv2 / no camera must not kill the session.
            # (CancelledError is a BaseException and propagates.)
            return f"Vision is unavailable: {exc}"
        if not image:
            return "I could not access the webcam right now."
        # Keep the frame on disk for debugging a bad description;
        # a save failure must never break the vision request itself.
        try:
            saved = save_snapshot(image, self._snapshot_directory())
            self._log(f"Vision: snapshot saved to {saved}")
        except Exception as exc:
            self._log(f"Vision: could not save snapshot: {exc}")
        # Acknowledge immediately: the vision model takes ~15 s, and
        # silence made users think the prompt had been missed.
        self._log("Vision: snapshot taken...")
        self._queue_speech("Snapshot taken.")
        url = self.config.server_url.replace("ws://", "http://").replace("/ws", "/vision")
        payload = json.dumps(vision_request_body(image, build_vision_prompt(user_prompt))).encode()

        def _post():
            req = urllib.request.Request(url, data=payload, headers={"Content-Type": "application/json"})
            # The vision model thinks before answering; the server
            # escalates to a deep-think pass (num_predict=32768,
            # ~4 min live) when the fast pass hits its token cap,
            # so allow for both passes.
            with urllib.request.urlopen(req, timeout=420) as resp:
                return json.loads(resp.read())

        # The POST blocks for ~15 s while the model looks at the
        # frame; animate the thinking bubble alongside it instead
        # of leaving the snapshot art frozen on screen.
        stop_event = asyncio.Event()
        animation = asyncio.create_task(self._thinking_animation(stop_event, ["Thinking"]))

        async def _stop_animation():
            stop_event.set()
            animation.cancel()
            try:
                await animation
            except asyncio.CancelledError:
                pass

        try:
            data = await asyncio.to_thread(_post)
        except Exception as exc:
            await _stop_animation()
            return f"Vision is unavailable: {exc}"
        await _stop_animation()
        if data.get("error"):
            return f"Vision is unavailable: {data['error']}"
        description = data.get("description", "I could not see anything.")
        # The WebSocket path prints "Server: ..." as tokens stream in;
        # vision has no streaming, so print the full answer here --
        # otherwise the reply only ever exists as TTS audio.
        # print_rich_text renders $...$ math as inline images on
        # graphics-capable terminals (Ghostty), Unicode otherwise.
        from latex_render import print_rich_text

        self._invalidate()
        print_rich_text(f"\nVision: {description}")
        return description

    async def _thinking_animation(self, stop_event, status):
        """Animate the status UI while waiting for the first token.

        status is a one-element list shared with the caller so a
        tool_use message can swap the label (e.g. 'Searching the web
        for: ...') while the animation keeps running. The label's
        leading word picks the art: 'Searching...' uses the
        magnifying glass, everything else the thought bubble.
        """
        while not stop_event.is_set():
            label = status[0] or "Thinking"
            self._show("searching" if label.startswith("Searching") else "thinking", label)
            try:
                await asyncio.wait_for(stop_event.wait(), timeout=0.3)
            except asyncio.TimeoutError:
                pass

    async def _drain_cancelled_response(self, websocket):
        """Discard the rest of a cancelled stream.

        The server ends a cancelled generation with response_done;
        drain until it arrives (or a short timeout passes) so the
        next collect starts on a clean message boundary.
        """
        deadline = time.monotonic() + min(self.config.response_idle_timeout, 5.0)
        while time.monotonic() < deadline:
            try:
                raw = await asyncio.wait_for(websocket.recv(), timeout=0.2)
            except asyncio.TimeoutError:
                continue
            if (parse_message(raw) or {}).get("type") == "response_done":
                return

    async def _collect_one(self, websocket):
        """Collect one response while monitoring the mic for a wake word.

        Interleaves 80 ms mic chunks (wake-word prediction) with short
        websocket polls, so a wake word during the wait interrupts the
        current response instead of being missed. Returns the follow-up
        text when interrupted (after sending cancel and draining the
        old stream), else "" on completion or timeout.
        """
        buffer = SentenceBuffer()
        display = MathDisplayBuffer()
        stop_event = asyncio.Event()
        status = ["Thinking"]
        animation = asyncio.create_task(self._thinking_animation(stop_event, status))
        first_token = True
        interrupted = False
        last_activity = time.monotonic()
        detector = WakeWordDetector(
            self.config.wake_word_threshold,
            self.config.wake_word_low_threshold,
            self.config.wake_word_confirm,
        )
        try:
            while True:
                try:
                    chunk = await asyncio.to_thread(self._read_chunk_tracked)
                except Exception as exc:
                    # Overflow/closed stream (mic not drained while
                    # speaking): restart and keep collecting.
                    if not self._audio_recovery_allowed():
                        raise asyncio.CancelledError
                    self._log(f"Audio stream error: {exc}; restarting...")
                    self._restart_audio_stream()
                    self._start_audio()
                    continue
                samples = pcm_to_int16_array(chunk)
                predictions = await asyncio.to_thread(self.oww_model.predict, samples)
                if detector.feed(predictions, self.wake_word_key):
                    await self._cancel_speech()
                    try:
                        follow_up = await self._record_prompt()
                    except Exception as exc:
                        self._log(f"Follow-up recording failed: {exc}; continuing to wait...")
                        continue
                    if not follow_up:
                        continue
                    self._invalidate()
                    print(f"\nYou: {follow_up}")
                    await websocket.send(encode_cancel())
                    await self._drain_cancelled_response(websocket)
                    interrupted = True
                    return follow_up
                timeout = (self.config.response_first_token_timeout if first_token
                           else self.config.response_idle_timeout)
                if time.monotonic() - last_activity >= timeout:
                    break
                try:
                    raw = await asyncio.wait_for(
                        websocket.recv(),
                        timeout=min(0.4, max(timeout - (time.monotonic() - last_activity), 0.0)),
                    )
                except asyncio.TimeoutError:
                    continue
                last_activity = time.monotonic()
                data = parse_message(raw)
                if not data:
                    continue
                if data.get("type") == "response_done":
                    break
                if data.get("type") == "tool_use":
                    # The agent is running a tool; keep the first-token
                    # timeout running but show what it is doing.
                    status[0] = data.get("content") or "Thinking"
                    continue
                if data.get("type") in ("response_token", "response"):
                    if not data.get("content"):
                        continue  # empty heartbeat chunk; keep waiting
                    if first_token:
                        stop_event.set()
                        # Stop the animation before printing: a show()
                        # racing the print would draw a fresh block
                        # on top of the "Server:" line and garble it.
                        animation.cancel()
                        try:
                            await animation
                        except asyncio.CancelledError:
                            pass
                        self._invalidate()
                        print("\nServer: ", end="", flush=True)
                    print(display.feed(data.get("content", "")), end="", flush=True)
                    first_token = False
                    for sentence in buffer.feed(data.get("content", "")):
                        self._queue_speech(sentence)
        finally:
            stop_event.set()
            animation.cancel()
            try:
                await animation
            except asyncio.CancelledError:
                pass
        # Flush the tail only on a completed response; an interrupted
        # partial answer is discarded in favour of the combined prompt.
        if not interrupted:
            print(display.flush(), end="", flush=True)
            tail = buffer.flush()
            if tail:
                self._queue_speech(tail)
        return ""

    async def _collect_response(self, websocket, prompt=""):
        """Collect the answer to prompt, interruptibly.

        If a wake word interrupts the wait, the follow-up voice input
        is concatenated onto the original prompt, the old generation
        is cancelled, and the answer to the combined prompt is
        collected instead. Repeat interruptions keep concatenating.

        A vision follow-up is answered locally instead: _collect_one
        already cancelled the server generation, so sending the
        combined text would make the server answer "no photo came
        through" -- the photo was never sent over the WebSocket.
        """
        current = prompt
        while True:
            follow_up = await self._collect_one(websocket)
            if not follow_up:
                await self._drain_speech()
                return
            if is_shutdown_prompt(follow_up):
                self._invalidate()
                print(f"\nYou: {follow_up}")
                self._queue_speech("Goodbye! See you soon.")
                await self._drain_speech()
                self.request_shutdown()
                return
            if self.config.vision_enabled and is_vision_prompt(follow_up):
                self._invalidate()
                print(f"\nYou: {follow_up}")
                self._queue_speech(await self._ask_vision(follow_up))
                await self._drain_speech()
                return
            current = combine_prompts(current, follow_up)
            self._invalidate()
            print(f"\nInterrupted; combined prompt: {current}")
            await websocket.send(encode_prompt(current))

    async def _keepalive(self, websocket):
        """Ping the server periodically so idle listening doesn't trip
        its 5-minute read deadline. Exits on close or send error."""
        while True:
            await asyncio.sleep(self.config.keepalive_interval)
            if getattr(websocket, "closed", False):
                return
            try:
                await websocket.send(encode_ping())
            except Exception:
                return

    async def _session(self):
        from websockets import connect

        print(f"Jarvis is listening... (Wake word: {self.config.wake_word})")
        self._show("idle")
        # Disable client keepalive pings: the Go server's synchronous
        # ReadJSON loop can miss the ping deadline and drop the session.
        async with connect(self.config.server_url, ping_interval=None, ping_timeout=None) as websocket:
            # Application-level keepalive: the server drops connections
            # idle for 5 minutes, and listening sends nothing. The task
            # exits on its own when the connection closes.
            self._keepalive_task = asyncio.create_task(self._keepalive(websocket))
            # Optional cached briefing pushed on connect.
            try:
                data = parse_message(await asyncio.wait_for(websocket.recv(), timeout=2.0))
                if data and data.get("type") in ("response_token", "system_info"):
                    self._invalidate()
                    print(f"\nServer: {data.get('content', '')}")
                    self._queue_speech(data.get("content", ""))
            except asyncio.TimeoutError:
                pass

            self._start_audio()
            self._show("listening")
            detector = WakeWordDetector(
                self.config.wake_word_threshold,
                self.config.wake_word_low_threshold,
                self.config.wake_word_confirm,
            )
            diag_chunks = 0
            diag_max_score = 0.0
            diag_rms_sum = 0
            while True:
                try:
                    chunk = await asyncio.to_thread(self._read_chunk_tracked)
                except Exception as exc:
                    if not self._audio_recovery_allowed():
                        raise asyncio.CancelledError
                    self._log(f"Audio stream error: {exc}; restarting...")
                    self._restart_audio_stream()
                    self._start_audio()
                    continue
                samples = pcm_to_int16_array(chunk)
                predictions = await asyncio.to_thread(self.oww_model.predict, samples)
                # Periodic mic/score diagnostics (every 5 s) so a dead
                # mic or silent stream is visible instead of a mystery.
                diag_chunks += 1
                diag_rms_sum += int((sum(int(s) * int(s) for s in samples) / len(samples)) ** 0.5)
                diag_max_score = max(diag_max_score, float(predictions.get(self.wake_word_key, 0.0)))
                if diag_chunks >= 50:
                    self._log(f"Listening... rms={diag_rms_sum // diag_chunks} "
                              f"max_score={diag_max_score:.3f} (threshold {self.config.wake_word_threshold})")
                    diag_chunks = 0
                    diag_max_score = 0.0
                    diag_rms_sum = 0
                if self._speech_is_active():
                    # Half-duplex while idle speech plays (briefing,
                    # "Snapshot taken.", the vision description): the
                    # mic hears our own TTS and the wake-word model
                    # false-triggers on it, recording our own words
                    # as if the user had said them. Interrupting a
                    # live response still works via _collect_one.
                    detector.reset()
                    continue
                # Restores "listening" after recording / thinking /
                # vision; show() dedupes and rate-limits repeats.
                self._show("listening")
                if detector.feed(predictions, self.wake_word_key):
                    self._log("Wake word detected!")
                    self._show("recording")
                    await self._cancel_speech()
                    prompt = await self._record_prompt()
                    detector.reset()
                    if not prompt:
                        continue
                    if is_ack_echo(prompt):
                        self._invalidate()
                        print("\nIgnoring snapshot acknowledgement echo.")
                        continue
                    self._invalidate()
                    print(f"\nYou: {prompt}")
                    if is_shutdown_prompt(prompt):
                        self._queue_speech("Goodbye! See you soon.")
                        await self._drain_speech()
                        self.request_shutdown()
                        return
                    if self.config.vision_enabled and is_vision_prompt(prompt):
                        self._queue_speech(await self._ask_vision(prompt))
                        continue
                    await websocket.send(encode_prompt(prompt))
                    await self._collect_response(websocket, prompt)
                    if getattr(self, "_shutdown_requested", False):
                        return  # goodbye / Ctrl-C during the response

    def _speech_is_active(self):
        """True while the speech worker is playing or has queued text."""
        state = self._speech_state()
        return state.get("active_gen") is not None or (
            state.get("queue") is not None and not state["queue"].empty())

    def request_shutdown(self):
        """Signal handler entry point: ask the loop to stop cleanly.

        Called from loop.add_signal_handler, so it must not do async
        work itself. It sets the flag the loop is waiting on and
        stops the audio stream synchronously (waiting briefly on
        the stream lock, so it never races the reader thread's
        blocking read): this prevents the recovery paths from
        restarting it during teardown.
        """
        if getattr(self, "_shutdown_requested", False):
            # Second Ctrl-C while shutting down: do not hang forever
            # on a wedged native stream; exit now.
            print("\nForcing exit...")
            os._exit(130)
        self._shutdown_requested = True
        print("\nShutting down...")
        try:
            self._restart_audio_stream()
        except Exception:
            pass
        shutdown = getattr(self, "_shutdown", None)
        if shutdown is not None and not shutdown.is_set():
            shutdown.set()

    async def _stop_background_tasks(self):
        """Cancel the keepalive task (if any) and wait for it to die."""
        task = getattr(self, "_keepalive_task", None)
        self._keepalive_task = None
        if task is not None and not task.done():
            task.cancel()
            try:
                await task
            except asyncio.CancelledError:
                pass

    async def shutdown(self):
        """Async teardown: stop speech subprocesses and background tasks.

        Idempotent; safe to call after listen_and_process returns.
        close() then does the synchronous PyAudio teardown. Waits for
        in-flight mic reads to drain before returning, so close()
        never closes a stream a worker thread is still reading.
        """
        if getattr(self, "_shutdown_cleaned", False):
            return
        self._shutdown_cleaned = True
        try:
            await self._cancel_speech(timeout=3.0)
        except Exception:
            pass
        await self._stop_background_tasks()
        self._restart_audio_stream()
        self._wait_for_active_reads()

    async def listen_and_process(self):
        """Connect, serve prompts, and reconnect (with delay) on failure.

        The session runs as a task so a shutdown request (SIGINT/SIGTERM
        via request_shutdown, or a stray KeyboardInterrupt) can cancel
        it and let `async with connect` close the socket cleanly,
        instead of the event loop tearing down pending tasks.
        """
        self._shutdown = asyncio.Event()
        self._shutdown_requested = False
        while not self._shutdown.is_set():
            session = asyncio.create_task(self._session())
            shutdown_wait = asyncio.create_task(self._shutdown.wait())
            try:
                await asyncio.wait(
                    {session, shutdown_wait},
                    return_when=asyncio.FIRST_COMPLETED,
                )
            except KeyboardInterrupt:
                self.request_shutdown()
            finally:
                shutdown_wait.cancel()
                try:
                    await shutdown_wait
                except asyncio.CancelledError:
                    pass
            if self._shutdown.is_set():
                if not session.done():
                    # Stop the stream first so a blocked read() wakes
                    # and its worker thread exits; cancelling the task
                    # alone leaves that thread running.
                    self._restart_audio_stream()
                    session.cancel()
                try:
                    await session
                except asyncio.CancelledError:
                    pass
                self._wait_for_active_reads()
                break
            if session.cancelled():
                break
            exc = session.exception()
            if exc is None:
                break
            self._show("reconnecting", f"Reconnecting in {self.config.reconnect_delay}s...")
            self._log(f"Connection error: {exc}. Reconnecting in {self.config.reconnect_delay}s...")
            self._restart_audio_stream()
            try:
                await asyncio.wait_for(self._shutdown.wait(), timeout=self.config.reconnect_delay)
            except asyncio.TimeoutError:
                pass
        self._invalidate()
        print("\nDone.")

    def close(self):
        """Synchronous PyAudio teardown; idempotent.

        Joins the dedicated reader thread BEFORE touching the stream:
        stopping or closing a stream another thread is reading is
        what made Ctrl-C segfault inside libasound (core dump).
        The reader exits on its own once _audio_stop is set and its
        current 80 ms read returns. If it never joins (read stuck
        in a native poll), do not touch the stream at all -- exit
        the process instead of tearing down native state under a
        live read.
        """
        if getattr(self, "_closed", False):
            return
        self._closed = True
        stop = getattr(self, "_audio_stop", None)
        if stop is not None:
            stop.set()
        stream = getattr(self, "stream", None)
        if stream is not None:
            self._audio_running = False
            self._wait_for_active_reads()
            reader = getattr(self, "_audio_reader_thread", None)
            if reader is not None and reader.is_alive():
                reader.join(timeout=5.0)
            if reader is not None and reader.is_alive():
                print("Audio reader thread stuck in native read; exiting without stream teardown.")
                os._exit(130)
            with self._get_stream_lock():
                try:
                    stream.stop_stream()
                except Exception:
                    pass
                try:
                    stream.close()
                except Exception:
                    pass
        try:
            self.p.terminate()
        except Exception:
            pass


def _acquire_single_instance_lock():
    """Exclusive lock so only one client runs at a time.

    Two clients both wake on the same phrase, both open the mic and
    camera, and the loser speaks a failure message while the winner
    answers. Returns the open lock file (keep it referenced for the
    process lifetime; closing it releases the lock), or None when
    another instance already holds it.
    """
    lock_path = os.path.join(
        os.path.expanduser("~/.cache"), "jarvis-client.lock")
    try:
        os.makedirs(os.path.dirname(lock_path), exist_ok=True)
        handle = open(lock_path, "w")
        fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        return None
    return handle


async def main():
    _lock = _acquire_single_instance_lock()
    if _lock is None:
        print("Another Jarvis client is already running; exiting.")
        sys.exit(1)
    client = JarvisClient()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGINT, signal.SIGTERM):
        try:
            loop.add_signal_handler(sig, client.request_shutdown)
        except (NotImplementedError, RuntimeError):
            pass  # fall back to the KeyboardInterrupt handler below
    try:
        await client.listen_and_process()
    except KeyboardInterrupt:
        print("\nJarvis shutdown requested...")
    except Exception as exc:
        print(f"Fatal error: {exc}")
        sys.exit(1)
    finally:
        await client.shutdown()
        client.close()


if __name__ == "__main__":
    asyncio.run(main())
