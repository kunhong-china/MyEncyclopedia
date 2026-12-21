import io
import json
import os
import struct
import unittest
import wave

import jarvis_core as core


class FakeSegment:
    def __init__(self, text):
        self.text = text


class FakeTranscriber:
    def __init__(self, segments):
        self.segments = segments
        self.saw_wav = False

    def transcribe(self, source):
        self.saw_wav = source.read(4) == b"RIFF"
        return iter(self.segments), object()


def frame(samples):
    return struct.pack("<%dh" % len(samples), *samples)


class ConfigTests(unittest.TestCase):
    def test_defaults(self):
        cfg = core.parse_config({})
        self.assertEqual(cfg.server_url, "ws://localhost:8080/ws")
        self.assertEqual(cfg.wake_word_threshold, 0.5)

    def test_threshold_clamped_and_bad_values_ignored(self):
        self.assertEqual(core.parse_config({"WAKE_WORD_THRESHOLD": "2"}).wake_word_threshold, 1.0)
        self.assertEqual(core.parse_config({"WAKE_WORD_THRESHOLD": "loud"}).wake_word_threshold, 0.5)


class WakeWordTests(unittest.TestCase):
    def test_dict_is_not_always_truthy(self):
        # Regression: `if predict(...)` fired on any non-empty dict.
        self.assertFalse(core.wake_word_detected({"jarvis": 0.1}, "jarvis", 0.5))
        self.assertTrue(core.wake_word_detected({"jarvis": 0.9}, "jarvis", 0.5))
        self.assertFalse(core.wake_word_detected({}, "jarvis", 0.5))
        self.assertFalse(core.wake_word_detected(None, "jarvis", 0.5))


class AudioTests(unittest.TestCase):
    def test_rms(self):
        self.assertEqual(core.rms_level(b""), 0.0)
        self.assertAlmostEqual(core.rms_level(frame([1000, -1000, 1000, -1000])), 1000.0)

    def test_wav_round_trip(self):
        data = core.pcm_frames_to_wav_bytes([frame([1, 2, 3]), frame([4])], sample_rate=16000)
        with wave.open(io.BytesIO(data), "rb") as wav:
            self.assertEqual((wav.getnchannels(), wav.getsampwidth(), wav.getframerate()), (1, 2, 16000))
            self.assertEqual(wav.readframes(10), frame([1, 2, 3, 4]))

    def test_transcribe_frames(self):
        fake = FakeTranscriber([FakeSegment("Hello "), {"text": "there."}])
        self.assertEqual(core.transcribe_frames(fake, [frame([0, 1])]), "Hello there.")
        self.assertTrue(fake.saw_wav)
        self.assertEqual(core.transcribe_frames(fake, []), "")


class ProtocolTests(unittest.TestCase):
    def test_encode_and_parse(self):
        self.assertEqual(json.loads(core.encode_prompt("hi")), {"type": "prompt", "content": "hi"})
        self.assertEqual(core.parse_message('{"type":"response_token","content":"x"}')["content"], "x")
        self.assertIsNone(core.parse_message("not json"))
        self.assertIsNone(core.parse_message("[1,2]"))

    def test_sentence_buffer_releases_complete_sentences_only(self):
        buf = core.SentenceBuffer()
        self.assertEqual(buf.feed("Hello"), [])
        self.assertEqual(buf.feed(" world. How"), ["Hello world."])
        self.assertEqual(buf.feed(" are you?"), ["How are you?"])
        self.assertEqual(buf.feed(" Fine"), [])
        self.assertEqual(buf.flush(), "Fine")
        self.assertIsNone(buf.flush())

    def test_players_are_argv_not_shell(self):
        for cmd in core.player_commands():
            self.assertIsInstance(cmd, list)
            self.assertNotIn(";", " ".join(cmd))


if __name__ == "__main__":
    unittest.main()


class WakeWordRegistryTests(unittest.TestCase):
    def test_user_word_maps_to_registry_key(self):
        self.assertEqual(core.wakeword_registry_name("jarvis"), "hey_jarvis")
        self.assertEqual(core.wakeword_registry_name("Hey_Jarvis"), "hey_jarvis")
        self.assertEqual(core.wakeword_registry_name("alexa"), "alexa")

    def test_unknown_word_passes_through_for_main_to_reject(self):
        self.assertEqual(core.wakeword_registry_name("custom-phrase"), "custom-phrase")

    def test_detection_uses_predict_file_stem_key(self):
        # openwakeword 0.4.x predict() is keyed by ONNX file stem.
        self.assertTrue(core.wake_word_detected({"hey_jarvis_v0.1": 0.9}, "hey_jarvis_v0.1", 0.5))
        self.assertFalse(core.wake_word_detected({"hey_jarvis_v0.1": 0.9}, "hey_jarvis", 0.5))


class InputDeviceSelectionTests(unittest.TestCase):
    def test_prefers_pulsewire_over_hw(self):
        infos = [
            {"name": "HDA Intel PCH: CS4208 Analog (hw:1,0)", "maxInputChannels": 2},
            {"name": "pulse", "maxInputChannels": 2},
        ]
        self.assertEqual(core.select_input_device(infos), 1)

    def test_prefers_non_hw_over_hw(self):
        infos = [
            {"name": "hw:0,0", "maxInputChannels": 1},
            {"name": "USB Microphone", "maxInputChannels": 1},
        ]
        self.assertEqual(core.select_input_device(infos), 1)

    def test_skips_output_only_and_falls_back(self):
        infos = [
            {"name": "HDMI Output", "maxInputChannels": 0},
            {"name": "hw:1,0", "maxInputChannels": 1},
        ]
        self.assertEqual(core.select_input_device(infos), 1)
        self.assertEqual(core.select_input_device([]), 0)


class PcmConversionTests(unittest.TestCase):
    def test_bytes_become_int16_samples_not_byte_values(self):
        try:
            import numpy as np
        except ImportError:
            self.skipTest("numpy not installed")
        array = core.pcm_to_int16_array(struct.pack("<3h", 1, -2, 300))
        self.assertEqual(list(array), [1, -2, 300])
        self.assertEqual(array.dtype, np.int16)
        self.assertEqual(len(array), 3)  # not 6 byte values


class TTSTests(unittest.TestCase):
    def test_tts_config_defaults(self):
        cfg = core.parse_config({})
        self.assertEqual(cfg.tts_engine, "auto")
        self.assertEqual(cfg.tts_voice, "en_US-lessac-medium")
        self.assertEqual(cfg.piper_voice_path, "")

    def test_tts_config_from_env(self):
        cfg = core.parse_config(
            {"TTS_ENGINE": "Piper", "TTS_VOICE": "en_GB-alan-medium", "PIPER_VOICE": "/tmp/v.onnx"}
        )
        self.assertEqual(cfg.tts_engine, "piper")
        self.assertEqual(cfg.tts_voice, "en_GB-alan-medium")
        self.assertEqual(cfg.piper_voice_path, "/tmp/v.onnx")

    def test_engine_order(self):
        self.assertEqual(core.tts_engine_order("auto"), ["piper", "espeak", "edge"])
        self.assertEqual(core.tts_engine_order("piper"), ["piper"])
        self.assertEqual(core.tts_engine_order("espeak"), ["espeak"])
        self.assertEqual(core.tts_engine_order("edge"), ["edge"])
        self.assertEqual(core.tts_engine_order("bogus"), ["piper", "espeak", "edge"])

    def test_resolve_piper_voice(self):
        self.assertEqual(core.resolve_piper_voice(core.parse_config({})),
                         os.path.expanduser("~/.local/share/piper/en_US-lessac-medium.onnx"))
        self.assertEqual(
            core.resolve_piper_voice(core.parse_config({"PIPER_VOICE": "/opt/voice.onnx"})),
            "/opt/voice.onnx")

    def test_command_argv(self):
        self.assertEqual(core.piper_command("/v.onnx", "output.wav"),
                         ["piper", "--model", "/v.onnx", "--output_file", "output.wav"])
        self.assertEqual(core.espeak_command("espeak-ng", "output.wav", "hi"),
                         ["espeak-ng", "-v", "en", "-w", "output.wav", "hi"])
        # ALSA-first so TTS plays on a bare TTY without a PulseAudio session.
        self.assertEqual(core.player_commands("output.wav")[0], ["aplay", "-q", "output.wav"])
        self.assertEqual(core.player_commands()[0], ["mpg123", "-o", "alsa", "-q", "output.mp3"])


class CleanSpokenTextTests(unittest.TestCase):
    def test_strips_bold_italic_and_code(self):
        self.assertEqual(core.clean_spoken_text("**Tue Dec 22:** 26° sunny."),
                         "Tue Dec 22: 26° sunny.")
        self.assertEqual(core.clean_spoken_text("It is *warm* and `sunny`!"),
                         "It is warm and sunny!")

    def test_strips_bullets_headings_and_links(self):
        self.assertEqual(core.clean_spoken_text("- Sunny today\n- Rain tomorrow"),
                         "Sunny today Rain tomorrow")
        self.assertEqual(core.clean_spoken_text("## Sydney weather\nWarm."),
                         "Sydney weather Warm.")
        self.assertEqual(core.clean_spoken_text("Check [the forecast](https://example.com)."),
                         "Check the forecast.")

    def test_stray_asterisks_and_empty(self):
        self.assertNotIn("*", core.clean_spoken_text("2 * 3 = 6"))
        self.assertEqual(core.clean_spoken_text(""), "")
        self.assertEqual(core.clean_spoken_text("**"), "")
        self.assertEqual(core.clean_spoken_text("Plain sentence."), "Plain sentence.")


class CombinePromptsTests(unittest.TestCase):
    def test_concatenates_follow_up(self):
        self.assertEqual(core.combine_prompts("What's the weather?", "in Sydney"),
                         "What's the weather? in Sydney")

    def test_empty_sides(self):
        self.assertEqual(core.combine_prompts("", "hello"), "hello")
        self.assertEqual(core.combine_prompts("hello", ""), "hello")
        self.assertEqual(core.combine_prompts("", ""), "")

    def test_encode_cancel(self):
        self.assertEqual(json.loads(core.encode_cancel()), {"type": "cancel", "content": ""})


class StripWakeWordTests(unittest.TestCase):
    def test_strips_prefix_and_mishearings(self):
        self.assertEqual(core.strip_wake_word("Hey Jarvis, what is the weather?"),
                         "what is the weather?")
        self.assertEqual(core.strip_wake_word("hey javis, in Sydney"), "in Sydney")
        self.assertEqual(core.strip_wake_word("Jarvis please help"), "please help")

    def test_repeated_and_only_wake_word(self):
        self.assertEqual(core.strip_wake_word("hey javis hey javis"), "")
        self.assertEqual(core.strip_wake_word("Hey Jarvis"), "")
        self.assertEqual(core.strip_wake_word("hey jarvis hey jarvis tell me a joke"),
                         "tell me a joke")

    def test_leaves_real_prompts_untouched(self):
        self.assertEqual(core.strip_wake_word("Can you tell it according to a kid?"),
                         "Can you tell it according to a kid?")
        self.assertEqual(core.strip_wake_word(""), "")
