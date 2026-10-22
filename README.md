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
3. **Event stream** — the UI consumes a fixed event protocol:
   `status/thinking` first, `status/search` cues, then `token` pieces, and
   **exactly one terminal** last — `done` (whose text is the
   concatenation of all tokens) or `error`. A failed turn never creates an
   assistant message.

One deliberate hardening over the reference: the Rust evaluator retries up
to 3 attempts with an English fallback. The Python reference has no retry
and *crashes* on the model flake that drops the mandatory tool call —
`rust_migration_report.md` (Phase 6) contains two live recordings of
exactly that.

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

The original Streamlit + LangGraph implementation. Keep it for: reading the
reference behaviour, regenerating baselines, and the parity harness above.
New features go to the Rust app.

```
src/instar_wiki_agent/
├── agent.py      all agent logic: evaluator + ReAct loop + tools
├── main.py       the Streamlit UI (imports only from agent.py)
└── __init__.py   a launcher for the UI (console: `instar-wiki-agent`)
```

Requirements: Python 3.14 (see `.python-version`) and `uv`, plus the
Ollama + network requirements above.

```bash
uv sync                              # create .venv from pyproject.toml + uv.lock
uv run instar-wiki-agent             # launch the Streamlit UI
```

Tests (no pytest dependency — the suite ships its own runner):

```bash
.venv/bin/python tests/test_main.py    # headless UI smoke tests (agent mocked, no network)
.venv/bin/python tests/e2e_live.py     # live end-to-end query (needs Ollama + network)
```

Python API:

```python
from instar_wiki_agent.agent import run_query, stream_query

# Run to completion, return the final answer text.
print(run_query("How do I configure the INSTAR MQTT broker?"))

# Stream UI events while the agent works; the front-end consumes these.
for kind, payload in stream_query("Wie konfiguriere ich den MQTT Broker?"):
    # kind: "status" (thinking/search) | "token" (answer piece)
    #       | "done" (full text)       | "error" (error text)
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
├── tests/
│   ├── test_main.py                 reference UI smoke tests (headless)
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
