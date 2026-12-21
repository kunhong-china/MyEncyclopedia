"""Client-side end-to-end check of the streaming response path.

Uses a fake WebSocket and a recording TTS stub, so it needs no
microphone, network, or speech services.
"""

import asyncio
import json
import unittest

import main as client_main


class FakeWebSocket:
    def __init__(self, messages):
        self._messages = list(messages)

    async def recv(self):
        if not self._messages:
            raise asyncio.TimeoutError
        return json.dumps(self._messages.pop(0))


class CollectResponseTests(unittest.TestCase):
    def _make_client(self, spoken):
        client = object.__new__(client_main.JarvisClient)
        client.config = client_main.parse_config({})

        async def fake_tts(text):
            spoken.append(text)

        client.text_to_speech = fake_tts
        return client

    def test_streamed_tokens_become_complete_sentences(self):
        spoken = []
        client = self._make_client(spoken)
        ws = FakeWebSocket([
            {"type": "response_token", "content": "Hello "},
            {"type": "response_token", "content": "world. How "},
            {"type": "response_token", "content": "are you?"},
            {"type": "response_done"},
        ])
        asyncio.run(client._collect_response(ws))
        self.assertEqual(spoken, ["Hello world.", "How are you?"])

    def test_response_done_flushes_trailing_fragment(self):
        spoken = []
        client = self._make_client(spoken)
        ws = FakeWebSocket([
            {"type": "response_token", "content": "Just a fragment"},
            {"type": "response_done"},
        ])
        asyncio.run(client._collect_response(ws))
        self.assertEqual(spoken, ["Just a fragment"])


if __name__ == "__main__":
    unittest.main()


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

    def test_restart_stops_and_leaves_paused(self):
        stream = FakeStream(active=True)
        self._client_with_stream(stream)._restart_audio_stream()
        self.assertEqual((stream.stops, stream.starts, stream.active), (1, 0, False))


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
        return client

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
            SlowSocket([{"type": "response_token", "content": "Hello there"}])))
        self.assertEqual(spoken, ["Hello there"])

    def test_gives_up_when_first_token_never_arrives(self):
        class DeadSocket:
            async def recv(self):
                raise asyncio.TimeoutError

        spoken = []
        client = self._make_client(spoken, first_timeout=0.05, idle_timeout=0.05)
        asyncio.run(client._collect_response(DeadSocket()))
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
        buffer = io.StringIO()
        with redirect_stdout(buffer):
            asyncio.run(client._collect_response(SlowSocket([
                {"type": "response_token", "content": "Hello "},
                {"type": "response_token", "content": "world."},
                {"type": "response_done"},
            ])))
        output = buffer.getvalue()
        self.assertIn("Thinking.", output)
        self.assertEqual(output.count("Server: "), 1)
        self.assertIn("Hello world.", output)
        self.assertEqual(spoken, ["Hello world."])
