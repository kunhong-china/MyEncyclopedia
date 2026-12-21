# Project Jarvis - Progress & Summary

Status as of 2026-12-21: skeleton/demo. The Go server builds and streams
from Ollama; the Python client voice loop was broken (STT never used,
hardcoded prompt, first-token-only response handling). This file tracks
the autopilot run that fixes it, one task at a time. Each task is ticked
only after its tests pass, and each tick lands in its own commit.

## Todo

- [x] 1. Cleanup & baseline: `.gitignore`, fix `requirements.txt`, unify model name, remove tracked `__pycache__`, add first tests
- [x] 2. Fix the voice loop: `faster-whisper` STT, wake-word threshold, real transcription, streaming-token TTS buffering, real reconnection
- [x] 3. Server tests & multi-client session isolation
- [x] 4. Tools: math + Wikipedia (server-side, no LangChain dependency)
- [x] 5. Real news briefing: fetch RSS feeds for the 6 AM scheduler, fall back gracefully
- [x] 6. VAD (energy-based, replacing fixed-length blind recording) + webcam/vision plumbing (disabled by default)
- [x] 7. Dashboard + end-to-end software verification (mock-Ollama integration test); hardware smoke checklist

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


### 2. Fix the voice loop - done

- Extracted dependency-free logic into `client/jarvis_core.py`
  (config parsing, wake-word score threshold, PCM->WAV, transcription,
  prompt encoding, sentence buffering, argv player list) and rewrote
  `client/main.py` on top of it with lazy heavy imports.
- STT now actually runs: after wake-word detection the client records
  for `RECORDING_DURATION` and transcribes with `faster-whisper`
  (`WhisperModel`), sending the real transcript instead of
  "Processing your request...".
- Wake-word detection compares the `predict()` score against
  `WAKE_WORD_THRESHOLD` instead of testing dict truthiness.
- Responses accumulate `response_token` messages until the new server
  `response_done` terminator; complete sentences are spoken via
  `SentenceBuffer`, and TTS uses `subprocess.run` argv lists (no shell).
- Connection failures retry in an outer reconnect loop with
  `RECONNECT_DELAY` instead of a dead comment.
- Verification: `python3 -m unittest test_jarvis_core` (9 tests) in
  `client/`, `go vet ./... && go test ./...` in `server/`.


### 3. Server tests & multi-client session isolation - done

- Extracted route wiring into `newRouter()` (used by both `main` and
  tests); added `registerClient`/`unregisterClient`/`clientCount` and a
  buffered (32) token channel so a disconnected client cannot wedge
  `OllamaClient.Generate`.
- `CheckOrigin` no longer allows every origin: non-browser clients
  (no Origin) and localhost/LAN origins pass, public origins are
  rejected (`isAllowedOrigin`).
- Verification: `go test -v ./...` in `server/` - Ollama streaming and
  connection-error tests, origin/count/health tests, and an integration
  test running two concurrent WebSocket clients against a mock Ollama
  (both receive `Hello world!` + `response_done`; count drains to 0).
  9 tests total.


### 4. Tools: math + Wikipedia - done

- New `server/tools.go`: prompts are tried against tools before the LLM.
  Math uses a hand-written recursive-descent parser (no eval) for
  `+ - * / % ^`, parentheses and unary minus, with division-by-zero
  handled and malformed input falling back to the LLM. Wikipedia uses
  the REST summary API (`WIKIPEDIA_BASE`, default en.wikipedia.org),
  extracting the topic from "tell me about / who is / wikipedia: ..."
  and falling back to the LLM on 404/bad JSON.
- Verification: `go test ./...` in `server/` - math, topic extraction,
  Wikipedia fetch (mock HTTP server), and an integration test proving
  "What is 6 * 7?" is answered "42" with Ollama unreachable.


### 5. Real news briefing - done

- New `server/news.go`: RSS 2.0 and Atom parsing (HTML-stripped,
  entity-unescaped descriptions), best-effort multi-feed fetch with
  de-duplication and cap, `NEWS_FEEDS` config. The 6 AM scheduler
  fetches up to 5 headlines and asks the model to summarise only those
  (no invented facts); on any feed failure it falls back to the
  previous generated briefing. Added `isBriefingTime` and
  `Scheduler.LastBriefingAt()` for the dashboard.
- Verification: `go test ./...` in `server/` - RSS/Atom parsing,
  dead-feed skipping/dedup, prompt formatting, and an integration test
  proving the Ollama prompt contains a fetched headline and the
  briefing is cached.


### 6. VAD + webcam/vision plumbing - done

- `EnergyVAD` in `client/jarvis_core.py` (pure, unit-tested): record
  while speech is present, stop after `VAD_SILENCE_DURATION` of quiet
  audio or at `VAD_MAX_DURATION`; `_record_prompt` now uses it instead
  of blind fixed-length recording (and returns empty on silence-only).
- Vision is plumbing only, disabled by default (`VISION_ENABLED`,
  `VISION_MODEL`): `client/vision.py` captures one JPEG via lazily
  imported OpenCV and POSTs it to the new server `/vision` endpoint,
  which returns 503 when unconfigured and otherwise forwards the frame
  to Ollama `/api/chat` with a vision model. The client triggers it
  for "what do you see" prompts. Real vision quality depends on the
  model the user configures; no model is bundled.
- Verification: `python3 -m unittest test_vad_vision test_jarvis_core`
  (15 tests) and `go test ./...` in `server/` (23 tests, incl. vision
  503 / Ollama forwarding / bad-request).


### 7. Dashboard + end-to-end software verification - done (software)

- New `/dashboard` page (server/dashboard.go): model, Ollama endpoint,
  active-client count, last briefing time, and the cached briefing
  (HTML-escaped). No JavaScript or assets.
- End-to-end software tests: `server/e2e_test.go` drives the real
  handlers against a mock Ollama (LLM stream, then math tool on the
  same connection, then disconnect drain); `client/test_e2e_client.py`
  drives `_collect_response` with a fake WebSocket/TTS stub and proved
  a SentenceBuffer space bug, now fixed.
- Verification: `go test ./...` in `server/` (25 tests) and
  `python3 -m unittest discover -s client -p 'test_*.py'` (17 tests).

#### Manual hardware verification - not automatable in this environment

- [x] On the Ubuntu server: start the server with `muse_512k`, confirm
      `curl localhost:8080/health` and `/dashboard` (verified by smoke test).
- [x] Voice loop: synthesized TTS input -> VAD/STT -> Go -> Ollama ->
      TTS output verified end-to-end by `client/smoke_test.py`.
- [ ] Live microphone + wake word on the client: say the wake word
      and confirm the transcript and spoken answer.
- [ ] Wait for / force 06:00 with `NEWS_FEEDS` set; confirm the
      briefing is pushed on connect.
- [ ] With `VISION_ENABLED=true` and `VISION_MODEL` set, ask
      "what do you see" and confirm a description is spoken.


### 8. Local smoke test with muse_512k - done

- Switched all defaults from `gemma4:31b` to `muse_512k` (server code,
  `.env.example`, `run.sh`, README, DEPLOYMENT). The model is present
  in local Ollama (27.9B Q4_K_S, RTX 4090) and answers via
  `/api/generate`.
- Found and fixed a real dependency bug: `faster-whisper` 1.2.1 calls
  `av.open(..., metadata_errors=...)`, removed in PyAV 17+; pinned
  `av<17` in `client/requirements.txt`.
- New `client/smoke_test.py` (starts/stops its own Go server on
  port 18080): edge-tts input -> ffmpeg WAV -> VAD + faster-whisper
  `tiny` via `jarvis_core` -> WebSocket -> Go -> Ollama -> edge-tts
  output. Result 2026-12-21: transcript exactly "Tell me a short joke
  about robots.", LLM answer "Why did the robot go to the doctor?
  Because it was feeling a little *byte*.", math tool "The answer is
  42." - SMOKE PASS in ~12s.
- Remaining manual items: live microphone/wake word, a real 06:00
  briefing, and vision with a configured `VISION_MODEL`.


### 9. Fix: openwakeword 0.4.x API (reported from Omarchy client) - done

- `Model(wakeword_models=[...])` no longer exists: in 0.4.0 the
  constructor takes `wakeword_model_paths` and `predict()` is keyed by
  ONNX file stem (`hey_jarvis_v0.1`). The client now resolves
  `WAKE_WORD=jarvis` -> `openwakeword.models["hey_jarvis"]` path and
  checks that key, reads 1280-sample (80 ms) chunks, and pins
  `openwakeword==0.4.0` in requirements.
- Verification: `python3 -m unittest discover` in `client/` (20 tests),
  plus loading the exact `Model(wakeword_model_paths=[...])`
  construction in a clean venv (predict on silence -> 0.0).


### 10. Web search tool (moli) + lost-answer fix - done

- Frontend: `_collect_response` used a 1.5s timeout for every token,
  so it gave up during `muse_512k`'s thinking phase (server finished
  16s later, answer lost, keepalive disconnect). Now 90s for the first
  token, 15s between tokens, and client keepalive pings disabled.
- Backend `server/websearch.go`: weather/news/search intents trigger
  parallel moli searches (DuckDuckGo + Yahoo, 10s timeout), DDG
  redirect unwrapping, top-2 source-page fetches, and the results are
  fed to the LLM as context. Falls back to the plain LLM prompt when
  moli is unavailable/disabled. Live test 2026-12-21: "What's the
  weather like in the next 2 days?" -> Sydney Tue 30/22 sunny-windy,
  Wed 33/19 showers (18s end-to-end).

## Commit log

| # | Task | Tests |
|---|------|-------|
| 1 | Cleanup & baseline | `go test ./...` (server), `py_compile` |
| 7 | Dashboard + E2E verification | `go test ./...` (26), `python3 -m unittest` (17) |
| 6 | VAD + vision plumbing | `python3 -m unittest` (15), `go test ./...` (23) |
| 5 | Real news RSS briefing | `go test ./...` (20 tests) |
| 4 | Tools: math + Wikipedia | `go test ./...` (14 tests) |
| 3 | Server tests & multi-client isolation | `go test -v ./...` (9 tests) |
| 2 | Fix the voice loop | `python3 -m unittest test_jarvis_core` (9), `go test ./...` |

### 11. Agent tool-calling loop + local-first TTS - done

- `server/agent.go`: `ChatWithTools` asks `muse_512k` (think:false)
  which tools to use (web_search via moli, wikipedia, math) instead
  of matching prompt strings; the handler executes each call and
  streams the final answer with results as context. Each call is sent
  to the client as a `tool_use` message, and the client's Thinking
  indicator swaps its label (e.g. "Searching the web for: ...").
  String-intent web search remains as a fallback when the model makes
  no tool calls (location-less weather queries).
- TTS was online-only (`edge-tts`, source of the 503 errors). Now
  local-first: Piper (neural, offline) -> espeak-ng -> edge-tts,
  controlled by `TTS_ENGINE` (default `auto`). `setup.sh` downloads
  the Piper voice once; verified locally: 1.8s of non-silent audio
  in 0.24s. Tests: `go test ./...` (agent + fallback + tool_use
  ordering), `python3 -m unittest` in `client/` (41 tests).

### 12. Interruptible responses: wake word during backend wait - done

- Client: `_collect_one` interleaves 80 ms mic chunks (wake-word
  prediction) with short websocket polls while waiting/streaming, so
  a new wake word is caught instead of being missed. On interrupt it
  records the follow-up, sends `cancel`, drains the old stream to
  `response_done`, then sends the concatenated prompt
  (`combine_prompts`) and collects the combined answer. Partial
  answers are discarded, not spoken.
- Server: single reader goroutine owns all conn reads; a `cancel`
  (or a fresh prompt) mid-stream cancels `Generate` via context and
  ends the stream with `response_done`. Tests: `go test ./...`
  (cancel integration + Generate context-cancel), 49 client tests.

### 13. Cancellable background speech worker - done

- Playback previously blocked the collect loop, so a wake word
  during speech was missed and in-progress TTS could not be stopped
  ("TTS is talking after I interrupted once"). Speech now runs in a
  background worker fed by a queue; `_cancel_speech` bumps a
  generation counter, drains the queue, terminates the player
  subprocess and cancels the worker, so interrupts stop audio
  immediately and superseded sentences are dropped. Playback uses
  `asyncio.create_subprocess_exec` with a tracked player process
  (terminated on cancellation). Each synthesis writes a unique
  `output-<uuid>.<ext>` file so a cancelled synthesis thread cannot
  clobber a newer sentence, and files are removed after playback.
  Tests: `python3 -m unittest discover` in `client/` (65 tests),
  `go test ./...` in `server/`.

### 14. Fix remaining TTS cancel races - done

- Synthesis (piper/espeak) ran via `asyncio.to_thread(subprocess.run)`,
  so cancelling the worker left the synthesis process running; and
  `_cancel_speech` only marked the worker cancelled without awaiting
  its death, so a new conversation could start while the old worker /
  player still lived (follow-up STT even picked up the old TTS audio).
  `_run_local_tts` now uses tracked `asyncio.create_subprocess_exec`
  processes; `_cancel_speech` is async, terminates player + synthesis
  procs, cancels the worker and awaits its death (plus a second
  terminate pass). The `speaking` flag was replaced by a
  generation-owned `active_gen` so `_drain_speech` no longer waits
  the full 30 s after a cancel. Tests: real-path cancel tests in
  `client/test_e2e_client.py` (blocking player, blocked synthesis),
  67 client tests + `go test ./...` pass.
