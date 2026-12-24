"""Client-side end-to-end check of the streaming response path.

Uses a fake WebSocket and a recording TTS stub, so it needs no
microphone, network, or speech services.
"""

import asyncio
import os
import time
import json
import unittest

import main as client_main


class FakeWebSocket:
    def __init__(self, messages, delays=None):
        self._messages = list(messages)
        # delays[i] is slept after message i is consumed, giving the
        # thinking-animation task time to tick between messages.
        self._delays = list(delays) if delays else []
        self.sent = []

    async def send(self, data):
        self.sent.append(json.loads(data))

    async def recv(self):
        if not self._messages:
            raise asyncio.TimeoutError
        delay = self._delays.pop(0) if self._delays else 0
        if delay:
            await asyncio.sleep(delay)
        return json.dumps(self._messages.pop(0))


def stub_mic(client, scores=None):
    """Silent mic + fake wake-word model. scores maps 1-based predict
    call numbers to the wake-word score returned for that call."""
    from types import SimpleNamespace
    client._read_chunk = lambda: b"\x00\x00" * 1280
    calls = {"n": 0}

    def predict(_arr):
        calls["n"] += 1
        if scores and calls["n"] in scores:
            return {"hey_jarvis_v0.1": scores[calls["n"]]}
        return {}

    client.oww_model = SimpleNamespace(predict=predict)
    client.wake_word_key = "hey_jarvis_v0.1"
    return client


class CollectResponseTests(unittest.TestCase):
    def _make_client(self, spoken):
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({})

        async def fake_tts(text):
            spoken.append(text)

        client.text_to_speech = fake_tts
        return stub_mic(client)

    def test_streamed_tokens_become_complete_sentences(self):
        spoken = []
        client = self._make_client(spoken)
        ws = FakeWebSocket([
            {"type": "response_token", "content": "Hello "},
            {"type": "response_token", "content": "world. How "},
            {"type": "response_token", "content": "are you?"},
            {"type": "response_done"},
        ])
        asyncio.run(client._collect_response(ws, "Hello?"))
        self.assertEqual(spoken, ["Hello world.", "How are you?"])

    def test_vision_follow_up_answered_locally_not_sent_to_server(self):
        # Regression: an interrupt follow-up went through
        # _collect_response with no vision check, so the server
        # answered "no photo came through" -- the photo never
        # travels over the WebSocket.
        spoken = []
        client = self._make_client(spoken)
        client.config.vision_enabled = True
        calls = iter(["what do you see?"])
        client._collect_one = lambda ws: asyncio.sleep(0, result=next(calls, ""))

        async def fake_vision(_prompt=""):
            spoken.append("Snapshot taken.")
            return "A red door."

        client._ask_vision = fake_vision
        ws = FakeWebSocket([])
        asyncio.run(client._collect_response(ws, "Hello?"))
        self.assertEqual(ws.sent, [])  # nothing sent to the server
        self.assertEqual(spoken, ["Snapshot taken.", "A red door."])

    def test_tool_use_updates_thinking_label(self):
        import io
        import contextlib
        spoken = []
        client = self._make_client(spoken)
        ws = FakeWebSocket([
            {"type": "tool_use", "content": "Searching the web for: Sydney weather"},
            {"type": "response_token", "content": "It is sunny."},
            {"type": "response_done"},
        ], delays=[0.35, 0.35])
        captured = io.StringIO()
        with contextlib.redirect_stdout(captured):
            # Attach the UI inside the redirect so it writes to the buffer.
            client._ui = client_main.StatusUI(log_file=os.devnull)
            asyncio.run(client._collect_response(ws, "Hello?"))
        output = captured.getvalue()
        self.assertIn("Searching the web for: Sydney weather", output)
        self.assertEqual(output.count("Server:"), 1)
        self.assertEqual(spoken, ["It is sunny."])

    def test_response_done_flushes_trailing_fragment(self):
        spoken = []
        client = self._make_client(spoken)
        ws = FakeWebSocket([
            {"type": "response_token", "content": "Just a fragment"},
            {"type": "response_done"},
        ])
        asyncio.run(client._collect_response(ws, "Hello?"))
        self.assertEqual(spoken, ["Just a fragment"])


class RecordPromptResilienceTests(unittest.TestCase):
    def test_transient_stream_errors_do_not_crash_recording(self):
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({})
        client.config.vad_no_speech_timeout = 0.2
        calls = {"n": 0}

        def flaky_read():
            calls["n"] += 1
            if calls["n"] <= 2:
                raise IOError(-9981, "Input overflowed")
            return b"\x00\x00" * 1280  # silence: VAD gives up fast

        client._read_chunk = flaky_read
        client._restart_audio_stream = lambda: None
        client._start_audio = lambda: None
        self.assertEqual(asyncio.run(client._record_prompt()), "")


class FakePlayerProcess:
    """Stand-in for asyncio subprocess: records argv, exits 0."""

    def __init__(self, calls, argv):
        self.returncode = None
        calls.append(list(argv))

    async def communicate(self, input=None):
        self.returncode = 0
        return b"", b""

    async def wait(self):
        self.returncode = 0


class FakeBlockingProcess:
    """Stand-in for asyncio subprocess: blocks until terminate()."""

    def __init__(self, calls, argv):
        self.returncode = None
        self.terminated = False
        self.started = asyncio.Event()
        self._release = asyncio.Event()
        calls.append(list(argv))

    def terminate(self):
        self.terminated = True
        self.returncode = -15
        self._release.set()

    async def communicate(self, input=None):
        self.started.set()
        await self._release.wait()
        return b"", b""

    async def wait(self):
        self.started.set()
        await self._release.wait()
        if self.returncode is None:
            self.returncode = 0
        return self.returncode


class FakeDeafProcess:
    """Stand-in for a player that ignores SIGTERM (e.g. stuck flushing
    an ALSA/Pulse buffer): blocks until kill() is called."""

    def __init__(self, calls, argv):
        self.returncode = None
        self.terminated = False
        self.killed = False
        self.started = asyncio.Event()
        self._release = asyncio.Event()
        calls.append(list(argv))

    def terminate(self):
        self.terminated = True  # deaf: keeps playing

    def kill(self):
        self.killed = True
        self.returncode = -9
        self._release.set()

    async def communicate(self, input=None):
        self.started.set()
        await self._release.wait()
        return b"", b""

    async def wait(self):
        self.started.set()
        await self._release.wait()
        if self.returncode is None:
            self.returncode = 0
        return self.returncode


class SpeechCancelRealPathTests(unittest.TestCase):
    """Cancellation through the real text_to_speech / worker code,
    not a stubbed text_to_speech."""

    def _bare(self, engine="piper"):
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({"TTS_ENGINE": engine})
        return client

    def _spawn_factory(self, calls, procs):
        async def fake_spawn(*argv, **kwargs):
            proc = FakeBlockingProcess(calls, argv)
            procs.append(proc)
            return proc
        return fake_spawn

    def test_cancel_terminates_blocking_player(self):
        from unittest import mock
        calls, procs = [], []
        client = self._bare()
        async def instant_synth_blocking_player(*argv, **kwargs):
            proc = FakePlayerProcess(calls, argv) if argv[0] == "piper" \
                else FakeBlockingProcess(calls, argv)
            procs.append(proc)
            return proc
        async def run():
            with mock.patch.object(client_main.asyncio, "create_subprocess_exec",
                                   side_effect=instant_synth_blocking_player), \
                 mock.patch.object(client_main.shutil, "which", return_value="/usr/bin/piper"), \
                 mock.patch.object(client_main.os.path, "isfile", return_value=True):
                client._queue_speech("First sentence.")
                # Wait until the player subprocess is actually running.
                for _ in range(40):
                    if len(procs) >= 2:
                        break
                    await asyncio.sleep(0.05)
                self.assertEqual(len(procs), 2)  # synthesis + player
                await asyncio.wait_for(procs[1].started.wait(), timeout=2.0)
                await asyncio.wait_for(client._cancel_speech(), timeout=2.0)
                self.assertTrue(procs[1].terminated)
                self.assertTrue(client._speech_state()["worker"] is None)
                self.assertIsNone(client._speech_state()["active_gen"])
                # Drain must return promptly now, not after the timeout.
                await asyncio.wait_for(client._drain_speech(timeout=2.0), timeout=3.0)
        asyncio.run(run())

    def test_cancel_kills_synthesis_before_playback(self):
        from unittest import mock
        calls, procs = [], []
        client = self._bare()
        async def run():
            with mock.patch.object(client_main.asyncio, "create_subprocess_exec",
                                   side_effect=self._spawn_factory(calls, procs)), \
                 mock.patch.object(client_main.shutil, "which", return_value="/usr/bin/piper"), \
                 mock.patch.object(client_main.os.path, "isfile", return_value=True):
                client._queue_speech("Old sentence.")
                await asyncio.sleep(0.1)  # let synthesis subprocess start
                self.assertEqual(len(procs), 1)  # piper only, no player yet
                await asyncio.wait_for(client._cancel_speech(), timeout=2.0)
                self.assertTrue(procs[0].terminated)  # synthesis killed, not left running
                await asyncio.sleep(0.1)
                self.assertEqual(len(procs), 1)  # old sentence never reached a player
        asyncio.run(run())

    def test_cancel_kills_player_that_ignores_sigterm(self):
        # Regression: a player ignoring SIGTERM used to outlive
        # _cancel_speech, so the next sentence spawned a second
        # player and two TTS voices ran at once.
        from unittest import mock
        calls, procs = [], []
        client = self._bare()
        async def instant_synth_deaf_player(*argv, **kwargs):
            proc = FakePlayerProcess(calls, argv) if argv[0] == "piper" \
                else FakeDeafProcess(calls, argv)
            procs.append(proc)
            return proc
        async def run():
            with mock.patch.object(client_main.asyncio, "create_subprocess_exec",
                                   side_effect=instant_synth_deaf_player), \
                 mock.patch.object(client_main.shutil, "which", return_value="/usr/bin/piper"), \
                 mock.patch.object(client_main.os.path, "isfile", return_value=True):
                client._queue_speech("First sentence.")
                for _ in range(40):
                    if len(procs) >= 2:
                        break
                    await asyncio.sleep(0.05)
                self.assertEqual(len(procs), 2)  # synthesis + player
                await asyncio.wait_for(procs[1].started.wait(), timeout=2.0)
                await asyncio.wait_for(client._cancel_speech(), timeout=10.0)
                self.assertTrue(procs[1].terminated)
                self.assertTrue(procs[1].killed)  # SIGTERM ignored -> SIGKILL
                self.assertEqual(procs[1].returncode, -9)  # dead before cancel returns
                self.assertIsNone(client._speech_state()["worker"])
                # The next sentence may only start once the old player is dead.
                client._queue_speech("Second sentence.")
                for _ in range(40):
                    if len(procs) >= 4:
                        break
                    await asyncio.sleep(0.05)
                self.assertEqual(len(procs), 4)
                self.assertEqual(procs[1].returncode, -9)
                procs[3].kill()  # tidy up the second playback
                await asyncio.wait_for(client._cancel_speech(), timeout=10.0)
        asyncio.run(run())

    def test_cancel_timeout_keeps_single_worker(self):
        # Regression: when the worker suppressed cancellation past the
        # cancel timeout, _cancel_speech cleared the worker reference
        # and the next _queue_speech spawned a second worker sharing
        # the queue, so two TTS voices ran at once.
        release = asyncio.Event()
        spoken = []
        client = self._bare()
        async def stubborn_tts(text):
            if text == "First sentence.":
                while True:
                    try:
                        await release.wait()
                        break
                    except asyncio.CancelledError:
                        continue  # suppress every cancel, like a retry loop
                return
            spoken.append(text)
        client.text_to_speech = stubborn_tts
        async def run():
            client._queue_speech("First sentence.")
            for _ in range(40):
                if client._speech_state()["active_gen"] is not None:
                    break
                await asyncio.sleep(0.05)
            old_worker = client._speech_state()["worker"]
            self.assertIsNotNone(old_worker)
            await asyncio.wait_for(client._cancel_speech(timeout=0.3), timeout=5.0)
            self.assertFalse(old_worker.done())  # cancel timed out
            self.assertIs(client._speech_state()["worker"], old_worker)  # not cleared
            client._queue_speech("Second sentence.")
            self.assertIs(client._speech_state()["worker"], old_worker)  # no second worker
            release.set()
            await asyncio.wait_for(client._drain_speech(timeout=3.0), timeout=5.0)
        asyncio.run(run())
        self.assertEqual(spoken, ["Second sentence."])


class TextToSpeechDispatchTests(unittest.TestCase):
    def _bare_client(self, **env):
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config(env)
        return client

    def test_piper_preferred_when_available(self):
        from unittest import mock
        calls = []

        def fake_run(command, **kwargs):
            calls.append(command)
            return mock.Mock(returncode=0)

        async def fake_spawn(*argv, **kwargs):
            return FakePlayerProcess(calls, argv)

        with mock.patch("subprocess.run", side_effect=fake_run), \
                mock.patch.object(client_main.asyncio, "create_subprocess_exec", side_effect=fake_spawn), \
                mock.patch.object(client_main.shutil, "which",
                                  side_effect=lambda name: "/usr/bin/piper" if name == "piper" else None), \
                mock.patch.object(client_main.os.path, "isfile", return_value=True):
            asyncio.run(self._bare_client().text_to_speech("Hello there."))
        self.assertEqual(calls[0][:2], ["piper", "--model"])
        # Unique per-call file (no shared output.wav race); the
        # player must play exactly the file piper wrote.
        self.assertTrue(calls[0][-1].startswith("output-") and calls[0][-1].endswith(".wav"))
        self.assertEqual(calls[0][-2], "--output_file")
        self.assertEqual(calls[1], ["aplay", "-q", calls[0][-1]])

    def test_cjk_segments_use_mandarin_voice_not_piper(self):
        from unittest import mock
        client = self._bare_client()  # LANGUAGE=en
        spoken = []

        async def fake_piper(text):
            spoken.append(("piper", text))
            return True, "output-fake.wav"

        async def fake_edge(text, language=None):
            spoken.append(("edge", text, language))
            return True, "output-fake.mp3"

        client._tts_piper = fake_piper
        client._tts_edge = fake_edge
        calls = []

        async def fake_spawn(*argv, **kwargs):
            return FakePlayerProcess(calls, argv)

        with mock.patch.object(client_main.asyncio, "create_subprocess_exec", side_effect=fake_spawn):
            asyncio.run(client.text_to_speech("The answer is 大正方形面积. Done."))
        # English runs via piper; the CJK run via Edge as Mandarin.
        self.assertEqual(spoken[0], ("piper", "The answer is"))
        self.assertEqual(spoken[1], ("edge", "大正方形面积", "zh"))
        self.assertEqual(spoken[2], ("piper", ". Done."))

    def test_falls_back_to_edge_when_no_local_engine(self):
        from unittest import mock
        saved = []

        class FakeCommunicate:
            def __init__(self, text, voice):
                self.text = text

            def save(self, path):
                async def _save():
                    saved.append((self.text, path))
                return _save()

        fake_edge = mock.Mock()
        fake_edge.Communicate = FakeCommunicate
        calls = []

        async def fake_spawn(*argv, **kwargs):
            calls.append(list(argv))
            return FakePlayerProcess(calls, argv)

        with mock.patch.dict("sys.modules", {"edge_tts": fake_edge}), \
                mock.patch.object(client_main.asyncio, "create_subprocess_exec", side_effect=fake_spawn), \
                mock.patch.object(client_main.shutil, "which", return_value=None):
            asyncio.run(self._bare_client().text_to_speech("Hello there."))
        self.assertEqual(saved[0][0], "Hello there.")
        self.assertTrue(saved[0][1].startswith("output-") and saved[0][1].endswith(".mp3"))
        self.assertEqual(calls[0], ["mpg123", "-o", "alsa", "-q", saved[0][1]])

    def test_run_local_tts_passes_text_as_bytes(self):
        # Regression: subprocess.run(input="str") without text=True
        # raises "memoryview: a byte-like object is required".
        # `cat` echoes stdin; success proves bytes were passed.
        import shutil
        client = self._bare_client()
        ok = asyncio.run(client._run_local_tts([shutil.which("cat")], "Hello Jarvis."))
        self.assertTrue(ok)

    def test_forced_engine_skips_others(self):
        from unittest import mock
        fake_edge = mock.Mock()
        fake_edge.Communicate.return_value.save.return_value = asyncio.sleep(0)
        with mock.patch.dict("sys.modules", {"edge_tts": fake_edge}), \
                mock.patch.object(client_main.subprocess, "run",
                                  return_value=mock.Mock(returncode=0)), \
                mock.patch.object(client_main.shutil, "which", return_value=None) as which:
            asyncio.run(self._bare_client(TTS_ENGINE="edge").text_to_speech("Hi."))
        which.assert_not_called()  # edge needs no local binary probe


class FakeStream:
    def __init__(self, active=True):
        self.active = active
        self.starts = 0
        self.stops = 0

    def is_active(self):
        return self.active

    def start_stream(self):
        self.active = True
        self.starts += 1

    def stop_stream(self):
        self.active = False
        self.stops += 1


class AudioLifecycleTests(unittest.TestCase):
    def _client_with_stream(self, stream):
        client = object.__new__(client_main.JarvisClient)
        client.stream = stream
        return client

    def test_start_only_when_inactive(self):
        stream = FakeStream(active=False)
        self._client_with_stream(stream)._start_audio()
        self.assertEqual((stream.starts, stream.active), (1, True))
        self._client_with_stream(stream)._start_audio()
        self.assertEqual(stream.starts, 1)  # already running: no-op

    def test_start_failure_does_not_raise(self):
        class BrokenStream(FakeStream):
            def start_stream(self):
                raise OSError(-9988, "Input stream closed")
        client = self._client_with_stream(BrokenStream(active=False))
        client._start_audio()  # must not propagate: session survives
        self.assertFalse(client._audio_running)

    def test_restart_stops_and_leaves_paused(self):
        stream = FakeStream(active=True)
        self._client_with_stream(stream)._restart_audio_stream()
        self.assertEqual((stream.stops, stream.starts, stream.active), (1, 0, False))

    def test_restart_waits_for_in_flight_read(self):
        # Regression: stopping the stream while the reader thread is
        # inside the blocking native read() segfaulted inside
        # libasound (coredump). The stop must wait for the read to
        # return first.
        import queue
        import threading

        order = []

        class SlowStream(FakeStream):
            def read(self, _frames):
                time.sleep(0.3)
                order.append("read")
                return b"\x00\x00" * 1280

            def stop_stream(self):
                order.append("stop")
                super().stop_stream()

        client = self._client_with_stream(SlowStream(active=True))
        client._audio_queue = queue.Queue(maxsize=10)
        client._audio_running = True
        client._audio_stop = threading.Event()
        reader = threading.Thread(target=client._audio_reader, daemon=True)
        client._audio_reader_thread = reader
        reader.start()
        time.sleep(0.1)  # reader is now inside read()
        client._restart_audio_stream()
        self.assertEqual(order, ["read", "stop"])
        self.assertFalse(client._audio_running)
        client._audio_stop.set()
        reader.join(timeout=2.0)
        self.assertFalse(reader.is_alive())


class InterruptTests(unittest.TestCase):
    def test_wake_word_interrupts_and_combines_prompts(self):
        spoken = []
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({})
        client.config.response_first_token_timeout = 2.0
        client.config.response_idle_timeout = 2.0

        async def fake_tts(text):
            spoken.append(text)

        client.text_to_speech = fake_tts
        # Wake word fires on the 2nd chunk, after one partial token.
        stub_mic(client, scores={2: 0.9})

        async def fake_record():
            return "in Sydney"

        client._record_prompt = fake_record
        ws = FakeWebSocket([
            {"type": "response_token", "content": "Partial answer"},
            {"type": "response_done"},  # drain of the cancelled stream
            {"type": "response_token", "content": "Sunny in Sydney."},
            {"type": "response_done"},
        ])
        asyncio.run(client._collect_response(ws, "What's the weather?"))
        self.assertEqual(ws.sent, [
            {"type": "cancel", "content": ""},
            {"type": "prompt", "content": "What's the weather? in Sydney"},
        ])
        # The interrupted partial answer is never spoken.
        self.assertEqual(spoken, ["Sunny in Sydney."])

    def test_drain_timeout_does_not_leak_old_tokens(self):
        """Regression: the cancelled stream's response_done arrives
        after the drain deadline (slow agent cancel). The drain must
        not return early and let the next collect queue the old
        answer's still-buffered tokens at the new generation."""
        spoken = []
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({})
        client.config.response_first_token_timeout = 2.0
        client.config.response_idle_timeout = 0.05  # drain deadline: 50 ms

        async def fake_tts(text):
            spoken.append(text)

        client.text_to_speech = fake_tts
        stub_mic(client, scores={2: 0.9})

        async def fake_record():
            return "in Sydney"

        client._record_prompt = fake_record
        ws = FakeWebSocket([
            {"type": "response_token", "content": "Partial answer"},
            # The cancelled stream's response_done arrives late; the
            # drain times out before it. The new collect must discard
            # the stale tokens and keep waiting for the new answer.
            {"type": "response_done"},
            {"type": "response_token", "content": "Sunny in Sydney."},
            {"type": "response_done"},
        ])
        asyncio.run(client._collect_response(ws, "What's the weather?"))
        self.assertEqual(spoken, ["Sunny in Sydney."])


class KeepaliveTests(unittest.TestCase):
    def test_keepalive_pings_and_stops_on_send_error(self):
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({})
        client.config.keepalive_interval = 0.01
        sent = []

        class FakeSocket:
            closed = False
            async def send(self, data):
                sent.append(json.loads(data))
                if len(sent) >= 3:
                    raise ConnectionError("closed")

        async def run():
            await asyncio.wait_for(client._keepalive(FakeSocket()), timeout=2.0)

        asyncio.run(run())
        self.assertEqual(sent, [{"type": "ping", "content": ""}] * 3)

    def test_encode_ping(self):
        self.assertEqual(json.loads(client_main.encode_ping()),
                         {"type": "ping", "content": ""})


class InterruptDuringSpeechTests(unittest.TestCase):
    def test_interrupt_stops_in_progress_speech(self):
        # A sentence is mid-playback (blocked TTS) when the wake word
        # fires; the speech must be cancelled, not left talking, and
        # the interrupt must still complete.
        spoken_started = asyncio.Event()
        never = asyncio.Event()
        spoken = []
        calls = {"n": 0}

        async def blocking_tts(text):
            calls["n"] += 1
            if calls["n"] == 1:
                spoken_started.set()
                await never.wait()  # first sentence: long playback
            else:
                spoken.append(text)

        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({})
        client.config.response_first_token_timeout = 2.0
        client.config.response_idle_timeout = 2.0
        client.text_to_speech = blocking_tts
        stub_mic(client, scores={3: 0.9})  # wake word on the 3rd chunk

        async def fake_record():
            return "in Sydney"

        client._record_prompt = fake_record
        ws = FakeWebSocket([
            {"type": "response_token", "content": "Hello world."},
            # Harmless filler: _collect_one polls one mic chunk per
            # recv(), so chunk 3 (the wake word) must fire before
            # response_done is consumed by the cancelled-stream drain.
            {"type": "tool_use", "content": "Searching the web"},
            {"type": "response_done"},  # drain of the cancelled stream
            {"type": "response_token", "content": "Sunny in Sydney."},
            {"type": "response_done"},
        ])

        async def run():
            task = asyncio.create_task(
                client._collect_response(ws, "What's the weather?"))
            # Wait until the first sentence is actually "playing".
            await asyncio.wait_for(spoken_started.wait(), timeout=2.0)
            await asyncio.wait_for(task, timeout=5.0)

        asyncio.run(run())
        self.assertEqual(ws.sent, [
            {"type": "cancel", "content": ""},
            {"type": "prompt", "content": "What's the weather? in Sydney"},
        ])
        # The blocked first sentence was cancelled; only the new
        # answer was spoken after the interrupt.
        self.assertEqual(spoken, ["Sunny in Sydney."])


class SlowFirstTokenTests(unittest.TestCase):
    """Regression: muse_512k takes >10s before its first token; the
    client must not give up after the short inter-token idle timeout."""

    def _make_client(self, spoken, first_timeout, idle_timeout):
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({})
        client.config.response_first_token_timeout = first_timeout
        client.config.response_idle_timeout = idle_timeout

        async def fake_tts(text):
            spoken.append(text)

        client.text_to_speech = fake_tts
        return stub_mic(client)

    def test_waits_for_slow_first_token(self):
        class SlowSocket(FakeWebSocket):
            async def recv(self):
                if not self._messages:
                    raise asyncio.TimeoutError
                await asyncio.sleep(0.15)  # slow first token, then idle timeout
                return json.dumps(self._messages.pop(0))

        spoken = []
        client = self._make_client(spoken, first_timeout=2.0, idle_timeout=0.05)
        asyncio.run(client._collect_response(
            SlowSocket([{"type": "response_token", "content": "Hello there"}]), "Hi"))
        self.assertEqual(spoken, ["Hello there"])

    def test_gives_up_when_first_token_never_arrives(self):
        class DeadSocket:
            async def recv(self):
                raise asyncio.TimeoutError

        spoken = []
        client = self._make_client(spoken, first_timeout=0.05, idle_timeout=0.05)
        asyncio.run(client._collect_response(DeadSocket(), "Hi"))
        self.assertEqual(spoken, [])


class ThinkingIndicatorTests(unittest.TestCase):
    def test_shows_thinking_and_single_server_prefix(self):
        import io
        from contextlib import redirect_stdout

        class SlowSocket(FakeWebSocket):
            def __init__(self, messages):
                super().__init__(messages)
                self._first = True

            async def recv(self):
                if not self._messages:
                    raise asyncio.TimeoutError
                if self._first:
                    self._first = False
                    await asyncio.sleep(0.35)  # let the indicator cycle
                return json.dumps(self._messages.pop(0))

        spoken = []
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({})
        client.config.response_first_token_timeout = 2.0
        client.config.response_idle_timeout = 0.05

        async def fake_tts(text):
            spoken.append(text)

        client.text_to_speech = fake_tts
        stub_mic(client)
        buffer = io.StringIO()
        with redirect_stdout(buffer):
            # Attach the UI inside the redirect so it writes to the buffer.
            client._ui = client_main.StatusUI(log_file=os.devnull)
            asyncio.run(client._collect_response(SlowSocket([
                {"type": "response_token", "content": "Hello "},
                {"type": "response_token", "content": "world."},
                {"type": "response_done"},
            ]), "Hello?"))
        output = buffer.getvalue()
        self.assertIn("[thinking] Thinking", output)
        self.assertEqual(output.count("Server: "), 1)
        self.assertIn("Hello world.", output)
        self.assertEqual(spoken, ["Hello world."])


class SilenceStderrTests(unittest.TestCase):
    def test_hides_fd2_writes_and_restores(self):
        import select
        read_fd, write_fd = os.pipe()
        saved = os.dup(2)
        try:
            os.dup2(write_fd, 2)
            with client_main._silence_stderr():
                os.write(2, b"hidden\n")
            os.write(2, b"visible\n")
        finally:
            os.dup2(saved, 2)
            os.close(saved)
            os.close(write_fd)
        chunks = b""
        while True:
            ready, _, _ = select.select([read_fd], [], [], 0.2)
            if not ready:
                break
            data = os.read(read_fd, 4096)
            if not data:
                break
            chunks += data
        os.close(read_fd)
        self.assertEqual(chunks, b"visible\n")


if __name__ == "__main__":
    unittest.main()

class ShutdownTests(unittest.TestCase):
    def _bare_client(self):
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({"RECONNECT_DELAY": "0.1"})
        client._shutdown = None
        client._keepalive_task = None
        client._shutdown_cleaned = False
        return client

    def test_request_shutdown_stops_audio_stream(self):
        client = self._bare_client()
        stream = FakeStream(active=True)
        client.stream = stream
        client.request_shutdown()
        self.assertTrue(client._shutdown_requested)
        self.assertEqual(stream.stops, 1)  # wakes a blocked read()

    def test_request_shutdown_cancels_blocked_session_cleanly(self):
        client = self._bare_client()

        async def blocked_session():
            await asyncio.Future()  # never completes on its own

        client._session = blocked_session

        async def drive():
            listen = asyncio.create_task(client.listen_and_process())
            await asyncio.sleep(0.05)
            client.request_shutdown()
            await asyncio.wait_for(listen, timeout=2.0)

        asyncio.run(drive())

    def test_ctrl_c_unblocks_blocked_mic_read_without_close_race(self):
        # Regression: a Python thread blocked in the native
        # stream.read() could not be cancelled, and stop/close from
        # another thread segfaulted inside libasound. Reads now poll
        # a callback-fed queue, so stopping wakes them within ~100 ms
        # and close() never races a native read.
        import queue
        import threading

        client = self._bare_client()
        client.stream = FakeStream(active=True)
        client._active_reads = set()
        client._reads_lock = threading.Lock()
        client._audio_queue = queue.Queue(maxsize=10)
        client._audio_running = True

        async def blocked_read_session():
            try:
                await asyncio.to_thread(client._read_chunk_tracked)
            except Exception:
                if not client._audio_recovery_allowed():
                    raise asyncio.CancelledError
                raise

        client._session = blocked_read_session

        async def drive():
            listen = asyncio.create_task(client.listen_and_process())
            await asyncio.sleep(0.3)  # read is now polling the empty queue
            self.assertTrue(client._active_reads)
            client.request_shutdown()
            await asyncio.wait_for(listen, timeout=2.0)
            client.close()

        asyncio.run(drive())
        self.assertGreaterEqual(client.stream.stops, 1)
        self.assertFalse(client._active_reads)

    def test_audio_reader_feeds_queue_and_stop_fails_fast(self):
        import queue
        import threading

        class DataStream:
            def read(self, _frames):
                return b"\x01\x02" * 1280

        client = self._bare_client()
        client.stream = DataStream()
        client._audio_queue = queue.Queue(maxsize=10)
        client._audio_running = True
        client._audio_stop = threading.Event()
        client._audio_reader_thread = threading.Thread(target=client._audio_reader, daemon=True)
        client._audio_reader_thread.start()
        self.assertEqual(client._read_chunk(), b"\x01\x02" * 1280)
        client._audio_running = False
        client._audio_stop.set()
        client._audio_reader_thread.join(timeout=2.0)  # no more refills
        self.assertFalse(client._audio_reader_thread.is_alive())
        while not client._audio_queue.empty():
            try:
                client._audio_queue.get_nowait()
            except Exception:
                break
        with self.assertRaises(IOError):
            client._read_chunk()  # ~100 ms poll, not a hang

    def test_close_joins_blocked_reader_before_stream_close(self):
        # Reader in a native read: close() joins the thread first and
        # only then stops/closes the stream. (Stopping first races
        # the live read and segfaults inside libasound.)
        import queue
        import threading

        class BlockingStream:
            def __init__(self):
                self.order = []
                self.read_done = threading.Event()

            def is_active(self):
                return True

            def stop_stream(self):
                self.order.append("stop")

            def close(self):
                self.order.append("close")

            def read(self, _frames):
                time.sleep(0.3)  # one buffer period of native read
                self.read_done.set()
                self.order.append("read")
                raise IOError(-9988, "Input stream closed")

        client = self._bare_client()
        stream = BlockingStream()
        client.stream = stream
        client._audio_queue = queue.Queue(maxsize=10)
        client._audio_running = True
        client._audio_stop = threading.Event()
        reader = threading.Thread(target=client._audio_reader, daemon=True)
        client._audio_reader_thread = reader
        reader.start()
        time.sleep(0.1)  # reader is now inside read()
        client.close()
        self.assertFalse(reader.is_alive())
        self.assertEqual(stream.order, ["read", "stop", "close"])

    def test_single_instance_lock_excludes_second_client(self):
        import os
        import tempfile
        from unittest import mock
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.dict(os.environ, {"HOME": tmp}):
                first = client_main._acquire_single_instance_lock()
                self.assertIsNotNone(first)
                self.assertIsNone(client_main._acquire_single_instance_lock())
                first.close()
                second = client_main._acquire_single_instance_lock()
                self.assertIsNotNone(second)
                second.close()

    def test_shutdown_cancels_keepalive_and_speech_worker(self):
        client = self._bare_client()

        async def never():
            await asyncio.Future()

        async def run():
            keepalive = asyncio.create_task(never())
            worker = asyncio.create_task(never())
            client._keepalive_task = keepalive
            client._speech_state()["worker"] = worker
            await client.shutdown()
            await client.shutdown()  # idempotent
            return keepalive, worker

        keepalive, worker = asyncio.run(run())
        self.assertTrue(keepalive.done())
        self.assertTrue(worker.done())
