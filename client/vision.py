"""Webcam/vision plumbing for the client (disabled by default).

Pure helpers are importable without OpenCV; `VisionCapture` imports
cv2 lazily so normal audio-only runs never need it.
"""

import base64
import json
import os
import time
from datetime import datetime


def frame_to_base64(jpeg_bytes):
    return base64.b64encode(jpeg_bytes).decode("ascii")


def build_vision_message(image_b64, prompt="Describe what you can see."):
    return json.dumps({"type": "vision_frame", "image": image_b64, "prompt": prompt})


def vision_request_body(image_b64, prompt="Describe what you can see."):
    return {"image": image_b64, "prompt": prompt}


_TASK_WORDS = ("solve", "read", "transcribe", "calculate", "work out",
               "explain", "translate", "what is", "what's", "how much",
               "how many")

def build_vision_prompt(user_prompt=""):
    """Turn the user's spoken request into the model prompt.

    Previously every request used the generic "Describe what you
    can see.", so "solve the math problem on the phone screen" came
    back as a scene description. Forward the actual request, and for
    read/solve questions insist on reading the text and answering
    instead of describing the surroundings.
    """
    prompt = (user_prompt or "").strip()
    if not prompt:
        return "Describe what you can see in detail, including any text visible."
    lower = prompt.lower()
    if any(word in lower for word in _TASK_WORDS):
        return (f"{prompt}\n\nRead any text or problem shown in the "
                "image (for example on a phone screen) carefully and "
                "answer the question directly, showing your working. "
                "Do not just describe the scene.")
    return f"{prompt}\n\nAnswer based only on what is visible in the image."


def save_snapshot(image_b64, directory, keep=20):
    """Write a captured frame to `directory` for later debugging.

    Files are named snapshot-YYYYmmdd-HHMMSS.jpg (timestamp order);
    only the newest `keep` snapshots are retained. Returns the path
    written. Raises on bad input / I/O errors -- callers that must
    not fail the vision request wrap this in try/except.
    """
    if not image_b64:
        raise ValueError("no image to save")
    os.makedirs(directory, exist_ok=True)
    path = os.path.join(
        directory, "snapshot-" + datetime.now().strftime("%Y%m%d-%H%M%S") + ".jpg")
    with open(path, "wb") as handle:
        handle.write(base64.b64decode(image_b64, validate=True))
    if keep and keep > 0:
        snapshots = sorted(
            name for name in os.listdir(directory)
            if name.startswith("snapshot-") and name.endswith(".jpg"))
        for name in snapshots[:-keep]:
            try:
                os.remove(os.path.join(directory, name))
            except OSError:
                pass
    return path


class VisionCapture:
    def __init__(self, device_index=0):
        import cv2  # lazy: only needed when VISION_ENABLED=true

        self._cv2 = cv2
        self._capture = cv2.VideoCapture(device_index)
        # Default capture was 640x480 -- too soft to read text on a
        # phone screen. Request HD; drivers that cannot honour it
        # just keep their native size.
        try:
            self._capture.set(cv2.CAP_PROP_FRAME_WIDTH, 1280)
            self._capture.set(cv2.CAP_PROP_FRAME_HEIGHT, 720)
        except Exception:
            pass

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
