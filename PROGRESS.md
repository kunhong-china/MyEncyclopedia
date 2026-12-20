# Project Jarvis - Progress & Summary

Status as of 2026-12-21: skeleton/demo. The Go server builds and streams
from Ollama; the Python client voice loop was broken (STT never used,
hardcoded prompt, first-token-only response handling). This file tracks
the autopilot run that fixes it, one task at a time. Each task is ticked
only after its tests pass, and each tick lands in its own commit.

## Todo

- [x] 1. Cleanup & baseline: `.gitignore`, fix `requirements.txt`, unify model name, remove tracked `__pycache__`, add first tests
- [ ] 2. Fix the voice loop: `faster-whisper` STT, wake-word threshold, real transcription, streaming-token TTS buffering, real reconnection
- [ ] 3. Server tests & multi-client session isolation
- [ ] 4. Tools: math + Wikipedia (server-side, no LangChain dependency)
- [ ] 5. Real news briefing: fetch RSS feeds for the 6 AM scheduler, fall back gracefully
- [ ] 6. VAD (energy-based, replacing fixed-length blind recording) + webcam/vision plumbing (disabled by default)
- [ ] 7. Dashboard + end-to-end software verification (mock-Ollama integration test); hardware smoke checklist

## Summaries

### 1. Cleanup & baseline - done

- Added this file and `.gitignore` (`.env`, `venv/`, `__pycache__/`,
  `output.mp3`, news-search dumps, built binaries).
- Removed tracked `client/__pycache__/main.cpython-312.pyc`.
- `client/requirements.txt`: `fast-whisper` -> `faster-whisper` (the real
  PyPI package), `pyaudio` -> `PyAudio`; moved system packages
  (`portaudio19-dev`, `mpg123`) out of pip requirements into a comment.
- Unified the model on `gemma4:31b`: `server/.env.example` no longer
  says `gemma2:27b`; added `WAKE_WORD_THRESHOLD` to `client/.env.example`.
- Verification: `go test ./...` in `server/` (new `config_test.go`:
  `getEnv`, message JSON round-trip, empty initial briefing) and
  `python3 -m py_compile client/main.py`.

## Commit log

| # | Task | Tests |
|---|------|-------|
| 1 | Cleanup & baseline | `go test ./...` (server), `py_compile` |
