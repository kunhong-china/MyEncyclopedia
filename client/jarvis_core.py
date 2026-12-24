"""Pure, dependency-free helpers for the Jarvis client.

Kept separate from main.py so the voice-loop logic (wake-word threshold,
transcription plumbing, streaming-token buffering) can be unit tested
without a microphone, openwakeword, faster-whisper, or a network.
"""

import io
import json
import re
import wave
from dataclasses import dataclass, field


@dataclass
class ClientConfig:
    server_url: str = "ws://localhost:8080/ws"
    wake_word: str = "jarvis"
    wake_word_threshold: float = 0.5
    # Sensitivity in noise: a score at/above low_threshold for
    # confirm_chunks consecutive chunks also triggers detection.
    wake_word_low_threshold: float = 0.3
    wake_word_confirm: int = 2
    # Conversation language: "en" or "zh" (Mandarin). The wake word
    # stays English ("Hey Jarvis"); only STT/TTS/replies change.
    language: str = "en"
    stt_model_size: str = "base"
    recording_duration: float = 5.0
    reconnect_delay: float = 5.0
    # Application-level ping: the server drops connections idle for
    # 5 minutes, so the client pings well before that while listening.
    keepalive_interval: float = 30.0
    response_idle_timeout: float = 15.0
    response_first_token_timeout: float = 90.0
    vad_rms_threshold: float = 0.0  # 0 => adaptive (calibrate from noise floor)
    vad_min_duration: float = 2.0
    vad_min_speech_duration: float = 0.5
    vad_no_speech_timeout: float = 3.0
    vad_max_duration: float = 10.0
    vad_silence_duration: float = 1.0
    vision_enabled: bool = False
    # Where captured vision frames are saved for debugging ("" =
    # a `snapshots/` directory next to main.py).
    snapshot_dir: str = ""
    # Where verbose client diagnostics go ("" = `jarvis.log` next to
    # main.py); the terminal only shows status art and conversation.
    log_file: str = ""
    # TTS: "auto" prefers local engines (piper, then espeak) and only
    # falls back to the online edge-tts service; "piper", "espeak", or
    # "edge" force a single engine. Local first avoids edge-tts 503s.
    tts_engine: str = "auto"
    # Empty = per-language default (see default_piper_voice).
    tts_voice: str = ""
    piper_voice_path: str = ""


def _as_float(env, key, default):
    try:
        return float(env.get(key, default))
    except (TypeError, ValueError):
        return float(default)


def _as_bool(env, key, default=False):
    value = str(env.get(key, default)).strip().lower()
    return value in ("1", "true", "yes", "on")


def parse_config(env):
    """Build a ClientConfig from a mapping (e.g. os.environ)."""
    cfg = ClientConfig(
        server_url=str(env.get("JARVIS_SERVER_URL", ClientConfig.server_url)),
        wake_word=str(env.get("WAKE_WORD", ClientConfig.wake_word)),
        wake_word_threshold=_as_float(env, "WAKE_WORD_THRESHOLD", 0.5),
        wake_word_low_threshold=_as_float(env, "WAKE_WORD_LOW_THRESHOLD", 0.3),
        wake_word_confirm=int(_as_float(env, "WAKE_WORD_CONFIRM", 2)),
        language=normalize_language(env.get("LANGUAGE", "en")),
        stt_model_size=str(env.get("STT_MODEL_SIZE", ClientConfig.stt_model_size)),
        recording_duration=_as_float(env, "RECORDING_DURATION", 5.0),
        reconnect_delay=_as_float(env, "RECONNECT_DELAY", 5.0),
        keepalive_interval=_as_float(env, "KEEPALIVE_INTERVAL", 30.0),
        response_idle_timeout=_as_float(env, "RESPONSE_IDLE_TIMEOUT", 15.0),
        response_first_token_timeout=_as_float(env, "RESPONSE_FIRST_TOKEN_TIMEOUT", 90.0),
        vad_rms_threshold=_as_float(env, "VAD_RMS_THRESHOLD", 0.0),
        vad_min_duration=_as_float(env, "VAD_MIN_DURATION", 2.0),
        vad_min_speech_duration=_as_float(env, "VAD_MIN_SPEECH_DURATION", 0.5),
        vad_no_speech_timeout=_as_float(env, "VAD_NO_SPEECH_TIMEOUT", 3.0),
        vad_max_duration=_as_float(env, "VAD_MAX_DURATION", 10.0),
        vad_silence_duration=_as_float(env, "VAD_SILENCE_DURATION", 1.0),
        vision_enabled=_as_bool(env, "VISION_ENABLED", False),
        snapshot_dir=str(env.get("SNAPSHOT_DIR", "")).strip(),
        log_file=str(env.get("JARVIS_LOG_FILE", "")).strip(),
        tts_engine=str(env.get("TTS_ENGINE", "auto")).strip().lower() or "auto",
        tts_voice=str(env.get("TTS_VOICE", "")).strip(),
        piper_voice_path=str(env.get("PIPER_VOICE", "")).strip(),
    )
    cfg.wake_word_threshold = min(1.0, max(0.0, cfg.wake_word_threshold))
    cfg.wake_word_low_threshold = min(cfg.wake_word_threshold, max(0.0, cfg.wake_word_low_threshold))
    cfg.wake_word_confirm = max(1, cfg.wake_word_confirm)
    cfg.recording_duration = max(0.1, cfg.recording_duration)
    cfg.reconnect_delay = max(0.0, cfg.reconnect_delay)
    cfg.keepalive_interval = max(1.0, cfg.keepalive_interval)
    return cfg


_ZH_ALIASES = {"zh", "zh-cn", "zh_cn", "chinese", "mandarin", "中文"}


def normalize_language(value):
    """Map LANGUAGE env values to "zh" (Mandarin) or "en"."""
    return "zh" if str(value).strip().lower() in _ZH_ALIASES else "en"


def default_piper_voice(language):
    return "zh_CN-huayan-medium" if normalize_language(language) == "zh" else "en_US-lessac-medium"


def edge_voice_for(language):
    return "zh-CN-XiaoxiaoNeural" if normalize_language(language) == "zh" else "en-US-GuyNeural"


def espeak_voice_for(language):
    return "zh" if normalize_language(language) == "zh" else "en"


class WakeWordDetector:
    """Stateful wake-word detection tuned for noisy rooms.

    A score at/above the high threshold triggers immediately. In
    noise the wake word often only reaches a lower score, so a score
    at/above low_threshold for confirm_chunks consecutive chunks
    (160 ms at 80 ms/chunk) also triggers; a dip below the low
    threshold resets the streak.
    """

    def __init__(self, threshold=0.5, low_threshold=0.3, confirm_chunks=2):
        self.threshold = threshold
        self.low_threshold = min(threshold, low_threshold)
        self.confirm_chunks = max(1, confirm_chunks)
        self._streak = 0

    def reset(self):
        self._streak = 0

    def feed(self, predictions, wake_word):
        score = float(predictions.get(wake_word, 0.0)) if isinstance(predictions, dict) else 0.0
        if score >= self.threshold:
            self._streak = 0
            return True
        if score >= self.low_threshold:
            self._streak += 1
            if self._streak >= self.confirm_chunks:
                self._streak = 0
                return True
            return False
        self._streak = 0
        return False


def wake_word_detected(predictions, wake_word, threshold):
    """openwakeword predict() returns {model_name: score}; a non-empty dict
    is always truthy, so the score must be compared explicitly."""
    if not isinstance(predictions, dict):
        return False
    try:
        return float(predictions.get(wake_word, 0.0)) >= threshold
    except (TypeError, ValueError):
        return False


def rms_level(frame_bytes):
    """RMS amplitude of a little-endian int16 PCM frame (0 for empty data)."""
    import struct
    count = len(frame_bytes) // 2
    if count == 0:
        return 0.0
    samples = struct.unpack("<%dh" % count, frame_bytes[: count * 2])
    return (sum(s * s for s in samples) / count) ** 0.5


def pcm_frames_to_wav_bytes(frames, sample_rate=16000):
    """Join int16 PCM frames and wrap them in a WAV container for Whisper."""
    buffer = io.BytesIO()
    with wave.open(buffer, "wb") as wav:
        wav.setnchannels(1)
        wav.setsampwidth(2)
        wav.setframerate(sample_rate)
        for frame in frames:
            wav.writeframes(frame)
    return buffer.getvalue()


_WAKE_WORD_RE = re.compile(
    r"^\s*(?:hey|hi|ok|okay)?[,\s]*"
    r"(?:jarvis|javis|jervis|jarvus)[,.!\s]*",
    re.IGNORECASE,
)


def strip_wake_word(text):
    """Remove leading wake-word utterances from a transcript.

    The VAD starts recording on the wake word itself, so transcripts
    commonly begin with "Hey Jarvis" (STT often hears "hey javis").
    For interrupted prompts that prefix would pollute the combined
    LLM input, and a wake-word-only follow-up is not a real input at
    all. Repeated prefixes are stripped; returns "" when nothing
    but wake words was said.
    """
    cleaned = (text or "").strip()
    while True:
        stripped = _WAKE_WORD_RE.sub("", cleaned).strip()
        if stripped == cleaned:
            return cleaned
        cleaned = stripped


def transcribe_frames(transcriber, frames, sample_rate=16000, language="en"):
    """Transcribe PCM frames with a faster-whisper-style model.

    `transcriber` is any object with transcribe(wav_bytes, ...) returning
    an iterable of segment objects/dicts with a `text` attribute/key.
    Returns stripped text, or "" when nothing was recorded/said.
    """
    if not frames:
        return ""
    wav_bytes = pcm_frames_to_wav_bytes(frames, sample_rate)
    segments, _info = transcriber.transcribe(io.BytesIO(wav_bytes), language=language)
    parts = []
    for segment in segments:
        text = getattr(segment, "text", None)
        if text is None and isinstance(segment, dict):
            text = segment.get("text", "")
        if text:
            parts.append(str(text).strip())
    return " ".join(parts).strip()


VISION_PHRASES = (
    "what do you see", "look at this", "look at that", "have a look",
    "see this", "can you see", "what am i holding", "what's in front",
    "what is in front", "show you", "what is this", "what's this",
    "take a photo", "take a picture", "snapshot", "look here",
    # Real Whisper transcripts are looser than the examples above:
    # "take a look is your camera", "solve the problem in this picture".
    # Any mention of looking at a picture/photo/camera means vision.
    "take a look", "look at", "picture", "photo", "camera",
    "what is that", "what's that", "describe this", "glance",
)

def is_vision_prompt(text):
    """True when the transcript asks Jarvis to look at the camera."""
    lower = (text or "").strip().lower()
    return any(phrase in lower for phrase in VISION_PHRASES)

# The client's own "Snapshot taken." acknowledgement, as heard back
# through the mic (Whisper often hears "snack shot taken"). A
# transcript that is only this is our own speech echoing, not input.
_ACK_ECHO_PHRASES = ("snapshot taken", "snack shot taken")

def is_ack_echo(text):
    """True when the transcript is just the snapshot acknowledgement echoing."""
    normalized = (text or "").strip().lower().rstrip("!.?").strip()
    return normalized in _ACK_ECHO_PHRASES


# Whole-utterance farewells that shut the client down ("Hey Jarvis,
# bye"). Matched after _record_prompt has stripped the wake word, so
# only the farewell itself needs to match; anything longer (e.g.
# "say bye to my cat") is a normal prompt.
_SHUTDOWN_PHRASES = (
    "bye", "bye bye", "goodbye", "see you", "see you later",
    "see you soon", "see you tomorrow",
)


def is_shutdown_prompt(text):
    """True when the transcript is just a farewell, e.g. 'bye bye'."""
    normalized = " ".join(
        (text or "").strip().lower().replace("-", " ").rstrip("!.?").split())
    return normalized in _SHUTDOWN_PHRASES


def encode_prompt(text):
    return json.dumps({"type": "prompt", "content": text})


def encode_cancel():
    return json.dumps({"type": "cancel", "content": ""})


def encode_ping():
    return json.dumps({"type": "ping", "content": ""})


def combine_prompts(first, second):
    """Join an interrupted prompt with its follow-up voice input.

    The later input is concatenated onto the original LLM input so
    the model answers the combined request, e.g.
    "What's the weather?" + "in Sydney" -> "What's the weather? in Sydney".
    """
    first = (first or "").strip()
    second = (second or "").strip()
    if not first:
        return second
    if not second:
        return first
    return f"{first} {second}"


def parse_message(raw):
    """Parse one server message; return None for non-JSON / non-dict input."""
    try:
        data = json.loads(raw)
    except (TypeError, ValueError):
        return None
    return data if isinstance(data, dict) else None


class SentenceBuffer:
    """Accumulate streamed tokens and release only complete sentences,
    so TTS speaks fluent sentences instead of one token at a time."""

    # ASCII terminators need a following space (so "3.14" is not a
    # cut); Chinese terminators are followed directly by the next
    # sentence, so they cut unconditionally.
    _TERMINATORS = ".!?"
    _CJK_TERMINATORS = "。！？"

    def __init__(self):
        self._pending = ""

    def feed(self, token):
        self._pending += token
        ready = []
        while True:
            cut = None
            for i, ch in enumerate(self._pending):
                if ch in self._CJK_TERMINATORS:
                    cut = i + 1
                    break
                if ch in self._TERMINATORS and (i + 1 == len(self._pending) or self._pending[i + 1].isspace()):
                    cut = i + 1
                    break
            if cut is None:
                break
            ready.append(self._pending[:cut].strip())
            self._pending = self._pending[cut:]  # keep separator space for the next sentence
        return [s for s in ready if s]

    def flush(self):
        text, self._pending = self._pending.strip(), ""
        return text or None


_MD_LINK_RE = re.compile(r"\[([^\]]+)\]\([^)]*\)")
_MD_LINE_MARKER_RE = re.compile(r"(?m)^\s*(?:#{1,6}\s+|[-*•]\s+|>\s*)")


def clean_spoken_text(text):
    """Strip markdown so TTS does not read out formatting.

    LLM answers arrive with **bold**, *italic*, bullet lists, links
    and headings; Piper/espeak/edge-tts would otherwise pronounce
    '*' as "asterisk". Display keeps the markdown; only speech is
    cleaned. Returns "" if nothing speakable remains.
    """
    if not text:
        return ""
    cleaned = _MD_LINK_RE.sub(r"\1", text)
    cleaned = _MD_LINE_MARKER_RE.sub("", cleaned)
    # Emphasis / code markers, paired or stray.
    cleaned = re.sub(r"\*\*|__|`|~~", "", cleaned)
    cleaned = cleaned.replace("*", "").replace("`", "")
    # LaTeX math from vision answers: "$20$" / "$$x^2$$" would be
    # pronounced "dollar ... dollar" by TTS. Strip the $ delimiters
    # and say the common operators in words instead.
    cleaned = re.sub(r"\$\$?([^$]+)\$\$?", r"\1", cleaned)
    for _ in range(3):
        cleaned = re.sub(r"\\frac\{([^{}]*)\}\{([^{}]*)\}", r"\1 over \2", cleaned)
        cleaned = re.sub(r"\\sqrt\{([^{}]*)\}", r"square root of \1", cleaned)
    cleaned = re.sub(r"\\(times|cdot)\b", " times ", cleaned)
    cleaned = re.sub(r"\\div\b", " divided by ", cleaned)
    cleaned = re.sub(r"\\pm\b", " plus or minus ", cleaned)
    cleaned = re.sub(r"\\(leq|le)\b", " less than or equal to ", cleaned)
    cleaned = re.sub(r"\\(geq|ge)\b", " greater than or equal to ", cleaned)
    cleaned = re.sub(r"\\approx\b", " approximately ", cleaned)
    cleaned = re.sub(r"\\neq\b", " not equal to ", cleaned)
    cleaned = cleaned.replace("^", " to the power ").replace("$", "")
    cleaned = re.sub(r"\\([A-Za-z]+)", r"\1", cleaned)  # \alpha -> alpha
    cleaned = re.sub(r"\s+", " ", cleaned).strip()
    return cleaned


# CJK Unified Ideographs (incl. extensions), kana, Hangul, and
# CJK punctuation -- characters an English voice cannot pronounce
# (Piper's English model says "Chinese letter" for each glyph).
_CJK_RANGES = ((0x3400, 0x4DBF), (0x4E00, 0x9FFF), (0x3040, 0x30FF),
               (0xAC00, 0xD7AF), (0xF900, 0xFAFF), (0x3000, 0x303F))

def is_cjk_char(ch):
    code = ord(ch)
    return any(lo <= code <= hi for lo, hi in _CJK_RANGES)

def has_cjk(text):
    return bool(text) and any(is_cjk_char(ch) for ch in text)

def split_by_script(text):
    """Split text into (segment, "zh"|"en") runs by script.

    Consecutive CJK characters form a "zh" segment; everything else
    (Latin, digits, ASCII punctuation) forms an "en" segment. Used
    so Mandarin runs can be spoken by a Mandarin voice instead of
    being read out as "Chinese letter" by the English voice.
    """
    segments = []
    for ch in text or "":
        language = "zh" if is_cjk_char(ch) else "en"
        if segments and segments[-1][1] == language:
            segments[-1] = (segments[-1][0] + ch, language)
        else:
            segments.append((ch, language))
    return [(segment.strip(), language) for segment, language in segments if segment.strip()]


_SUPERSCRIPTS = str.maketrans("0123456789+-=()abcefnpx", "⁰¹²³⁴⁵⁶⁷⁸⁹⁺⁻⁼⁽⁾ᵃᵇᶜᵉᶠⁿᵖˣ")
_SUBSCRIPTS = str.maketrans("0123456789+-=()abcdefnpx", "₀₁₂₃₄₅₆₇₈₉₊₋₌₍₎ₐᵦ𝒄𝒅ₑ𝒇ₙₚₓ")
_GREEK = {"alpha": "α", "beta": "β", "gamma": "γ", "delta": "δ", "theta": "θ",
          "lambda": "λ", "mu": "μ", "sigma": "σ", "phi": "φ", "pi": "π",
          "infty": "∞", "epsilon": "ε", "omega": "ω", "Delta": "Δ", "Pi": "Π"}
_MATH_SYMBOLS = {"times": "×", "cdot": "·", "div": "÷", "pm": "±",
                 "leq": "≤", "le": "≤", "geq": "≥", "ge": "≥",
                 "approx": "≈", "neq": "≠", "rightarrow": "→", "leftarrow": "←",
                 "ldots": "…", "cdots": "⋯", "in": "∈", "notin": "∉"}
_VULGAR_FRACTIONS = {("1", "2"): "½", ("1", "3"): "⅓", ("2", "3"): "⅔",
                     ("1", "4"): "¼", ("3", "4"): "¾", ("1", "5"): "⅕",
                     ("2", "5"): "⅖", ("3", "5"): "⅗", ("4", "5"): "⅘",
                     ("1", "6"): "⅙", ("5", "6"): "⅚", ("1", "8"): "⅛",
                     ("3", "8"): "⅜", ("5", "8"): "⅝", ("7", "8"): "⅞"}

def _latex_group_to_unicode(inner):
    """Best-effort Unicode for one braced group, e.g. {10} -> 10."""
    return _latex_to_unicode(inner)

def _latex_to_unicode(math):
    # Text-like commands first: \text{...} / \mathbf{...} -> contents.
    for _ in range(3):
        math = re.sub(r"\\(?:text|mathbf|mathrm|operatorname|mbox)\{([^{}]*)\}", r"\1", math)
        math = re.sub(r"\\frac\{([^{}]*)\}\{([^{}]*)\}",
                      lambda m: _VULGAR_FRACTIONS.get((m.group(1), m.group(2)),
                                                      f"{_latex_group_to_unicode(m.group(1))}/{_latex_group_to_unicode(m.group(2))}"),
                      math)
        math = re.sub(r"\\sqrt\{([^{}]*)\}", r"√\1", math)
        math = re.sub(r"\\sqrt([^\s{}])", r"√\1", math)
    math = re.sub(r"\\(?:left|right|displaystyle|limits|nolimits)\b", "", math)
    math = re.sub(r"\\([A-Za-z]+)", lambda m: _GREEK.get(m.group(1), _MATH_SYMBOLS.get(m.group(1), m.group(1))), math)
    # Exponents / subscripts: ^{...} / ^x, _{...} / _x.
    def _script(match, table):
        inner = match.group(1) or match.group(2) or ""
        converted = inner.translate(table)
        return converted if converted != inner else f"^{{{inner}}}" if "^" in match.group(0) else f"_{{{inner}}}"
    math = re.sub(r"\^\{([^{}]*)\}|\^([^\s{}])", lambda m: _script(m, _SUPERSCRIPTS), math)
    math = re.sub(r"_\{([^{}]*)\}|_([^\s{}])", lambda m: _script(m, _SUBSCRIPTS), math)
    math = math.replace(r"\{", "{").replace(r"\}", "}")
    math = re.sub(r"\{([^{}]*)\}", r"\1", math)  # bare {x} -> x
    return math

def render_terminal_latex(text):
    """Render $...$ / $$...$$ LaTeX as Unicode for plain terminals.

    A terminal has no LaTeX typesetter, so this is a readable
    approximation -- $x^2$ becomes x², $\\frac{1}{2}$ becomes ½,
    $\\times$ becomes × -- not stacked fractions or full TeX.
    Text outside math spans is returned unchanged.
    """
    if not text or "$" not in text:
        return text or ""
    return re.sub(r"\$\$([^\$]+)\$\$|\$([^\$]+)\$",
                  lambda m: _latex_to_unicode(m.group(1) or m.group(2)), text)


class MathDisplayBuffer:
    """Streaming-safe math display for token-by-token printing.

    Holds back an incomplete trailing $...$ segment and converts
    completed ones to Unicode, so a "$" split across websocket
    chunks never leaks raw LaTeX onto the terminal. Inline images
    are not used here (the cursor moves with every token); the
    vision path renders full answers with latex_render instead.
    """

    def __init__(self):
        self._pending = ""

    @staticmethod
    def _find_math(text):
        """(start, end, width) of the first math span, or (-1, -1, 0)."""
        if "$$" in text:
            start = text.find("$$")
            return start, text.find("$$", start + 2), 2
        start = text.find("$")
        if start >= 0:
            return start, text.find("$", start + 1), 1
        return -1, -1, 0

    def feed(self, chunk):
        self._pending += chunk or ""
        out = []
        while True:
            start, end, width = self._find_math(self._pending)
            if start < 0:
                out.append(self._pending)
                self._pending = ""
                break
            if end < 0:
                out.append(self._pending[:start])
                self._pending = self._pending[start:]
                break
            out.append(self._pending[:start])
            out.append(render_terminal_latex(self._pending[start:end + width]))
            self._pending = self._pending[end + width:]
        return "".join(out)

    def flush(self):
        """Return any held-back remainder verbatim (unmatched $)."""
        rest, self._pending = self._pending, ""
        return rest


# Local engines first: piper is neural and offline; espeak-ng is a
# tiny system fallback; edge-tts is the online service (can 503).
_LOCAL_FIRST = ("piper", "espeak", "edge")


def tts_engine_order(engine, language="en"):
    """Engines to try, in order, for a configured TTS_ENGINE value.

    For Mandarin, "auto" tries the online neural edge-tts voice
    first: local Piper only has a medium-quality zh voice and
    sounds robotic, whereas edge-tts Mandarin is far more natural.
    Piper (offline) and espeak remain as fallbacks.
    """
    engine = str(engine).strip().lower()
    if engine == "auto":
        if normalize_language(language) == "zh":
            return ["edge", "piper", "espeak"]
        return list(_LOCAL_FIRST)
    if engine in _LOCAL_FIRST:
        return [engine]
    return list(_LOCAL_FIRST)  # unknown value: behave like auto


def resolve_piper_voice(cfg):
    """Absolute path to the Piper voice .onnx file for this config."""
    if cfg.piper_voice_path:
        return cfg.piper_voice_path
    import os
    voice = cfg.tts_voice or default_piper_voice(cfg.language)
    return os.path.expanduser(f"~/.local/share/piper/{voice}.onnx")


def piper_command(voice_path, output_path):
    """Piper argv; text is piped on stdin, WAV written to output_path."""
    return ["piper", "--model", voice_path, "--output_file", output_path]


def espeak_command(binary, output_path, text, voice="en"):
    """espeak/espeak-ng argv writing WAV to output_path."""
    return [binary, "-v", voice, "-w", output_path, text]


def player_commands(path="output.mp3"):
    """Audio-player fallbacks as argv lists (never shell strings).

    ALSA players come first so playback works on a bare TTY console
    with no graphical session / PulseAudio-PipeWire server running.
    WAV (piper/espeak) uses aplay; MP3 (edge-tts) uses mpg123 with
    the ALSA output explicitly selected.
    """
    ffplay = ["ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", path]
    if path.lower().endswith(".wav"):
        return [
            ["aplay", "-q", path],
            ["mpg123", "-o", "alsa", "-q", path],
            ["paplay", path],
            ffplay,
        ]
    return [
        ["mpg123", "-o", "alsa", "-q", path],
        ["mpg123", "-q", path],
        ["paplay", path],
        ffplay,
    ]


class EnergyVAD:
    """Voice activity detection over int16 PCM frames.

    Fixed RMS thresholds fail on real microphones: the laptop measured
    here has a ~400 RMS noise floor with speech peaking at 1500-2000,
    so a fixed 500 threshold flickers. With ``rms_threshold=0`` (the
    default) the threshold is calibrated from the quietest frame in the
    first ``calibration_duration`` seconds (``3x`` that floor, clamped
    to [200, 1200]). Recording only stops on silence after a minimum
    duration and a minimum amount of actual speech, so a pause between
    the wake word and the prompt no longer aborts the recording; if no
    speech appears at all it gives up after ``no_speech_timeout``.
    """

    def __init__(self, rms_threshold=0.0, silence_duration=1.0, max_duration=10.0,
                 min_duration=2.0, min_speech_duration=0.5, no_speech_timeout=3.0,
                 calibration_duration=0.5):
        self.fixed_threshold = rms_threshold or 0.0
        self.threshold = rms_threshold or 500.0  # provisional during calibration
        self.silence_duration = silence_duration
        self.max_duration = max_duration
        self.min_duration = min_duration
        self.min_speech_duration = min_speech_duration
        self.no_speech_timeout = no_speech_timeout
        self.calibration_duration = calibration_duration
        self.speech_seen = False
        self.speech_duration = 0.0
        self._started_at = None
        self._last_speech_at = None
        self._prev_now = None
        self._calibrating = False
        self._calibration_rms = []

    def start(self, now):
        self.speech_seen = False
        self.speech_duration = 0.0
        self._started_at = now
        self._last_speech_at = now
        self._prev_now = now
        self._calibration_rms = []
        self._calibrating = self.fixed_threshold == 0.0
        self.threshold = self.fixed_threshold or 500.0

    def is_speech(self, frame_bytes):
        return rms_level(frame_bytes) >= self.threshold

    def _finish_calibration(self, now):
        levels = self._calibration_rms
        if levels:
            self.threshold = min(1200.0, max(200.0, min(levels) * 3.0))
            loud = sum(1 for level in levels if level >= self.threshold)
            if loud:
                self.speech_seen = True
                self.speech_duration = loud * 0.08  # 80 ms chunks
                self._last_speech_at = now

    def update(self, frame_bytes, now):
        """Feed one frame; return 'done' when recording should stop."""
        if self._started_at is None:
            self.start(now)
        dt = 0.08 if self._prev_now is None else max(0.0, now - self._prev_now)
        self._prev_now = now
        if self._calibrating:
            self._calibration_rms.append(rms_level(frame_bytes))
            if now - self._started_at >= self.calibration_duration:
                self._calibrating = False
                self._finish_calibration(now)
            return "continue"
        if self.is_speech(frame_bytes):
            self.speech_seen = True
            self.speech_duration += dt
            self._last_speech_at = now
        if now - self._started_at >= self.max_duration:
            return "done"
        if not self.speech_seen and now - self._started_at >= self.no_speech_timeout:
            return "done"
        if (self.speech_seen and now - self._started_at >= self.min_duration
                and self.speech_duration >= self.min_speech_duration
                and now - self._last_speech_at >= self.silence_duration):
            return "done"
        return "continue"


# openwakeword 0.4.x loads pre-trained models by file path, not by name:
# Model(wakeword_model_paths=[...]). The registry keys below are the
# names in openwakeword.models; prediction dicts are keyed by the ONNX
# file stem (e.g. "hey_jarvis_v0.1"), derived from the model path.
WAKE_WORD_REGISTRY = {
    "jarvis": "hey_jarvis",
    "hey_jarvis": "hey_jarvis",
    "alexa": "alexa",
    "hey_mycroft": "hey_mycroft",
    "timer": "timer",
    "weather": "weather",
}


def wakeword_registry_name(wake_word):
    """Map a user-facing wake word (WAKE_WORD) to an openwakeword.models key."""
    return WAKE_WORD_REGISTRY.get(wake_word.strip().lower(), wake_word.strip())


def select_input_device(device_infos):
    """Pick a microphone index from PyAudio device-info dicts.

    Prefer PulseAudio/PipeWire/default sources, then any non-``hw:``
    device, then the first input-capable device. Opening a raw ``hw:``
    device directly can fail on ALSA setups where only the mixer works.
    """
    candidates = [(i, info) for i, info in enumerate(device_infos)
                  if info.get("maxInputChannels", 0) > 0]
    if not candidates:
        return 0
    for index, info in candidates:
        name = str(info.get("name", "")).lower()
        if any(marker in name for marker in ("pulse", "pipewire", "default")):
            return index
    for index, info in candidates:
        if not str(info.get("name", "")).startswith("hw:"):
            return index
    return candidates[0][0]


def pcm_to_int16_array(chunk_bytes):
    """Convert a raw PyAudio chunk to the int16 ndarray openwakeword expects.

    Passing raw bytes instead makes AudioFeatures iterate byte values
    (0-255) rather than 16-bit samples, so predictions stay near zero.
    """
    import numpy as np

    return np.frombuffer(chunk_bytes, dtype=np.int16)
