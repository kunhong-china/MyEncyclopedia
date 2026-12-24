"""Tests for LaTeX terminal rendering (latex_render.py)."""

import importlib.util
import io
import os
import struct
import unittest
from unittest import mock

import latex_render

FAKE_PNG = b"\x89PNG\r\n\x1a\n" + b"\x00" * 8 + struct.pack(">II", 120, 40)


class FakeTTY(io.StringIO):
    def isatty(self):
        return True


class SupportsInlineImagesTests(unittest.TestCase):
    def test_ghostty_term_detected(self):
        with mock.patch.dict(os.environ, {"TERM_PROGRAM": "ghostty", "TERM": "xterm-ghostty"}, clear=True):
            self.assertTrue(latex_render.supports_inline_images(FakeTTY()))

    def test_kitty_window_id_detected(self):
        with mock.patch.dict(os.environ, {"KITTY_WINDOW_ID": "3"}, clear=True):
            self.assertTrue(latex_render.supports_inline_images(FakeTTY()))

    def test_plain_term_not_detected(self):
        with mock.patch.dict(os.environ, {"TERM": "xterm-256color"}, clear=True):
            self.assertFalse(latex_render.supports_inline_images(FakeTTY()))
        self.assertFalse(latex_render.supports_inline_images(io.StringIO()))


class PngSizeTests(unittest.TestCase):
    def test_parses_ihdr(self):
        self.assertEqual(latex_render.png_size(FAKE_PNG), (120, 40))
        self.assertEqual(latex_render.png_size(b"not a png"), (0, 0))


class EmitInlineImageTests(unittest.TestCase):
    def test_single_chunk_header(self):
        stream = FakeTTY()
        latex_render.emit_inline_image(FAKE_PNG, stream)
        out = stream.getvalue()
        self.assertIn("\x1b_Ga=T,f=100,s=120,v=40,q=2;", out)
        self.assertTrue(out.endswith("\x1b\\\n"))

    def test_large_image_is_chunked(self):
        big = FAKE_PNG + b"\x00" * 6000
        stream = FakeTTY()
        latex_render.emit_inline_image(big, stream)
        out = stream.getvalue()
        self.assertIn(",m=1;", out)  # first chunk declares more follow
        self.assertIn("\x1b_Gm=0;", out)


class PrintRichTextTests(unittest.TestCase):
    def test_images_when_supported(self):
        stream = FakeTTY()
        emitted = []
        with mock.patch.dict(os.environ, {"TERM_PROGRAM": "ghostty"}, clear=True):
            latex_render.print_rich_text(
                "Answer: $x^2$ today", stream=stream,
                render_png=lambda latex: FAKE_PNG if latex == "x^2" else None,
                emit=lambda png, s: emitted.append(png))
        self.assertEqual(emitted, [FAKE_PNG])
        self.assertTrue(stream.getvalue().startswith("Answer: "))
        self.assertTrue(stream.getvalue().endswith(" today\n"))

    def test_unicode_fallback_when_render_fails(self):
        stream = FakeTTY()
        with mock.patch.dict(os.environ, {"TERM_PROGRAM": "ghostty"}, clear=True):
            latex_render.print_rich_text(
                "Answer: $x^2$", stream=stream,
                render_png=lambda latex: None,
                emit=lambda png, s: self.fail("emit must not be called"))
        self.assertEqual(stream.getvalue(), "Answer: x²\n")

    def test_unicode_fallback_without_terminal_support(self):
        stream = io.StringIO()
        latex_render.print_rich_text(
            r"Half is $\frac{1}{2}$.", stream=stream,
            render_png=lambda latex: FAKE_PNG,
            emit=lambda png, s: self.fail("emit must not be called"))
        self.assertEqual(stream.getvalue(), "Half is ½.\n")


@unittest.skipUnless(importlib.util.find_spec("matplotlib"), "matplotlib not installed")
class RenderMathPngTests(unittest.TestCase):
    def test_renders_real_png(self):
        png = latex_render.render_math_png(r"\frac{1}{2} + x^2")
        self.assertIsNotNone(png)
        self.assertTrue(png.startswith(b"\x89PNG"))
        width, height = latex_render.png_size(png)
        self.assertGreater(width, 10)
        self.assertGreater(height, 10)

    def test_rejects_bad_latex(self):
        self.assertIsNone(latex_render.render_math_png(r"\begin{aligned}"))


if __name__ == "__main__":
    unittest.main()
