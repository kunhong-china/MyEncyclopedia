"""Webcam/vision plumbing for the client (disabled by default).

Pure helpers are importable without OpenCV; `VisionCapture` imports
cv2 lazily so normal audio-only runs never need it.
"""

import base64
import json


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

    def capture_jpeg_base64(self):
        ok, frame = self._capture.read()
        if not ok or frame is None:
            return None
        ok, encoded = self._cv2.imencode(".jpg", frame)
        if not ok:
            return None
        return frame_to_base64(encoded.tobytes())

    def close(self):
        self._capture.release()
