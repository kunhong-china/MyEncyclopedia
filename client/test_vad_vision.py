import struct
import unittest

import jarvis_core as core
import vision


def frame(level):
    return struct.pack("<2h", level, -level)


class VadTests(unittest.TestCase):
    def test_fixed_threshold_stops_after_silence(self):
        vad = core.EnergyVAD(rms_threshold=500, silence_duration=1.0, max_duration=10.0,
                             min_duration=0.0, min_speech_duration=0.0)
        vad.start(0.0)
        self.assertEqual(vad.update(frame(0), 0.0), "continue")
        self.assertFalse(vad.speech_seen)
        self.assertEqual(vad.update(frame(1000), 0.1), "continue")
        self.assertTrue(vad.speech_seen)
        self.assertEqual(vad.update(frame(0), 0.5), "continue")  # 0.4s quiet
        self.assertEqual(vad.update(frame(0), 1.2), "done")      # 1.1s quiet

    def test_stops_at_max_duration(self):
        vad = core.EnergyVAD(rms_threshold=500, silence_duration=5.0, max_duration=2.0)
        vad.start(0.0)
        self.assertEqual(vad.update(frame(1000), 1.9), "continue")
        self.assertEqual(vad.update(frame(1000), 2.1), "done")

    def test_no_speech_times_out_instead_of_max_duration(self):
        vad = core.EnergyVAD(rms_threshold=500, no_speech_timeout=3.0)
        vad.start(0.0)
        self.assertEqual(vad.update(frame(0), 2.9), "continue")
        self.assertEqual(vad.update(frame(0), 3.1), "done")
        self.assertFalse(vad.speech_seen)

    def test_pause_between_wake_word_and_prompt_does_not_abort(self):
        vad = core.EnergyVAD(rms_threshold=500, silence_duration=1.0, max_duration=10.0,
                             min_duration=2.0, min_speech_duration=0.5)
        vad.start(0.0)
        for i in range(8):  # 0.64s of speech
            self.assertEqual(vad.update(frame(1000), i * 0.08), "continue")
        self.assertEqual(vad.update(frame(0), 1.8), "continue")  # 1.1s pause, < 2s
        self.assertEqual(vad.update(frame(1000), 1.9), "continue")  # prompt starts
        self.assertEqual(vad.update(frame(0), 3.0), "done")       # silence after prompt

    def test_adaptive_threshold_calibrates_from_noise_floor(self):
        vad = core.EnergyVAD()  # adaptive by default
        vad.start(0.0)
        for i, level in enumerate([380, 490, 420, 450, 400, 470, 390]):
            vad.update(frame(level), i * 0.08)
        vad.update(frame(450), 0.6)  # calibration done; noise is not speech
        self.assertFalse(vad.speech_seen)
        self.assertGreaterEqual(vad.threshold, 1000.0)
        self.assertEqual(vad.update(frame(1800), 0.7), "continue")
        self.assertTrue(vad.speech_seen)

    def test_adaptive_threshold_in_quiet_room(self):
        vad = core.EnergyVAD()
        vad.start(0.0)
        for i in range(8):  # 8th frame at 0.56s finishes calibration
            vad.update(frame(15), i * 0.08)
        self.assertEqual(vad.threshold, 200.0)  # floor clamp
        vad.update(frame(300), 0.6)
        self.assertTrue(vad.speech_seen)


class VisionTests(unittest.TestCase):
    def test_frame_to_base64(self):
        self.assertEqual(vision.frame_to_base64(b"\xff\xd8\xff"), "/9j/")

    def test_build_vision_message(self):
        import json
        msg = json.loads(vision.build_vision_message("QUJD", "What is this?"))
        self.assertEqual(msg, {"type": "vision_frame", "image": "QUJD", "prompt": "What is this?"})

    def test_request_body_defaults(self):
        self.assertEqual(vision.vision_request_body("QUJD")["prompt"], "Describe what you can see.")

    def test_capture_retries_until_camera_warms_up(self):
        import sys, types
        import base64 as b64
        reads = {"n": 0}
        class FakeCapture:
            def isOpened(self): return True
            def read(self):
                reads["n"] += 1
                if reads["n"] < 3:
                    return False, None
                return True, object()
            def release(self): pass
        fake = types.ModuleType("cv2")
        fake.VideoCapture = lambda index: FakeCapture()
        class _Encoded:
            def tobytes(self): return b"\xff\xd8fake"
        fake.imencode = lambda ext, frame: (True, _Encoded())
        old = sys.modules.get("cv2")
        sys.modules["cv2"] = fake
        try:
            got = vision.VisionCapture().capture_jpeg_base64(attempts=5, interval=0.0)
        finally:
            if old is None: sys.modules.pop("cv2", None)
            else: sys.modules["cv2"] = old
        self.assertEqual(got, b64.b64encode(b"\xff\xd8fake").decode())
        self.assertEqual(reads["n"], 3)

    def test_capture_returns_none_when_camera_never_opens(self):
        import sys, types
        class FakeCapture:
            def isOpened(self): return False
            def read(self): return False, None
            def release(self): pass
        fake = types.ModuleType("cv2")
        fake.VideoCapture = lambda index: FakeCapture()
        fake.imencode = lambda ext, frame: (False, None)
        old = sys.modules.get("cv2")
        sys.modules["cv2"] = fake
        try:
            self.assertIsNone(vision.VisionCapture().capture_jpeg_base64(attempts=2, interval=0.0))
        finally:
            if old is None: sys.modules.pop("cv2", None)
            else: sys.modules["cv2"] = old


if __name__ == "__main__":
    unittest.main()
