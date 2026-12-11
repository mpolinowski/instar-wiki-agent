# INSTAR Wiki Agent

A chat assistant that answers questions about the INSTAR camera line by
searching the official [INSTAR Wiki](https://wiki.instar.com) (English or
German) and replying in the language of the question. All model calls run
locally via [Ollama](https://ollama.com) — no cloud LLM.

The product is a **Go/Wails desktop app** (React UI, hand-rolled ReAct
engine in Go, `src/instar-wiki-agent-go`). The original
**Python/Streamlit implementation** is kept side-by-side as the behavioural
reference and the parity harness — see [Python reference](#python-reference)
and [parity, live](#parity-live) below. The **Rust/Tauri track**
(`src/instar-wiki-agent-rust`) is the earlier full migration — kept for
reference, A/B, and as the track that shipped the camera & codebase layers
first — and the Go track was chosen after it (`LangGraph-to-Rust-or-Go.md`,
`go_migration.md`).

![INSTAR Wiki Agent Infrastructure Flow Chart](./instar_wiki_agent_architecture.png)

## The app (Go/Wails)

### Getting started

Requirements:

- Go 1.22+ with CGO
- GTK3 + WebKit2GTK 4.1 system libraries (the webview's runtime deps)
- Node.js 20+
- [Ollama](https://ollama.com) running locally with the model you want
  (default `qwen3.8:latest`)
- Outbound HTTPS to `wiki.instar.com` and `search.instar.wiki`

On a network where `proxy.golang.org` is blocked, pin the module proxy
first (`goproxy.cn`, verified in `go_migration.md` §5):

```bash
go env -w GOPROXY=https://goproxy.cn,direct
```

Release build and run:

```bash
cd src/instar-wiki-agent-go
npm --prefix frontend install
npm --prefix frontend run build     # tsc + vite → frontend/dist (embedded)
go build -tags 'production,webkit2_41' -o build/bin/instar-wiki-agent .
./build/bin/instar-wiki-agent
```

Tag gotcha (bites silently): Wails only builds the real app with the
`production` tag set — a plain `go build` compiles Wails' deliberate no-op
app stub and **exits 0** ("works", does nothing). `wails.json` pins the
webkit `build:tags` (`webkit2_41`) and `wails build` adds `production`
itself; a manual build must carry **both**, as above.

Dev loop: `wails dev`, where the Wails dev-server host guard cooperates
(`WAILS_DEV_ALLOWED_HOSTS`). On this machine it is pinned off for design
reasons (`go_migration.md` §2.1 gotcha 2) — the tagged release build above
is the reliable loop there.

Configuration: the LLM defaults live in `core/config.go`
(OpenAI-compatible base `http://localhost:11434/v1`, model
`qwen3.8:latest`, fixed parity sampling constants); a shell-level
`LLM_BASE_URL` overrides the base URL (the packaged smoke's down case uses
exactly this).

### How it works

Every turn drives the same hand-rolled ReAct loop as the Python reference
(`core/agent.go`):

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
   - `search_codebase(query, limit)` + `get_code_context(...)` — two-stage
     RAG over the annotated object-detection code (stage-1 vector search →
     stage-2 full-function read; design notes in the Python reference section
     below).
   - `investigate_device` + `propose_device_changes` — the camera device
     settings layer ("investigate → propose → approve → verified apply",
     fully optional — see below).
    All six tools are ported: the Rust track first (`rust_migration.md`,
    Phases 8–9), then the Go track (`go_migration.md`, Phases 8–9 — done).
3. **Event stream** — the UI consumes a fixed event protocol:
   `status/thinking` first, `status/search` cues, then `token` pieces, and
   **exactly one terminal** last — `done` (whose text is the
   concatenation of all tokens) or `error`. A failed turn never creates an
   assistant message.

The evaluator is the parity-hardened shape (ported behaviour, not just
text): a dedicated zero-temperature client, up to **3 attempts**, accepting
**BOTH** answer shapes — a valid tool call *or* a standalone `de`/`en`
token in the reply text, tool call preferred. That combination is what
kills the local model's flake (it drops the mandatory tool call at chat
temperature and, with the current qwen build, reliably answers the
language as plain text instead of a tool call when a system prompt is
present); two live recordings of the original flake and the fix are in
`rust_migration_report.md`, Phase 6.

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

The i18n strings are ported verbatim from the Python reference's UI
(`frontend/src/i18n.ts`); the dark look is `frontend/src/theme.css`.

### Tests

```bash
# core protocol tests (133 top-level Test funcs across core/*_test.go),
# incl. the exact event-sequence conversation tests (scripted Ollama
# double; no network) and the two-stage codebase tool pins
(cd src/instar-wiki-agent-go && go test ./core/... -count=1)

# UI component tests (12 vitest tests: 9 in App.test.tsx, 3 in
# approvalFormat.test.ts; the App tests port tests/test_main.py's
# 8 scenarios plus the Phase-8 approval-panel cases)
(cd src/instar-wiki-agent-go/frontend && npm test)

# strict type-check + production bundle
(cd src/instar-wiki-agent-go/frontend && npm run build)
```

## Parity (live)

The implementations run side-by-side on the same fixed questions — same
Ollama model, same production wiki. Assertions are *structural* (event
shape, ordering, terminal, payload, language match, ≥1 `wiki.instar.com`
citation) — not text or speed, because the local model is non-deterministic
(in text *and*, on a slow GPU, in time):

```bash
.venv/bin/python tests/ab_parity.py        # Python vs Rust
.venv/bin/python tests/ab_parity_go.py     # Python vs Go
# each takes an optional pair (en | de) — appending a clearly-labelled re-run
```

The codebase layer has its own live A/B (two-stage tool output must be
byte-identical across halves, not merely structural):

```bash
tests/run_codebase_ab.sh        # Python vs Rust track
tests/run_codebase_ab_go.sh     # Python vs Go track
```

Grading extracts the query from `tests/live_codebase_ab.py` and compares
stage-1 top-k plus the stage-2 top-function block byte-for-byte; the
transcripts land in `tests/ab_codebase_transcript*.md`.

Every run records both full event streams, both answers and the
cross-checks in `tests/reference_transcripts/`. The latest A/B numbers
(both sides' terminals, answer lengths, citation counts, timings) are in
`rust_migration_report.md` Phase 6 and `go_migration_report.md` Phase 6,
respectively.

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
| `CODE_DB_DIR` | no | index directory (default `<root>/db`) |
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
  the chunked source (Chroma in `db/`, embeddings by the local Ollama model
  `qwen3-embedding:0.6b`). Returns file, chunk index, and a snippet per hit.
- `get_code_context(source, chunk_index)` — stage 2, "slow but complete":
  resolves the file on disk and returns the **full enclosing function/class**
  of that chunk (character-window fallback when the chunk is not inside a
  def), capped at 12k chars.

**Building the index — annotate, then ingest.** The index is maintained by
the `mcp-server-for-code-vector-ingestion` MCP server, vendored in this repo
(a small FastMCP server over stdio). Its tools, in order:

1. `annotate_scan(repo)` — cheap, read-only report of the files/functions
   missing docstrings (no LLM cost). Run this to size the job.
2. `annotate_apply(repo)` — LLM-generates the missing docstrings and
   **commits them on the `annotated` git branch** (never pushes; the target
   must be a git repo with a clean tree and a `main`/`master` branch).
3. `ingest_repository(repo)` — chunks the annotated source, embeds it, and
   (re)builds the Chroma collection in `db/`.
4. `query_repository(repo, query)` — sanity-check that the fresh index hits
   what you expect.

The server is configured entirely by env vars (see
`mcp-server-for-code-vector-ingestion/.env.example`; this vendored copy is
already pointed at local Ollama and stores the DB at the wiki root's `db/`):

```bash
cd mcp-server-for-code-vector-ingestion
uv sync                              # its own .venv, independent of the agent's
uv run mcp-server-for-code-vector-ingestion   # serve over stdio to any MCP client
```

Prerequisites: Ollama running with both `qwen3.8:latest` (docstring
generation) and `qwen3-embedding:0.6b` (embeddings). The **same embedding
model must be used at ingest time and at agent-query time** — the agent
defaults to `CODE_EMBEDDING_MODEL=qwen3-embedding:0.6b`, so keep both sides
on it.

Collections are named after the repository's directory name, lower-cased
with non-alphanumerics folded to `_`: `object-detection` → `object_detection`
— the agent's `CODE_COLLECTION` default matches that. Point the server at a
different repo later and set `CODE_COLLECTION` to that repo's sanitized
name, then re-run `annotate_apply` + `ingest_repository`.

If the index is missing or broken the tools answer with a readable error
(never failing the turn); rebuild with steps 1–3 above.

Note: the index build is Python-only and intentionally **not** ported to
Rust — the Rust app consumes a static JSON artifact generated by
`scripts/export_code_index.py` from this same index (see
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
│   ├── instar-wiki-agent-go/        the app (Go/Wails) — current product
│   │   ├── frontend/                React UI: App, components/, i18n, theme
│   │   ├── core/                    engine: evaluator, ReAct loop, llm, tools, events
│   │   ├── cmd/                     ab_parity A/B driver + console
│   ├── instar-wiki-agent-rust/      the earlier full migration (Rust/Tauri); camera + codebase layers shipped first there
│   │   ├── src/                     React UI: App, components/, i18n, theme
│   │   └── src-tauri/
│   │       ├── tauri.conf.json      branding, window, bundle config
│   │       └── src/
│   │           ├── core/            engine: config, llm, agent loop, tools, events
│   │           ├── commands.rs      IPC surface (stream_ask, open_url)
│   │           └── bin/ab_parity.rs A/B parity driver binary
│   └── instar_wiki_agent/           Python reference (agent.py, Streamlit main.py)
├── assets/object-detection/         the annotated source the code tools read (test fixture; gitignored)
├── db/                              build output — gitignored:
│   ├── chroma.sqlite3 + <uuid>/     the Chroma vector index the agent reads
│   ├── registry.json                the MCP server's repo registry
│   └── object_detection/code_index.json    static artifact the Rust app reads
├── mcp-server-for-code-vector-ingestion/  annotation + ingestion + retrieval MCP server (vendored)
├── scripts/
│   └── export_code_index.py         exports the index to the Rust static artifact
├── tests/
│   ├── test_main.py                 reference UI smoke tests (headless)
│   ├── test_camera.py               camera: parsers, gate, graph flows (fake camera)
│   ├── test_codebase.py             codebase RAG layer + optional camera (offline)
│   ├── e2e_live.py                  reference live end-to-end check
│   ├── ab_parity.py                 A/B parity driver (both sides, live)
│   ├── ab_parity_go.py              A/B parity driver for the Go track (live)
│   ├── smoke_packaged_go.py         packaged-binary smoke harness (step 24, Go)
│   └── reference_transcripts/       A/B transcripts (full event streams)
├── .streamlit/config.toml           dark theme for the reference UI
├── rust_migration_report.md         phase-by-phase migration record + A/B numbers
├── go_migration_report.md         phase-by-phase record: decisions, incidents, live A/B + smoke numbers
├── go_migration.md                phase-by-phase plan for the Go track
└── rust_migration.md              phase-by-phase plan for the Rust track
```

## Docs

- `go_migration_report.md` — the Go track record: per-phase design
  decisions, incidents hit & fixed, deliberate deviations, live A/B and
  smoke numbers. Read this before wondering *why* anything is the way it is.
- `rust_migration_report.md` — the Rust track's equivalent (incl. the two
  live recordings of the original evaluator flake).
