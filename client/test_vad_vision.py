import struct
import unittest

import jarvis_core as core
import vision


def frame(level):
    return struct.pack("<2h", level, -level)


class VadTests(unittest.TestCase):
    def test_stops_after_silence_once_speech_seen(self):
        vad = core.EnergyVAD(rms_threshold=500, silence_duration=1.0, max_duration=10.0)
        vad.start(0.0)
        self.assertEqual(vad.update(frame(0), 0.0), "continue")      # silence first
        self.assertFalse(vad.speech_seen)
        self.assertEqual(vad.update(frame(1000), 0.1), "continue")   # speech
        self.assertTrue(vad.speech_seen)
        self.assertEqual(vad.update(frame(0), 0.5), "continue")      # 0.4s quiet
        self.assertEqual(vad.update(frame(0), 1.2), "done")          # 1.1s quiet

    def test_stops_at_max_duration(self):
        vad = core.EnergyVAD(rms_threshold=500, silence_duration=5.0, max_duration=2.0)
        vad.start(0.0)
        self.assertEqual(vad.update(frame(1000), 1.9), "continue")
        self.assertEqual(vad.update(frame(1000), 2.1), "done")

    def test_silence_only_never_stops_early(self):
        vad = core.EnergyVAD(rms_threshold=500, silence_duration=1.0, max_duration=10.0)
        vad.start(0.0)
        self.assertEqual(vad.update(frame(0), 5.0), "continue")
        self.assertFalse(vad.speech_seen)


class VisionTests(unittest.TestCase):
    def test_frame_to_base64(self):
        self.assertEqual(vision.frame_to_base64(b"\xff\xd8\xff"), "/9j/")

    def test_build_vision_message(self):
        import json
        msg = json.loads(vision.build_vision_message("QUJD", "What is this?"))
        self.assertEqual(msg, {"type": "vision_frame", "image": "QUJD", "prompt": "What is this?"})

    def test_request_body_defaults(self):
        self.assertEqual(vision.vision_request_body("QUJD")["prompt"], "Describe what you can see.")


if __name__ == "__main__":
    unittest.main()
