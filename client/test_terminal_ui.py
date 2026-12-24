"""Tests for the ASCII-art status UI and diagnostic log file."""

import io
import os
import tempfile
import unittest

from terminal_ui import StatusUI, render_status

STATES = ["idle", "listening", "recording", "thinking", "searching",
          "snapshot", "speaking", "reconnecting"]


class RenderStatusTests(unittest.TestCase):
    def test_every_state_has_distinct_art(self):
        seen = set()
        for state in STATES:
            block = render_status(state, frame=0)
            lines = block.split("\n")
            self.assertEqual(len(lines), 8, state)  # box + label
            self.assertIn(f"[{state}]", lines[-1])
            art = tuple(lines[:-1])  # whole box, excluding the label
            self.assertNotIn(art, seen, f"{state} art duplicates another state")
            seen.add(art)

    def test_two_frames_per_state_and_frame_wraps(self):
        for state in STATES:
            self.assertNotEqual(render_status(state, frame=0),
                                render_status(state, frame=1), state)
            self.assertEqual(render_status(state, frame=0),
                             render_status(state, frame=2), state)

    def test_detail_overrides_default_label(self):
        self.assertIn("[searching] Searching the web for: news",
                      render_status("searching", detail="Searching the web for: news"))
        self.assertIn("[thinking] Thinking", render_status("thinking"))

    def test_unknown_state_falls_back_to_thinking(self):
        self.assertEqual(render_status("bogus"), render_status("thinking"))
        self.assertEqual(render_status(""), render_status("thinking"))

    def test_art_is_pure_ascii(self):
        for state in STATES:
            for frame in (0, 1):
                render_status(state, frame=frame).encode("ascii")


class FakeTTY(io.StringIO):
    def isatty(self):
        return True


class StatusUITests(unittest.TestCase):
    def _make_ui(self, stream, log_file):
        return StatusUI(log_file=log_file, stream=stream)

    def test_non_tty_prints_only_on_state_change(self):
        with tempfile.TemporaryDirectory() as tmp:
            stream = io.StringIO()
            ui = self._make_ui(stream, os.path.join(tmp, "jarvis.log"))
            ui.show("listening")
            ui.show("listening")
            ui.show("listening")
            self.assertEqual(stream.getvalue(), "[listening] Listening\n")
            ui.show("thinking", "Thinking")
            ui.show("thinking", "Thinking")
            ui.show("searching", "Searching the web")
            self.assertEqual(
                stream.getvalue(),
                "[listening] Listening\n[thinking] Thinking\n[searching] Searching the web\n")

    def test_tty_redraws_with_cursor_up_and_keeps_line_count(self):
        with tempfile.TemporaryDirectory() as tmp:
            stream = FakeTTY()
            ui = self._make_ui(stream, os.path.join(tmp, "jarvis.log"))
            ui.show("listening")
            first = stream.getvalue()
            self.assertNotIn("\x1b[7A", first)  # first draw: no cursor-up
            self.assertEqual(first.count("\n"), 7)
            ui.show("thinking")  # state change -> redraw in place
            second = stream.getvalue()
            self.assertIn("\x1b[7A", second)  # cursor up over 8-line block
            self.assertEqual(second.count("\n"), 14)

    def test_tty_show_after_clear_draws_fresh_below(self):
        with tempfile.TemporaryDirectory() as tmp:
            stream = FakeTTY()
            ui = self._make_ui(stream, os.path.join(tmp, "jarvis.log"))
            ui.show("listening")
            ui.clear()
            stream.seek(0)
            stream.truncate(0)
            ui.show("listening")  # same state, but block was erased
            redrawn = stream.getvalue()
            self.assertNotIn("\x1b[7A", redrawn)
            self.assertEqual(redrawn.count("\n"), 7)

    def test_tty_show_after_invalidate_draws_fresh_below(self):
        with tempfile.TemporaryDirectory() as tmp:
            stream = FakeTTY()
            ui = self._make_ui(stream, os.path.join(tmp, "jarvis.log"))
            ui.show("listening")
            ui.invalidate()  # external print moved the cursor below
            stream.seek(0)
            stream.truncate(0)
            # Same state, inside the rate limit: must still draw fresh
            # below the printed text, not redraw over it.
            ui.show("listening")
            redrawn = stream.getvalue()
            self.assertNotIn("\x1b[7A", redrawn)
            self.assertEqual(redrawn.count("\n"), 7)
            self.assertIn("[listening] Listening", redrawn)

    def test_tty_clear_erases_block(self):
        with tempfile.TemporaryDirectory() as tmp:
            stream = FakeTTY()
            ui = self._make_ui(stream, os.path.join(tmp, "jarvis.log"))
            ui.show("idle")
            stream.seek(0)
            stream.truncate(0)
            ui.clear()
            erased = stream.getvalue()
            self.assertIn("\x1b[7A", erased)
            self.assertIn("\x1b[K", erased)

    def test_log_writes_timestamped_lines(self):
        with tempfile.TemporaryDirectory() as tmp:
            log_file = os.path.join(tmp, "nested", "jarvis.log")
            ui = self._make_ui(io.StringIO(), log_file)
            ui.log("Listening... rms=42 max_score=0.123")
            ui.log("Audio stream error: boom")
            with open(log_file, encoding="utf-8") as handle:
                lines = handle.read().splitlines()
            self.assertEqual(len(lines), 2)
            self.assertRegex(lines[0], r"^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} Listening")
            self.assertIn("Audio stream error: boom", lines[1])

    def test_default_log_file_lives_next_to_module(self):
        ui = StatusUI(stream=io.StringIO())
        self.assertEqual(os.path.basename(ui.log_file), "jarvis.log")
        self.assertEqual(os.path.dirname(os.path.abspath(ui.log_file)),
                         os.path.dirname(os.path.abspath(__file__)))


if __name__ == "__main__":
    unittest.main()
