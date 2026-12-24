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
        self.language = None

    def transcribe(self, source, language=None):
        self.language = language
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


class RenderTerminalLatexTests(unittest.TestCase):
    def test_dollar_delimiters_removed(self):
        self.assertEqual(core.render_terminal_latex("It costs $20$ and '$10$'."),
                         "It costs 20 and '10'.")
        self.assertEqual(core.render_terminal_latex("No math here."), "No math here.")

    def test_superscripts_subscripts_and_symbols(self):
        self.assertEqual(core.render_terminal_latex("$x^2 + y_1$"), "x² + y₁")
        self.assertEqual(core.render_terminal_latex("$x^{10}$"), "x¹⁰")
        self.assertEqual(core.render_terminal_latex(r"$\sqrt{9} \geq 3$"), "√9 ≥ 3")

    def test_fractions_and_greek(self):
        self.assertEqual(core.render_terminal_latex(r"$$\frac{1}{2} \times \pi$$"), "½ × π")
        self.assertEqual(core.render_terminal_latex(r"$\frac{a}{b} + \alpha$"), "a/b + α")


class SplitByScriptTests(unittest.TestCase):
    def test_pure_english_is_one_segment(self):
        self.assertEqual(core.split_by_script("Hello world."), [("Hello world.", "en")])

    def test_mixed_chinese_and_english(self):
        self.assertEqual(
            core.split_by_script("The answer is 大正方形面积. Done."),
            [("The answer is", "en"), ("大正方形面积", "zh"), (". Done.", "en")])

    def test_has_cjk(self):
        self.assertTrue(core.has_cjk("面积"))
        self.assertFalse(core.has_cjk("plain English 123"))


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
        self.assertEqual(cfg.tts_voice, "")  # per-language default
        self.assertEqual(cfg.language, "en")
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
        # Mandarin: edge neural voice first (Piper zh sounds robotic),
        # local engines as offline fallbacks.
        self.assertEqual(core.tts_engine_order("auto", "zh"), ["edge", "piper", "espeak"])
        self.assertEqual(core.tts_engine_order("piper", "zh"), ["piper"])
        self.assertEqual(core.tts_engine_order("piper"), ["piper"])
        self.assertEqual(core.tts_engine_order("espeak"), ["espeak"])
        self.assertEqual(core.tts_engine_order("edge"), ["edge"])
        self.assertEqual(core.tts_engine_order("bogus"), ["piper", "espeak", "edge"])

    def test_resolve_piper_voice(self):
        self.assertEqual(core.resolve_piper_voice(core.parse_config({})),
                         os.path.expanduser("~/.local/share/piper/en_US-lessac-medium.onnx"))
        self.assertEqual(core.resolve_piper_voice(core.parse_config({"LANGUAGE": "zh"})),
                         os.path.expanduser("~/.local/share/piper/zh_CN-huayan-medium.onnx"))
        self.assertEqual(
            core.resolve_piper_voice(core.parse_config({"PIPER_VOICE": "/opt/voice.onnx"})),
            "/opt/voice.onnx")

    def test_command_argv(self):
        self.assertEqual(core.piper_command("/v.onnx", "output.wav"),
                         ["piper", "--model", "/v.onnx", "--output_file", "output.wav"])
        self.assertEqual(core.espeak_command("espeak-ng", "output.wav", "hi"),
                         ["espeak-ng", "-v", "en", "-w", "output.wav", "hi"])
        self.assertEqual(core.espeak_command("espeak-ng", "output.wav", "你好", "zh"),
                         ["espeak-ng", "-v", "zh", "-w", "output.wav", "你好"])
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

    def test_strips_latex_dollar_delimiters(self):
        self.assertEqual(core.clean_spoken_text("It costs $20$ and '$10$'."),
                         "It costs 20 and '10'.")
        self.assertEqual(core.clean_spoken_text("$$x^2$$ equals $x * x$."),
                         "x to the power 2 equals x x.")

    def test_speaks_latex_operators_in_words(self):
        self.assertEqual(core.clean_spoken_text(r"$\frac{1}{2} \times 4$"),
                         "1 over 2 times 4")
        self.assertEqual(core.clean_spoken_text(r"$\sqrt{9} \geq 3$"),
                         "square root of 9 greater than or equal to 3")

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


class VisionPromptTests(unittest.TestCase):
    def test_vision_phrases(self):
        for prompt in ["what do you see?", "Hey Jarvis, have a look at this",
                       "look at that", "what am I holding?", "can you see this?"]:
            self.assertTrue(core.is_vision_prompt(prompt), prompt)
        for prompt in ["could you take a look", "please take a look is your camera",
                       "Can you solve the problem in this picture?",
                       "can you look at this", "take a photo of this"]:
            self.assertTrue(core.is_vision_prompt(prompt), prompt)
    def test_non_vision_prompts(self):
        for prompt in ["what is the weather?", "tell me about China", ""]:
            self.assertFalse(core.is_vision_prompt(prompt), prompt)

    def test_ack_echo_detection(self):
        for prompt in ["Snapshot taken.", "snapshot taken", "Snack shot taken."]:
            self.assertTrue(core.is_ack_echo(prompt), prompt)
        for prompt in ["Snapshot taken. So what's this?", "what do you see?", ""]:
            self.assertFalse(core.is_ack_echo(prompt), prompt)

    def test_shutdown_phrases(self):
        for prompt in ["bye", "Bye!", "bye bye", "Bye-bye!", "goodbye",
                       "see you", "See you later.", "see you soon",
                       "see you tomorrow"]:
            self.assertTrue(core.is_shutdown_prompt(prompt), prompt)
        for prompt in ["say bye to my cat", "bye, what time is it?",
                       "see you in the morning", "what is the weather?", ""]:
            self.assertFalse(core.is_shutdown_prompt(prompt), prompt)

    def test_math_display_buffer_holds_incomplete_segment(self):
        display = core.MathDisplayBuffer()
        self.assertEqual(display.feed("The answer is $x^"), "The answer is ")
        self.assertEqual(display.feed("2$ and $\\frac{1}{"), "x² and ")
        self.assertEqual(display.feed("2}$ done"), "½ done")
        self.assertEqual(display.flush(), "")

    def test_math_display_buffer_flushes_unmatched_dollar(self):
        display = core.MathDisplayBuffer()
        self.assertEqual(display.feed("costs $5 "), "costs ")
        self.assertEqual(display.flush(), "$5 ")

    def test_math_display_buffer_display_math(self):
        display = core.MathDisplayBuffer()
        self.assertEqual(display.feed("$$x^2$$"), "x²")
        self.assertEqual(display.flush(), "")


class LanguageTests(unittest.TestCase):
    def test_normalize_language(self):
        for value in ("zh", "ZH", "zh-CN", "zh_cn", "chinese", "mandarin", "中文"):
            self.assertEqual(core.normalize_language(value), "zh")
        for value in ("en", "english", "", "fr"):
            self.assertEqual(core.normalize_language(value), "en")

    def test_voice_defaults_per_language(self):
        self.assertEqual(core.default_piper_voice("en"), "en_US-lessac-medium")
        self.assertEqual(core.default_piper_voice("zh"), "zh_CN-huayan-medium")
        self.assertEqual(core.edge_voice_for("en"), "en-US-GuyNeural")
        self.assertEqual(core.edge_voice_for("zh"), "zh-CN-XiaoxiaoNeural")
        self.assertEqual(core.espeak_voice_for("en"), "en")
        self.assertEqual(core.espeak_voice_for("zh"), "zh")

    def test_explicit_tts_voice_wins_over_language_default(self):
        cfg = core.parse_config({"LANGUAGE": "zh", "TTS_VOICE": "zh_CN-chaowen-medium"})
        self.assertEqual(core.resolve_piper_voice(cfg),
                         os.path.expanduser("~/.local/share/piper/zh_CN-chaowen-medium.onnx"))

    def test_transcribe_frames_passes_language(self):
        transcriber = FakeTranscriber([FakeSegment("你好")])
        result = core.transcribe_frames(transcriber, [b"\x00\x00" * 160], language="zh")
        self.assertEqual(result, "你好")
        self.assertEqual(transcriber.language, "zh")


class WakeWordDetectorTests(unittest.TestCase):
    def test_high_score_triggers_immediately(self):
        d = core.WakeWordDetector(threshold=0.5, low_threshold=0.3, confirm_chunks=2)
        self.assertTrue(d.feed({"hey_jarvis_v0.1": 0.9}, "hey_jarvis_v0.1"))

    def test_low_scores_need_consecutive_confirm(self):
        d = core.WakeWordDetector(threshold=0.5, low_threshold=0.3, confirm_chunks=2)
        self.assertFalse(d.feed({"hey_jarvis_v0.1": 0.35}, "hey_jarvis_v0.1"))
        self.assertTrue(d.feed({"hey_jarvis_v0.1": 0.35}, "hey_jarvis_v0.1"))

    def test_dip_below_low_threshold_resets_streak(self):
        d = core.WakeWordDetector(threshold=0.5, low_threshold=0.3, confirm_chunks=2)
        self.assertFalse(d.feed({"hey_jarvis_v0.1": 0.4}, "hey_jarvis_v0.1"))
        self.assertFalse(d.feed({"hey_jarvis_v0.1": 0.1}, "hey_jarvis_v0.1"))
        self.assertFalse(d.feed({"hey_jarvis_v0.1": 0.4}, "hey_jarvis_v0.1"))

    def test_reset_clears_streak(self):
        d = core.WakeWordDetector(threshold=0.5, low_threshold=0.3, confirm_chunks=2)
        self.assertFalse(d.feed({"hey_jarvis_v0.1": 0.4}, "hey_jarvis_v0.1"))
        d.reset()
        self.assertFalse(d.feed({"hey_jarvis_v0.1": 0.4}, "hey_jarvis_v0.1"))

    def test_missing_key_or_bad_input_is_quiet(self):
        d = core.WakeWordDetector()
        self.assertFalse(d.feed({}, "hey_jarvis_v0.1"))
        self.assertFalse(d.feed(None, "hey_jarvis_v0.1"))


class SentenceBufferChineseTests(unittest.TestCase):
    def test_splits_on_chinese_terminators_without_spaces(self):
        buffer = core.SentenceBuffer()
        self.assertEqual(buffer.feed("悉尼属于亚热带气候"), [])
        self.assertEqual(buffer.feed("，四季分明。冬季凉爽"), ["悉尼属于亚热带气候，四季分明。"])
        self.assertEqual(buffer.feed("，不太冷！夏天则炎热。"), ["冬季凉爽，不太冷！", "夏天则炎热。"])
        self.assertIsNone(buffer.flush())

    def test_chinese_and_english_terminators_mix(self):
        buffer = core.SentenceBuffer()
        # ASCII terminator needs a following space; the Chinese
        # terminator splits even without one.
        self.assertEqual(buffer.feed("Hello world. 你好世界。"), ["Hello world.", "你好世界。"])
        self.assertEqual(buffer.feed("你好世界。"), ["你好世界。"])
