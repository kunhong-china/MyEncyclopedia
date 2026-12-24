"""Webcam/vision plumbing for the client (disabled by default).

Pure helpers are importable without OpenCV; `VisionCapture` imports
cv2 lazily so normal audio-only runs never need it.
"""

import base64
import json
import time


def frame_to_base64(jpeg_bytes):
    return base64.b64encode(jpeg_bytes).decode("ascii")


def build_vision_message(image_b64, prompt="Describe what you can see."):
    return json.dumps({"type": "vision_frame", "image": image_b64, "prompt": prompt})


def vision_request_body(image_b64, prompt="Describe what you can see."):
    return {"image": image_b64, "prompt": prompt}


class VisionCapture:
    def __init__(self, device_index=0):
        import cv2  # lazy: only needed when VISION_ENABLED=true

        self._cv2 = cv2
        self._capture = cv2.VideoCapture(device_index)

    def capture_jpeg_base64(self, attempts=10, interval=0.2):
        # Cameras need a moment to warm up after opening; a single
        # immediate read() usually returns ok=False even when the
        # device is fine, so retry instead of giving up.
        for _ in range(attempts):
            if hasattr(self._capture, "isOpened") and not self._capture.isOpened():
                time.sleep(interval)
                continue
            ok, frame = self._capture.read()
            if ok and frame is not None:
                ok, encoded = self._cv2.imencode(".jpg", frame)
                if ok:
                    return frame_to_base64(encoded.tobytes())
            time.sleep(interval)
        return None

    def close(self):
        capture = getattr(self, "_capture", None)
        if capture is not None:
            capture.release()
