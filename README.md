# INSTAR Wiki Agent

A chat assistant that answers questions about the INSTAR camera line by
searching the official [INSTAR Wiki](https://wiki.instar.com) (English or
German) and replying in the language of the question. All model calls run
locally via [Ollama](https://ollama.com) — no cloud LLM.

The product is a **Rust/Tauri desktop app** (React UI, hand-rolled ReAct
engine in `src-tauri`). The original **Python/Streamlit implementation** is
kept side-by-side as the behavioural reference and the parity harness — see
[Python reference](#python-reference) and
[parity](#parity-python-vs-rust-live) below.

## The app (Rust/Tauri)

### Getting started

Requirements:

- Rust toolchain (edition 2024) + Cargo
- Node.js 20+
- [Ollama](https://ollama.com) running locally with the model you want
  (default `qwen3.8:latest`)
- Outbound HTTPS to `wiki.instar.com` and `search.instar.wiki`

```bash
cd src/instar-wiki-agent-rust
npm install
npm run tauri dev      # run the app in dev mode
npm run tauri build    # release build → src-tauri/target/release/bundle/
```

Configuration (Ollama endpoint, model, sampling) lives in
`src-tauri/src/core/config.rs`; the defaults are
`http://localhost:11434/v1` and `qwen3.8:latest`.

### How it works

Every turn drives the same hand-rolled ReAct loop as the Python reference
(`core/agent.rs`):

1. **Evaluator (once, first)** — a structured-output call decides the
   *language* of the user's query and routes the turn to the matching wiki
   endpoints (`wiki.instar.com/de` or EN). This is the single source of
   truth that switches both the reply language *and* the wiki searched,
   based purely on the user's input.
2. **ReAct loop** — the model alternates between tool calls and the final
   answer until it answers. Tools:
   - `search_instar_wiki(query, limit)` — Elasticsearch search over the wiki.
   - `scrape_wiki_page(url)` — fetch a `wiki.instar.com` page and return its
     visible text.
The Python reference additionally implements **camera device settings**
   ("investigate → propose → approve → verified apply", fully optional —
   see below) and **codebase source search** (two-stage RAG over the
   annotated object-detection code — stage 1 vector search, stage 2
   full-function read). Both layers are now fully ported to the Rust engine —
   Phase 8 (camera) and Phase 9 (codebase) — each closed ✅ in
   `rust_migration.md` and verified against the Python reference.
3. **Event stream** — the UI consumes a fixed event protocol:
   `status/thinking` first, `status/search` cues, then `token` pieces, and
   **exactly one terminal** last — `done` (whose text is the
   concatenation of all tokens) or `error`. A failed turn never creates an
   assistant message.

One deliberate hardening over the reference: the Rust evaluator retries up
to 3 attempts with an English fallback, enforcing the tool call via
`tool_choice: "required"`. When the camera layer was ported to the Python
side, the evaluator turned out to be the flake source in the first place,
and harder than temperature could fix: the local model drops the mandatory
tool call at the chat temperature (1/8 runs vs 8/8 at temperature 0) and,
with the current qwen build, **reliably answers the language as plain text
instead of a tool call when a system prompt is present — even at
temperature 0** (measured 3/3). So the Python reference now uses a
dedicated zero-temperature evaluator client **and** accepts BOTH answer
shapes in each of its 3 attempts — a valid tool call, *or* a standalone
`de`/`en` token in the reply text; the crash is gone and both sides are
hard the same way (the Rust side's `tool_choice: "required"` makes the
text shape merely an addition of leniency for Python's looser local
model).
(`rust_migration_report.md`, Phase 6, still contains two live recordings of
the original flake.)

### The UI

React + TypeScript, dark chat look, rendered exactly as streamed (no
Markdown library):

- a centered **chat thread** with a **New chat** button,
- a shimmering **thinking / searching status cue** while the agent works,
  then the answer **streams in token-by-token** above the composer,
- a bottom-pinned **composer** (disabled while a reply is streaming) with
  localized **suggestion pills** while the thread is empty,
- an **English / German interface-language toggle** that only changes the
  on-screen labels — the reply language is decided by the evaluator from
  the question, never from the toggle.

Icons are Material Symbols (Google web font); the dark look is
`src/theme.css`.

### Tests

```bash
# engine protocol tests (32), incl. the exact event-sequence conversation test
(cd src/instar-wiki-agent-rust/src-tauri && cargo test --lib)

# UI component tests (5), ported 1:1 from tests/test_main.py's scenarios
(cd src/instar-wiki-agent-rust && npm test)

# strict type-check + production bundle
(cd src/instar-wiki-agent-rust && npm run build)
```

## Parity (Python vs Rust, live)

The two implementations are run side-by-side on the same fixed questions
live — same Ollama model, same production wiki. Assertions are
*structural* (event shape, ordering, terminal, payload, language match,
≥1 `wiki.instar.com` citation) — not text or speed, because the local
model is non-deterministic:

```bash
.venv/bin/python tests/ab_parity.py          # EN + DE pairs; fresh transcript
.venv/bin/python tests/ab_parity.py de       # one pair; appends a labelled re-run
```

Every run records both full event streams, both answers and the
cross-checks in `tests/reference_transcripts/`. The latest A/B numbers
(both sides' terminals, answer lengths, citation counts, timings) are in
`rust_migration_report.md`, Phase 6.

## Python reference

The original Streamlit + LangGraph implementation — and the **authoritative
behavioural reference** for the camera-configuration layer, which has landed
here first (Rust equivalent: `rust_migration.md`, Phase 8). Keep it for:
reading the reference behaviour, regenerating baselines, and the parity
harness above.

```
src/instar_wiki_agent/
├── agent.py      all agent logic: evaluator + ReAct loop + tools +
│                 camera approval gate (LangGraph interrupt/resume)
├── config.py     typed, env-driven settings (device, wiki EN/DE, LLM)
├── commands.py   the camera command registry + validation (source of truth)
├── camera.py     device I/O: parsers, reads, merged writes, read-back verify
├── codebase.py   codebase RAG: stage-1 vector search + stage-2 full-function read
├── main.py       the Streamlit UI (imports only from agent.py)
└── __init__.py   a launcher for the UI (console: `instar-wiki-agent`)
```

### Configuration (`.env`)

All configuration — camera, wiki, LLM — is read from environment variables
(no hardcoded endpoints or credentials). Bootstrap from the sample:

```bash
cp .env.example .env    # fill in your LLM settings; camera + code index are optional
```

| Variable | Required | Meaning |
|---|---|---|
| `INSTAR_DEVICE_URL` | **optional** | Camera base URL, e.g. `http://192.168.2.224` (no path, no embedded credentials). If missing (or the camera is unreachable), the camera tools answer "no camera configured" instead of the app failing |
| `INSTAR_DEVICE_USERNAME` | **optional** | Camera web login |
| `INSTAR_DEVICE_PASSWORD` | **optional** | Camera web login |
| `INSTAR_WIKI_BASE_EN` | yes | EN wiki base, e.g. `https://wiki.instar.com/en` |
| `INSTAR_WIKI_BASE_DE` | yes | DE wiki base, e.g. `https://wiki.instar.com/de` |
| `INSTAR_SEARCH_EN` | yes | EN Elasticsearch `_search` endpoint |
| `INSTAR_SEARCH_DE` | yes | DE Elasticsearch `_search` endpoint |
| `LLM_MODEL` | yes | Ollama model name (e.g. `qwen3.8:latest`) |
| `LLM_BASE_URL` | yes | OpenAI-compatible base (default Ollama: `http://localhost:11434/v1`) |
| `LLM_API_KEY` | no | dummy string for local Ollama (defaults to `ollama`) |
| `CODE_COLLECTION` | no | Chroma collection name (default `object_detection`) |
| `CODE_EMBEDDING_MODEL` | no | embedding model on the Ollama server (default `qwen3-embedding:0.6b`) |
| `CODE_DB_DIR` | no | index directory (default `<root>/db/object_detection`) |
| `CODE_ASSETS_DIR` | no | annotated assets root used as fallback for stored file paths (default `<root>/assets/object-detection`) |
| `CODE_EMBEDDING_BASE_URL` | no | embeddings endpoint (default: `LLM_BASE_URL`) |

`INSTAR_WIKI_*` are split EN/DE on purpose — unlike a single wiki pair, the
bilingual agent routes German queries to the German wiki and everything else
to the English one, and the search base URL of a page is derived from the
same base.

### Camera configuration (with approval gate)

Besides wiki Q&A the Python agent can inspect — and, **only with your
explicit approval**, change — settings on your own camera. The camera is
**optional**: without `INSTAR_DEVICE_URL` the app still runs, and the two
camera tools simply answer "no camera is configured" — nothing crashes.

- `investigate_device(command_id)` — **read-only**: fetches the current
  value of one setting (motion areas, schedules, alarms, …) from the 22-command
  registry in `commands.py`.
- `propose_device_changes(changes_json)` — validates a proposed plan against
  the registry (ranges, keys, shapes) and **never writes**. The graph pauses
  at an approval node (`langgraph.interrupt`) and the UI shows the plan in a
  panel with **Approve & apply** / **Reject** buttons. Nothing reaches the
  camera before you press a button.
- After an approval, a dedicated actor node performs **one merged full-field
  write** per change (current state + your overrides, never partial), reads
  the setting back and reports the verification outcome as part of the
  answer. Reject, wrong plan id, or an expired plan (default 10 min) all
  leave the camera untouched and the failure is stated in the final answer.

The Streamlit UI keeps one checkpoint **thread per chat**: "New chat" clears
pending approvals and starts a fresh thread, so a decision can never apply
to a different conversation's plan.

### Codebase search (two-stage RAG over the annotated object-detection code)

The agent can also answer questions about the object-detection pipeline
implementation itself, served by a local vector index over the *human
annotated* source code in `assets/object-detection/` (docstrings on every
module/function). Same two-stage pattern as wiki search → scrape:

- `search_codebase(query, limit)` — stage 1, "quick": similarity search over
  the chunked source (Chroma at `db/object_detection`, embeddings by the
  local Ollama model `qwen3-embedding:0.6b`). Returns file, chunk index, and
  a snippet per hit.
- `get_code_context(source, chunk_index)` — stage 2, "slow but complete":
  resolves the file on disk and returns the **full enclosing function/class**
  of that chunk (character-window fallback when the chunk is not inside a
  def), capped at 12k chars.

If the index is missing or broken the tools answer with a readable error
(naming `scripts/build_code_db.py`) instead of failing the turn. Rebuilding
the index (first run, or after the annotated source changes):

```bash
.venv/bin/python scripts/build_code_db.py   # needs Ollama + qwen3-embedding:0.6b
```

Note: the index build is Python-only and intentionally **not** ported to
Rust — the Rust app will consume a static artifact generated once (see
`rust_migration.md`, Phase 9).

Requirements: Python 3.14 (see `.python-version`) and `uv`, plus the
Ollama + network requirements above.

```bash
uv sync                              # create .venv from pyproject.toml + uv.lock
uv run instar-wiki-agent             # launch the Streamlit UI
```

Tests (the camera suite uses pytest — it's a dev dependency via `uv sync`):

```bash
.venv/bin/python tests/test_main.py                              # headless UI smoke tests (agent mocked, no network)
.venv/bin/python -m pytest tests/test_camera.py -q              # parsers, validation, approval gate, full graph flows (fake camera, no writes)
.venv/bin/python -m pytest tests/test_codebase.py -q            # codebase RAG layer + optional-camera behaviour (offline, no Ollama)
.venv/bin/python tests/e2e_live.py                               # live end-to-end query (needs Ollama + network)
```

Python API:

```python
from instar_wiki_agent.agent import (
    ApprovalPending,
    run_query,
    resume_query,
    stream_query,
)

# Run to completion, return the final answer text.
print(run_query("How do I configure the INSTAR MQTT broker?"))

# Stream UI events while the agent works; the front-end consumes these.
for kind, payload in stream_query("Wie konfiguriere ich den MQTT Broker?"):
    # kind: "status"   (thinking/search)
    #       "token"    (answer piece)
    #       "approval" (camera plan awaiting your Approve/Reject decision —
    #                   payload carries plan_id + changes; the turn is paused)
    #       "done"     (full text)
    #       "error"    (error text)
    ...

# Resume a paused turn after the user decides:
for kind, payload in resume_query(thread_id="my-chat", decision="approve",
                                  plan_id="a1b2c3d4e5f6"):
    ...
```

## Repository layout

```
.
├── src/
│   ├── instar-wiki-agent-rust/      the app (Rust/Tauri)
│   │   ├── src/                     React UI: App, components/, i18n, theme
│   │   └── src-tauri/
│   │       ├── tauri.conf.json      branding, window, bundle config
│   │       └── src/
│   │           ├── core/            engine: config, llm, agent loop, tools, events
│   │           ├── commands.rs      IPC surface (stream_ask, open_url)
│   │           └── bin/ab_parity.rs A/B parity driver binary
│   └── instar_wiki_agent/           Python reference (agent.py, Streamlit main.py)
├── assets/object-detection/         the annotated source the code tools read
├── db/object_detection/             Chroma vector index over that source
├── scripts/
│   └── build_code_db.py             (re)builds db/ from assets/ (Ollama required)
├── tests/
│   ├── test_main.py                 reference UI smoke tests (headless)
│   ├── test_camera.py               camera: parsers, gate, graph flows (fake camera)
│   ├── test_codebase.py             codebase RAG layer + optional camera (offline)
│   ├── e2e_live.py                  reference live end-to-end check
│   ├── ab_parity.py                 A/B parity driver (both sides, live)
│   └── reference_transcripts/       A/B transcripts (full event streams)
├── .streamlit/config.toml           dark theme for the reference UI
└── rust_migration_report.md         phase-by-phase migration record + A/B numbers
```

## Docs

- `rust_migration_report.md` — the migration record: design decisions,
  incidents hit & fixed, deliberate deviations, and the live A/B numbers.
  Read this before wondering *why* anything is the way it is.
