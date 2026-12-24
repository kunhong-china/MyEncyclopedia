"""Render LaTeX math answers for the terminal.

Two tiers, best first:

1. Inline image: matplotlib's mathtext typesets the math to a PNG
   (no TeX install needed) and the Kitty graphics protocol inlines
   it in Ghostty/kitty. Needs a real TTY.
2. Unicode fallback: ``jarvis_core.render_terminal_latex`` turns
   $x^2$ into x² -- readable everywhere, no stacked fractions.

Matplotlib is imported lazily inside render_math_png so importing
this module never fails on a machine without it.
"""

import base64
import os
import re
import struct
import sys

from jarvis_core import render_terminal_latex

_MATH_RE = re.compile(r"(\$\$[^\$]+\$\$|\$[^\$]+\$)")
_CHUNK = 4096
_PNG_CACHE = {}
_CACHE_MAX = 64


def supports_inline_images(stream=None):
    """True when stdout is a TTY speaking the Kitty graphics protocol."""
    stream = stream if stream is not None else sys.stdout
    try:
        if not stream.isatty():
            return False
    except Exception:
        return False
    term_program = os.environ.get("TERM_PROGRAM", "").lower()
    term = os.environ.get("TERM", "").lower()
    return (term_program in ("ghostty", "kitty")
            or "ghostty" in term or "kitty" in term
            or bool(os.environ.get("KITTY_WINDOW_ID")))


def png_size(png_bytes):
    """(width, height) from the PNG IHDR, or (0, 0) if unparsable."""
    if len(png_bytes) < 24 or png_bytes[:8] != b"\x89PNG\r\n\x1a\n":
        return 0, 0
    width, height = struct.unpack(">II", png_bytes[16:24])
    return width, height


def render_math_png(latex, dpi=200):
    """Typeset one LaTeX expression (no $ delimiters) to PNG bytes.

    Returns None when matplotlib is missing or mathtext rejects the
    expression; callers fall back to Unicode rendering.
    """
    latex = latex.strip()
    if not latex:
        return None
    if latex in _PNG_CACHE:
        return _PNG_CACHE[latex]
    try:
        import matplotlib

        matplotlib.use("Agg")
        import matplotlib.pyplot as plt
    except Exception:
        return None
    try:
        fig = plt.figure(figsize=(max(1.0, len(latex) * 0.09), 0.6))
        fig.text(0.5, 0.5, f"${latex}$", fontsize=16, ha="center", va="center")
        import io

        buf = io.BytesIO()
        fig.savefig(buf, format="png", transparent=True, dpi=dpi,
                    bbox_inches="tight", pad_inches=0.08)
        plt.close(fig)
    except Exception:
        return None
    png = buf.getvalue()
    if len(_PNG_CACHE) >= _CACHE_MAX:
        _PNG_CACHE.clear()
    _PNG_CACHE[latex] = png
    return png


def emit_inline_image(png_bytes, stream=None):
    """Write a PNG to the terminal via the Kitty graphics protocol."""
    stream = stream if stream is not None else sys.stdout
    width, height = png_size(png_bytes)
    encoded = base64.b64encode(png_bytes).decode("ascii")
    parts = [encoded[i:i + _CHUNK] for i in range(0, len(encoded), _CHUNK)] or [""]
    header = f"a=T,f=100,s={width},v={height},q=2"
    if len(parts) == 1:
        stream.write(f"\x1b_G{header};{parts[0]}\x1b\\")
    else:
        stream.write(f"\x1b_G{header},m=1;{parts[0]}\x1b\\")
        for chunk in parts[1:-1]:
            stream.write(f"\x1b_Gm=1;{chunk}\x1b\\")
        stream.write(f"\x1b_Gm=0;{parts[-1]}\x1b\\")
    stream.write("\n")
    stream.flush()


def print_rich_text(text, stream=None, render_png=None, emit=None):
    """Print text with $...$ / $$...$$ math rendered as inline images
    when the terminal supports them, Unicode otherwise.

    Always ends with a newline. render_png/emit are injectable for
    tests; defaults use the real matplotlib renderer and Kitty
    protocol, gated on supports_inline_images().
    """
    stream = stream if stream is not None else sys.stdout
    render_png = render_png or render_math_png
    emit = emit or emit_inline_image
    use_images = supports_inline_images(stream)
    for segment in _MATH_RE.split(text or ""):
        if not segment:
            continue
        if segment.startswith("$") and segment.endswith("$") and len(segment) > 2:
            if use_images:
                png = render_png(segment.strip("$"))
                if png:
                    emit(png, stream)
                    continue
            stream.write(render_terminal_latex(segment))
        else:
            stream.write(segment)
    stream.write("\n")
    stream.flush()
