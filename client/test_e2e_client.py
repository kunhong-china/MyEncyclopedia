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
