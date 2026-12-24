"""ASCII-art status UI for the Jarvis terminal client.

Draws a boxed robot mascot on a TTY, redrawn in place with cursor-up
escapes, and falls back to a single ``[state] detail`` line per state
change when stdout is piped or redirected. Verbose diagnostics go to
a log file via :meth:`StatusUI.log` so the terminal stays readable.
Pure stdlib: no audio or model dependencies.
"""

import os
import sys
import threading
import time
from datetime import datetime

# Each state has two five-row art frames of a robot mascot with
# state-specific accessories; render_status() frames them in a box
# and appends a ``[state] label`` line below. Pure ASCII only.
_ART = {
    "idle": (
        ("      _",
         "     .---.  z",
         "    ( - - )   z",
         "     \\ ___ /",
         "      '-.-'"),
        ("      _",
         "     .---.   z",
         "    ( - - )    z",
         "     \\ ___ /",
         "      '-.-'"),
    ),
    "listening": (
        ("      _",
         "     /|\\",
         "   ~ ( o o ) ~",
         "     \\ ___ /",
         "      '-.-'"),
        ("      _",
         "     /|\\",
         " ~ ~ ( o o ) ~ ~",
         "     \\ ___ /",
         "      '-.-'"),
    ),
    "recording": (
        ("      _",
         "     .---.   ##",
         "    ( o o )   #",
         "     \\ ___ /  ##",
         "      '-.-'   ||"),
        ("      _",
         "     .---.   #",
         "    ( o o )   ##",
         "     \\ ___ /   #",
         "      '-.-'   ||"),
    ),
    "thinking": (
        ("      .  .",
         "   .---.   ",
         "  ( ^ ^ )  o",
         "   \\ ___ /",
         "    '-.-'"),
        ("       .   .",
         "     .---.  ",
         "    ( ^ ^ )   o",
         "     \\ ___ /",
         "      '-.-'"),
    ),
    "searching": (
        ("      _",
         "     .---.    .--.",
         "    ( o o )  (    )",
         "     \\ ___ /   '--' \\",
         "      '-.-'"),
        ("      _",
         "     .---.     .--.",
         "    ( o o )   (    )",
         "     \\ ___ /    '--' \\",
         "      '-.-'"),
    ),
    "snapshot": (
        ("      .-------.",
         "     /  .---.  \\",
         "     |  | o |  |",
         "     |  |___|  |",
         "      '-------'"),
        ("      .-------. *",
         "     /  .---.  \\",
         "     |  | o |  |",
         "     |  |___|  |",
         "      '-------'"),
    ),
    "speaking": (
        ("      _",
         "     .---.  )",
         "    ( o o )   ))",
         "     \\  O  /",
         "      '-.-'"),
        ("      _",
         "     .---.   )",
         "    ( o o )  ))",
         "     \\  O  /",
         "      '-.-'"),
    ),
    "reconnecting": (
        ("      _",
         "     .---.  #",
         "    ( o o )  ##",
         "     \\ ___ / ###",
         "      '-.-'"),
        ("      _   #",
         "     .---.  ##",
         "    ( o o )  ###",
         "     \\ ___ /  ####",
         "      '-.-'"),
    ),
}

_INTERIOR_WIDTH = 30

_DEFAULT_LABELS = {
    "idle": "Idle",
    "listening": "Listening",
    "recording": "Recording",
    "thinking": "Thinking",
    "searching": "Searching",
    "snapshot": "Taking snapshot",
    "speaking": "Speaking",
    "reconnecting": "Reconnecting",
}

_FALLBACK_STATE = "thinking"


def _normalize(state):
    state = str(state or "").strip().lower()
    return state if state in _ART else _FALLBACK_STATE


def render_status(state, frame=0, detail=""):
    """Render one status block: a boxed mascot plus a label line."""
    state = _normalize(state)
    frames = _ART[state]
    art = frames[int(frame) % len(frames)]
    label = str(detail or "").strip() or _DEFAULT_LABELS[state]
    border = "+" + "-" * (_INTERIOR_WIDTH + 2) + "+"
    rows = [border]
    for row in art:
        rows.append(f"| {row:<{_INTERIOR_WIDTH}} |")
    rows.append(border)
    rows.append(f"[{state}] {label}")
    return "\n".join(rows)


class StatusUI:
    """State display plus a timestamped diagnostic log file.

    On a TTY, :meth:`show` redraws the art block in place. Repeated
    calls with the same state/detail are rate-limited so a hot loop
    (e.g. the 80 ms mic loop) animates at a steady pace instead of
    flickering. Off a TTY, only state/detail changes print a line.
    """

    def __init__(self, log_file=None, stream=None):
        self._stream = stream if stream is not None else sys.stdout
        try:
            self._is_tty = bool(self._stream.isatty())
        except Exception:
            self._is_tty = False
        if log_file:
            self.log_file = log_file
        else:
            self.log_file = os.path.join(
                os.path.dirname(os.path.abspath(__file__)), "jarvis.log")
        self._lock = threading.Lock()
        self._state = None
        self._detail = ""
        self._frame = 0
        self._lines = 0  # block height currently drawn on a TTY
        self._last_draw = 0.0
        self._min_interval = 0.25

    def show(self, state, detail=""):
        state = _normalize(state)
        detail = str(detail or "")
        now = time.monotonic()
        with self._lock:
            changed = state != self._state or detail != self._detail
            if not self._is_tty:
                if not changed:
                    return
                self._state, self._detail = state, detail
                print(f"[{state}] {detail.strip() or _DEFAULT_LABELS[state]}",
                      file=self._stream, flush=True)
                return
            # Skip only when the block is still on screen: after an
            # external print moved the cursor, the next show must
            # draw fresh below it even within the rate limit.
            if not changed and self._lines and now - self._last_draw < self._min_interval:
                return
            self._state, self._detail = state, detail
            self._last_draw = now
            block = render_status(state, self._frame, detail)
            self._frame += 1
            lines = block.split("\n")
            out = []
            if self._lines:
                # Cursor rests on the block's last line: move up one
                # fewer than the height to land on its first line.
                out.append(f"\x1b[{self._lines - 1}A")
            for index, line in enumerate(lines):
                if index == len(lines) - 1:
                    line = f"\x1b[1m{line}\x1b[0m"  # bold label line
                out.append(f"\r{line}\x1b[K")
                if index < len(lines) - 1:
                    out.append("\n")
            self._stream.write("".join(out))
            self._stream.flush()
            self._lines = len(lines)

    def invalidate(self):
        """Mark the drawn block as stale without erasing it.

        Call after printing conversation text below the block: the
        next :meth:`show` draws a fresh block under the text instead
        of moving the cursor up and overwriting it. State/detail are
        kept so dedup still applies.
        """
        with self._lock:
            self._lines = 0

    def clear(self):
        """Erase the drawn TTY block and leave the cursor on its
        first line, ready for the next print."""
        with self._lock:
            if not self._is_tty or not self._lines:
                self._state = None
                self._detail = ""
                return
            parts = [f"\x1b[{self._lines - 1}A"]
            for index in range(self._lines):
                parts.append("\r\x1b[K")
                if index < self._lines - 1:
                    parts.append("\n")
            parts.append(f"\x1b[{self._lines - 1}A")
            self._stream.write("".join(parts))
            self._stream.flush()
            self._lines = 0
            self._state = None
            self._detail = ""

    def log(self, message):
        """Append a timestamped diagnostic line to the log file.

        Never raises: a logging failure must not kill the client.
        """
        try:
            directory = os.path.dirname(os.path.abspath(self.log_file))
            if directory:
                os.makedirs(directory, exist_ok=True)
            stamp = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
            with self._lock:
                with open(self.log_file, "a", encoding="utf-8") as handle:
                    handle.write(f"{stamp} {message}\n")
        except Exception:
            pass
