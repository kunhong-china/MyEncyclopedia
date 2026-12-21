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
