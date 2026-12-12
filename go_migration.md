# INSTAR Wiki Agent — Migration plan: Python/Streamlit → Go/Wails

*Date: 2026-10-20* · Status: proposal (no code written yet)
*Companion to `rust_migration.md` — this is the Go/Wails track chosen after
`LangGraph-to-Rust-or-Go.md`. Both plans migrate the same parity target (see §3).*

## 1. Goal and scope

Replace the Python app (Streamlit UI + LangGraph ReAct agent + Ollama/LangChain
stack) with a **Wails 2 desktop application**:

```
React 19 + TypeScript (Vite)    ─ Wails IPC (Go methods + events) ──       Go core (stdlib)                   ── HTTPS ──
┌────────────────────────────┐       (bind + runtime EventsOn)       ┌──────────────────────────┐        ┌──────────────────────────┐
│ chat UI (dark, EN/DE)      │ ───────────────────────────────────▶ │ evaluator / ReAct loop   │ ────▶ │ Ollama (OpenAI-compat.   │
│ composer, status cue,      │ ◀─────────────────────────────────── │ tools: wiki search/scrape│        │ localhost:11434/v1       │
│ suggestions, i18n          │    AgentEvent stream (status/token/   └──────────────────────────┘        │ Elasticsearch +          │
└────────────────────────────┘    done/error), streaming answer                                          │ wiki.instar.com scraping │
                                                                                                         └──────────────────────────┘
```

- **Keep ALL functionality** of the current app (inventory in §3): evaluator
  language detection, per-invocation tool binding, ReAct loop, streaming
  answer, status cues, EN/DE interface toggle, new chat, suggestion pills,
  error handling, the same event protocol shape.
- Build on the existing Wails boilerplate in `src/instar-wiki-agent-go/`
  (React-TS template, `wails/v2 v2.17.0` in `go.mod`).
- The Python tree (`src/instar_wiki_agent/`) is **kept as the reference
  implementation** for parity testing and remains runnable until (or unless)
  the Go app is retired at the very end.
- Deliverable per platform: one native desktop executable (no Python runtime,
  no local web server). `wails build` produced from this repo already yields a
  packaged binary (verified, §2).

Out of scope (explicitly *not* part of "full functionality"): settings UI,
persisted chat history, multiple concurrent runs, other LLM providers,
markdown rendering (the system prompt forbids markdown in answers).

## 2. Verified baseline (checked live during this planning pass)

| Check | Result |
|---|---|
| `go` | go1.27.2 linux/amd64 ✅ |
| `node` / `npm` | 26.7.0 / 12.0.2 ✅ |
| Wails CLI (bundled `wails-binary/wails`) | v2.17.0, runs ✅ (`go install` would be blocked — see network row) |
| `GOPROXY=proxy.golang.org` (default) | ❌ **blocked** (i/o timeout to `142.250.198.49`) |
| `GOPROXY=https://goproxy.cn,direct` | ✅ works — 102 MB of modules in ~2.5 s ✅ |
| npm registry `registry.npmjs.org` | ✅ reachable (PONG 0.8 s); `registry.npmmirror.com` also reachable (backup) |
| GTK / WebKit | `gtk+-3.0` 3.24.52 ✅, `webkit2gtk-4.1` 2.54.1 ✅, **`webkit2gtk-4.0` absent and not in the repos** (Arch-based Omarchy) |
| Wails v2.17 `webkit2_41` build tag | ✅ supported in source (cgo tag pair in `internal/frontend/desktop/linux/*` and `pkg/assetserver/webview/*`) |
| **`wails build -tags webkit2_41`** | ✅ **full pipeline green** (bindings → npm install → Vite → Go production → packaging), binary links `libwebkit2gtk-4.1` + `libgtk-3`, 17.6 s after warm cache |
| `wails dev` on this machine | ❌ **does not work** — see gotcha 2 below |
| Ollama | running, v0.40.6 at `http://localhost:11434` ✅ |
| **Ollama tool calling with `qwen3.8:latest`** (decisive assumption) | ✅ live `POST /v1/chat/completions` (OpenAI-compat) with `tool_choice:"required"` returned a proper `tool_calls[0]` for the German query (`set_language` → `{"language":"German language"}`) |
| Wiki backends | `search.instar.wiki/wiki_en/_search?q=MQTT` returns hits ✅; `wiki.instar.com` reachable (301) ✅ |

**Consequence:** both the evaluator (structured output via tool calling) and the
ReAct loop rely on exactly this verified mechanism, so the Go core can drive the
model with plain `net/http` against `POST /v1/chat/completions`. No LangGraph/LangChain
port is needed — the graph we use is 3 node calls, 1 conditional edge, and
message accumulation (see §3.1).

### 2.1 Wails gotchas discovered (all verified, all avoidable)

1. **`go build .` produces a silently no-op app on Linux.** Wails v2's
   `internal/app` is tag-gated: `app_default_unix.go` (tags `!dev && !production`)
   implements `Run() { return nil }`. Only the `production` tag (or `dev`) compiles
   the real GTK/WebKit frontend in. A tag-less build "succeeds" and even links —
   but only `libc`, no GTK at all. **Rule: never ship/`go build` without a tag.**
   `wails build` adds `production` itself; manual builds need `-tags production`
   (verified: `go build -tags 'production,webkit2_41'` links webkit2gtk-4.1).
2. **`wails dev` (v2.17) cannot build on this machine.** The `dev` command has no
   `-tags` flag and ignores project build tags, so its Go build defaults to
   `webkit2gtk-4.0` → pkg-config failure here. (Reproduced twice, with and without
   `GOFLAGS`.) Workarounds in §6, Phase 1 (default: don't need it — see dev-loop
   option A). It works unchanged on machines that have `libwebkit2gtk-4.0-dev`.
3. **Wails pins its webkit tag pair to `4.0`/`4.1`** — so add exactly one:
   `webkit2_41` (this machine). `wails build` picks it up via `-tags` **or** the
   `"build:tags"` field in `wails.json` (verified in Wails source,
   `internal/project/project.go`).
## 3. Inventory of the current app = the parity target

### 3.1 Agent core (`src/instar_wiki_agent/agent.py`)

1. **Model** — `ChatOpenAI` against Ollama: `model="qwen3.8:latest"`,
   `temperature=0.6`, `top_p=0.95`, `base_url="http://localhost:11434/v1"`,
   dummy key `"ollama"`. (Hard-coded; the Go port keeps the same values.)
2. **Evaluator node** (runs exactly once first) — structured output
   (`model_schema`, `method="function_calling"`): `language` is the single
   source of truth; the model's own `wiki_base`/`wiki_api` fields are
   deliberately *derived* from the language decision, not taken from the model
   → German ⇒ `https://wiki.instar.com/de` +
   `https://search.instar.wiki/wiki_de/_search`, else the `en` variants.
3. **Agent node** — one model call per turn, tools **bound per invocation**
   (the search tool is rebuilt with the language-specific endpoints); message
   list = fresh system prompt (base prompt + "Always answer in {German|English}")
   + accumulated messages. The call is *streamed*; chunks fold back into one
   clean `AIMessage` for state.
4. **Tool node** — executes each `tool_call`, appends one `ToolMessage` per call
   echoing `tool_call_id`. Failures do **not** crash the loop: they go back to
   the model as `"Tool not found: {name}"` / `"Tool call failed: {exc}"`.
5. **Routing** — `tools` if the last AIMessage has `tool_calls`, else `END`;
   `tool_node` always loops back. No checkpointing, interrupts, persistence or
   parallelism anywhere — so a hand-rolled async-style Go loop covers it fully.
6. **Tools**
   - `search_instar_wiki(query, limit)` — `GET {wiki_api}?q={urlencoded query}`
     → top `limit` hits as JSON array of `{title, score (rounded 3), description
     (≤700 chars), url = wiki_base + sublink1 (null when absent)}`;
     `"No wiki pages found for: {query}"`; `"Search failed: {exc}"`.
   - `scrape_wiki_page(url)` — URL whitelist `https://wiki.instar.com/`
     (`"Refused: …"` otherwise); visible text with `script, style, noscript,
     svg, head, template` skipped; ≥2 whitespace collapsed to one space;
     truncation at 5000 chars + `"... [truncated]"`; `"Scrape failed: {exc}"`.
   - Shared HTTP helper: User-Agent `Mozilla/5.0 (INSTAR-Intro/0.5)`, 20 s
     timeout, lossy UTF-8 decode.
7. **Event protocol** (`stream_query`) — `("status","thinking"|"search")` →
   `("token",text)*` → `("done",full)` or `("error",text)`. Only **agent-step**
   tokens surface (evaluator chatter invisible); a chunk that looks like a tool
   call (has tool_calls/chunks and no text) emits `("status","search")`.

### 3.2 UI (`main.py` + `.streamlit/config.toml`)

- Dark theme: background `#212121`, secondary `#2b2b2b`, text `#ececec`,
  primary `#10a37f`, sans-serif.
- Centered layout; title `INSTAR Wiki` (videocam icon) + localized subtitle.
- Header row: EN/DE **interface** toggle + **New chat** button + note that the
  toggle only changes menu language (answer language comes from the evaluator).
- Chat history as bubbles from a session-state list; failed turns add **no**
  assistant message.
- Empty thread ⇒ 3 localized suggestion pills (one click = prompt sent).
- Composer disabled while a reply streams (`submit_mode="disable"`).
- Reply lifecycle: compact status cue shimmers `Thinking` → `Searching the
  wiki`; on first token it collapses to "Thought" (complete) and the answer
  streams in token-by-token; error → "Something went wrong: …" state.
- Material Symbols icons; no hand-rolled HTML/CSS.

### 3.3 Tests to replicate

- `tests/test_main.py` (4 scenarios, mocked agent, no network): empty state
  renders; a turn streams and reassembles every token; the error path adds no
  assistant message; New chat clears history.
- `tests/e2e_live.py` (real Ollama + network): asserts event protocol
  `status* → token+ → done` and a non-empty answer for the MQTT-broker question.
## 4. Target architecture

### 4.1 Project layout (built on `src/instar-wiki-agent-go/`)

The boilerplate is the standard Wails 2 React-TS app (`app.go` with a `Greet`
sample, `main.go` wiring `wails.Run` + `embed.FS` of `frontend/dist`, standard
`wails.json`). We extend it in place:

```
src/instar-wiki-agent-go/
├── main.go                     wails.Run wiring (title/size unchanged)
├── app.go                      ★ Wails shell: bound methods, event plumbing
│                                 (StreamQuery, OpenURL) — no agent logic
├── core/                       ★ agent core — a plain Go package with NO wails
│   │                              imports, so it unit-tests without a GUI:
│   ├── config.go               model, base_url, temperature, top_p, wiki endpoints
│   ├── llm.go                  Ollama OpenAI-compat client: completions (plain)
│   │                           + SSE streaming + tool-call chunk reassembly
│   ├── events.go               AgentEvent + the run/event loop contract
│   ├── agent.go                evaluator → loop{ agent-step; tool-step? } —
│   │                           port of agent.py's graph, stdlib-only
│   └── tools.go                search_instar_wiki + scrape_wiki_page (ported
│                               incl. exact strings, whitelist, truncation)
├── frontend/
│   ├── index.html, package.json, vite.config.ts   (boilerplate, keep)
│   ├── src/
│   │   ├── App.tsx             root: theme, i18n, state, runAsk()
│   │   ├── components/         Header, ChatThread, MessageBubble, StatusCue,
│   │   │                       Composer, SuggestionPills
│   │   ├── agent.ts            TS transport: EventsOn subscription + types;
│   │   │                       + MockTransport for tests
│   │   ├── i18n.ts             STRINGS en/de (copied from main.py — authoritative)
│   │   ├── theme.css           tokens from .streamlit/config.toml
│   │   └── App.css
│   └── wailsjs/                generated bindings (regenerated by wails;
│                               don't hand-edit)
├── wails.json                  + "build:tags": "webkit2_41" (gotcha 3, §2.1)
├── go.mod                      module; stdlib + golang.org/x/net (scraper)
└── build/                      wails build output (gitignored)
```

Key design rules (mirror of the Rust plan's rules):

1. **`core/` never imports wails** — the engine is unit-testable with a mock
   HTTP LLM server, and `app.go` stays a ~100-line shell.
2. **All outbound HTTP happens in Go** (Ollama, Elasticsearch, wiki scraping).
   The React shell never touches the network.
3. **Streaming over Wails runtime events**, not method return values:
   `runtime.EventsEmit(ctx, "wiki-agent/event", AgentEvent)` from Go;
   `EventsOn("wiki-agent/event", cb)` from JS (both APIs verified present in
   the generated `wailsjs/runtime`).
4. **`core/agent.go` mirrors §3.1 1:1** — including the "tool-decision chunk →
   `status:search`" rule — so A/B parity testing is exact.
### 4.2 What replaces what (component map)

| Python/Streamlit piece | Go/Wails replacement |
|---|---|
| `ChatOpenAI` + Ollama | `net/http` → `POST /v1/chat/completions`, non-streaming (evaluator) **and** SSE streaming (agent). Verified working against local Ollama (§2). |
| `with_structured_output(method="function_calling")` | plain tool call with `tool_choice: "required"` (exactly the verified curl) |
| LangGraph `StateGraph` + nodes + conditional edge | hand-rolled loop in `core/agent.go`: `evaluator → loop { agent-step; if tool_calls { tool-step } else break }` (no framework — §3.1 has no persistence/interrupts) |
| `st.session_state.messages` | React state in `App.tsx` (cleared by New chat) |
| `st.chat_message` / avatars | `MessageBubble` CSS (`user` / `assistant`) |
| `st.chat_input(submit_mode="disable")` | `Composer` — textarea + send button, disabled while a run is active |
| `st.status` + `:shimmer[…]` | `StatusCue` component with a CSS shimmer animation |
| `st.write_stream` | incremental `bubble += event.text` as events arrive |
| `st.segmented_control` EN/DE | two-button segmented control switching `i18n` |
| `st.button` New chat | button calling `setMessages([])` |
| `st.pills` (empty thread only) | `SuggestionPills` rendered only when `messages.length === 0` |
| `.streamlit/config.toml` theme | `theme.css` custom properties: `#212121 / #2b2b2b / #ececec / #10a37f` |
| Material Symbols | self-hosted `material-symbols` woff2 + icon spans (offline-safe in China) |
| cited URLs open as plain text links | clickable spans → `BrowserOpenURL(url)` (verified in wailsjs runtime) opens the **system browser** |
| `st.rerun` model | none needed — React is event-driven |

### 4.3 IPC / event contract (frozen in Phase 1)

Go side (in `app.go` / `core`): bound method

```go
func (a *App) StreamQuery(query string) error  // starts goroutine, returns immediately
```

goroutine runs `core.RunStream(query, emit)` and pushes one JSON event per
Python protocol step; event name constant `"wiki-agent/event"`:

```json
{"kind":"status","code":"thinking"} | {"kind":"status","code":"search"}
{"kind":"token","text":"…"}
{"kind":"done","text":"<full answer>"} | {"kind":"error","text":"…"}
```

- Single-run guard: `sync.Mutex`/`atomic.Bool` in `App` — a second `StreamQuery`
  while one is live returns an error (UI also disables the composer).
- Cancellation: `context` cancelled from `shutdown()` (window close) and a
  bound `StopQuery()`, aborting in-flight HTTP calls (no half-answers left
  running, no zombie goroutines).
- JS side (`agent.ts`): `subscribeEvents(cb)` via `EventsOn`, `send(query)`;
  a `MockTransport` with the same shape powers component tests and browser-side
  UI development (dev-loop option A, §6).
### 4.4 Behavior-parity details that must survive the port

- Evaluator decision is the **single source of truth** for answer language *and*
  wiki endpoints; the EN/DE toggle stays cosmetic-only.
- Search tool schema exposed to the model = only `query` + `limit`; endpoints are
  injected server-side — never leak into the model's tool args.
- Tool errors are **returned to the model** as strings (loop continues);
  transport-level run errors surface as an `error` event and end the turn.
- Failed turns add **no** assistant message; the composer re-enables.
- Only agent-step text is shown; evaluator chatter invisible.
- Exact strings kept identical (they shape behavior and appear in prompt logs):
  `"No wiki pages found for: …"`, `"Search failed: …"`, `"Scrape failed: …"`,
  `"Refused: this tool only allows scraping pages from https://wiki.instar.com/"`,
  `"... [truncated]"`.
- One run at a time (guard in `app.go` + Composer disabled).
- Reply language mirrors the evaluator decision; tool docstrings/descriptions and
  the system prompt stay word-for-word.

## 5. Build system, toolchain & China-network constraints (verified §2)

Everything below is pinned and tested; copy it into the repo (`Makefile` + this doc).

```bash
# module proxy (proxy.golang.org is blocked; goproxy.cn works in ~2.5s for 102MB)
go env -w GOPROXY=https://goproxy.cn,direct

# npm (both registries reachable; npmmirror as the fast/fallback)
npm config set registry https://registry.npmmirror.com   # optional but recommended

# dev (wails CLI is the bundled binary; 'go install' is blocked by network)
PATH=".../wails-binary:$PATH" wails build -tags webkit2_41   # or via "build:tags" in wails.json

# manual builds must always carry a tag (gotcha 1, §2.1):
CGO_ENABLED=1 go build -tags 'production,webkit2_41' -o out/instar-wiki-agent-go .
```

- **`wails.json` change:** add `"build:tags": "webkit2_41"` so `wails build`
  needs no flags (supported by Wails v2.17 project config — verified in source).
- **Sandbox note (agent runs only):** on this box `~/.cache` (Go cache) and
  `~/.npm` are read-only — redirect `GOCACHE`, `GOMODCACHE`, `npm_config_cache`
  into the repo's `.cache/` (already used during this planning pass; add `.cache/`
  to `.gitignore`). A normal user shell doesn't need this.
- **Version pin:** Wails CLI binary, `go.mod` (`wails/v2 v2.17.0`) and the
  vendored source (`wails-2.17.0/v2/`) are all v2.17.0 — keep in lockstep.
- **Runtime dependency note:** the Linux binary is dynamically linked against
  GTK 3 + WebKit2GTK 4.1 (+ JavaScriptCoreGTK 4.1) — present on this distro by
  default; document it for other target distros (or ship those packages).
## 6. Phased migration steps

Effort is a rough estimate for the *core* code (not polish).

### Phase 0 — Baseline & toolchain (✅ done during this planning pass)
- [x] Toolchain present (Go 1.27.2, Node 26.7.0, npm 12.0.2, wails CLI 2.17.0).
- [x] Network paths verified + workaround pinned (goproxy.cn, npmmirror, bundled CLI).
- [x] WebKit 4.1 build path verified end-to-end (`wails build -tags webkit2_41` green, §2).
- [x] Ollama tool-calling + wiki backends verified live (§2).
- [x] Wails v2.17 gotchas found in source (no-op default build, `wails dev` tags, `build:tags`).
- [x] Reference transcripts present — reusing the Python-side captures from 2026-10-20
      (`tests/reference_transcripts/python_en_2026-10-20.txt`,
      `python_de_2026-10-20.txt`). They are the language-agnostic ground truth
      for the Phase 6 A/B run; no re-run needed. On the execution day Ollama
      re-confirmed live (v0.40.7, `qwen3.8:latest` + `qwen3-embedding:0.6b` both present).

### Phase 1 — Decisions & skeleton (✅ 2026-11-02)
1. **Framework decision gate (do first).** Options: (a) hand-rolled `core/` with
   `net/http` (recommended default — our graph is tiny, zero extra deps, exact
   control of the event protocol; same conclusion as the Rust track); (b) a Go
   LLM SDK (e.g. `sashabaranov/go-openai`) — only if (a)'s SSE/tool-chunk work
   proves annoying. *Exit criterion: one-paragraph note appended here.* — **done,
   decision (a)** (see decision notes D1).
2. ~~Add `"build:tags": "webkit2_41"` to `wails.json`; set `GOPROXY`/npm registry
   (§5); add `core/` + `frontend/src/{components,i18n.ts,agent.ts,theme.css}` as
   empty stubs; drop the `Greet` sample.~~ — **done:** `wails.json` carries
   `"build:tags": "webkit2_41"` (full build confirmed picking it up: `Tags [webkit2_41]`);
   `core/{config,events,messages,llm,tools,agent,http}.go` landed; `Greet` dropped
   from `app.go`, `App.tsx` and the regenerated bindings; `i18n.ts` + `theme.css`
   are VERBATIM copies of the Rust track's (which are themselves verbatim ports
   of Python's `STRINGS`/config.toml — no re-invented strings). `components/`
   deliberately lands in Phase 5.
3. **Dev-loop decision gate (machine-specific, gotcha 2).** — **done, decision (A)**
   (see decision notes D2): `makeMockTransport()` in `agent.ts` implements the
   mock side; plain-browser dev works with zero Go; every integration check is a
   full `wails build` (measured 11.3 s today).
   - **A (default here):** `npm run dev` (Vite :5173, HMR) drives UI work against
     the `MockTransport`; every integration check runs the full `wails build`
     (≈17 s) → dev window. Simple, no hacks, no extra state.
   - **B:** patch the vendored Wails source (`wails-2.17.0/v2/`) via a `replace`
     directive so `wails dev` also builds with `webkit2_41` — faster loop, more
     surface area.
   - **C:** on a machine with `libwebkit2gtk-4.0-dev`, plain `wails dev` works;
     then use it there (e.g. CI/other laptops).
4. Freeze the IPC contract (§4.3): Go `AgentEvent` struct + `StreamQuery`
   signature + event name; TS types in `agent.ts` + `MockTransport`.
   *Exit criterion: skeleton compiles (`wails build`), contract frozen.* —
   **done:** `core/events.go` (event kinds, status codes, constructors),
   `app.go::StreamQuery(query) error` + event name `wiki-agent/event`,
   `agent.ts` `AgentEvent` + `Transport` + `makeMockTransport`; wire shapes
   byte-pinned by `events_test.go`; `wails build` green (11.3 s).

**Exit evidence (2026-11-02):** `go build ./... && go vet ./...` clean;
`go test ./core/...` green — 30 tests incl. the wire-shape pins AND
`TestPythonParity` (live comparison against the Python package: the three
prompt constants, the evaluator literal, both tool schemas byte-for-byte vs
LangChain's `convert_to_openai_tool`, the Python enum words, and the
phase-1-prompt-is-an-exact-prefix invariant); full `wails build` produced
`build/bin/instar-wiki-agent-go` with `Tags [webkit2_41]`; regenerated
bindings expose `StreamQuery` only.

<details>
<summary><b>Decision notes (Phase 1 gates + contract choices)</b></summary>

- **D1 — Framework: hand-rolled `core/` (option a), confirmed.** The graph is
  one evaluator call + a ReAct loop over at most six small tools; the only
  "framework" surface is one SSE stream parser and tool-chunk reassembly,
  both already specified (Phase 2). Zero extra dependencies keeps `go.mod`
  to stdlib + wails (+ `golang.org/x/net` in Phase 3 for the HTML
  tokenizer), which on this network matters — every fetchable module is a
  supply-chain hop over goproxy.cn. The Go LLM-SDK option (b) is revisited
  only if Phase 2's SSE work proves genuinely painful. Same conclusion the
  Rust track reached after its own evaluation.
- **D2 — Dev loop: option A.** `npm run dev` against `makeMockTransport()`
  for all UI work (decision A from the gate); every real integration check is
  a full `wails build` (measured 11.3 s — the "≈17 s" estimate was the
  warm-cache upper bound; it's the loop cost we pay and it's fine). Option B
  (patching the vendored Wails) would add surface area for a speedup we
  don't need at this budget.
- **D3 — Evaluator wire shape: `set_language`-style tool + `tool_choice:"required"`
  with the PYTHON enum words** `["German language","English language"]`
  (field description verbatim from Python's `model_schema`). Python's actual
  wire tool is named `model_schema` (bound pydantic class) with two extra
  required fields the app ignores (`wiki_base`, `wiki_api`) and NO
  `tool_choice`; the Rust track adapted to `set_language` + `de`/`en`. Go
  takes the middle: the adapted mechanism (verified reliable on
  `qwen3.8:latest` — Phase 0 live check) with the Python vocabulary, so no
  `de`/`en`↔"… language" mapping layer exists anywhere in the Go codebase.
  The endpoints are derived server-side from the decision (plan §4.4),
  exactly as Python does — never read back from the model.
- **D4 — Tool schemas = the Python app's EXACT wire bytes.** Verified with
  `langchain_core.utils.function_calling.convert_to_openai_tool` (the
  function LangChain uses when handing tools to Ollama): descriptions keep
  their embedded newlines, property entries are `{type}` only (`limit`
  gets `default: 5`), no per-property descriptions. The Rust track's
  flattened + expanded descriptions were an adaptation; the Go plan's rule
  (§4.4 "word-for-word") points at Python, so Go matches Python. Pinned in
  three layers: `schema_test.go` (byte-exact JSON), `parity_test.go`
  (re-derived from the live Python package each run), and this doc.
- **D5 — Event envelope: `{"kind": …}`** (plan §4.3 freezes this), unlike
  Rust's `{"type": …}`. Deliberate: the Go plan predates the choice and the
  Rust report shows Rust chose `type` mid-flight; changing the frozen plan
  now to match Rust gains nothing, so the plan stands.
- **D6 — `.env` loading: hand-rolled stdlib parser (Phase 8, Step 1).**
  No `joho/godotenv` — one ~60-line file, no `go.mod` churn, no proxy fetch.
  Camera section optional (missing `INSTAR_DEVICE_URL` ⇒ camera-less start,
  never a config error). `.env` stays git-ignored.
- **D7 — `plan_id`: 12 hex chars from `crypto/rand`** (parity with
  `uuid.uuid4().hex[:12]`) — Phase 8.
- **D8 — Language wire values are constants** `LanguageGerman` /
  `LanguageEnglish` in `core/config.go`; the English/German display word is
  derived by the engine (parity with Python `_system_prompt`'s
  `"German" if … == "German language" else "English"`).
- **D9 — Sampling knobs are per-call, not per-client (Phase 2).** The Go
  client takes `LlmOptions{Temperature, TopP *float64}` per call — the
  pointers are deliberate so a nil value is OMITTED from the wire body.
  Verified against the Python source: the `evaluator_client` (agent.py
  L150–155) sets `temperature=0.0` and **no top_p at all**, while the chat
  `client` (L118–122) sets 0.6 + 0.95. The Rust client sent `top_p`
  unconditionally in `Complete` too — Go is wire-faithful to Python per
  call site. Pinned by the evaluator wire-body test (top_p must be ABSENT).
</details>

### Phase 2 — Go core: LLM client (~½–1 day) (✅ 2026-11-03)
5. `core/llm.go`: (a) non-streaming `chat/completions` JSON round-trip
   (evaluator); (b) SSE streaming (agent step): parse `data:` lines, `[DONE]`,
   accumulate `choices[0].delta` including multi-chunk `tool_calls`
   (id/index/arguments may arrive fragmented).
   — **done.** `Complete`: Rust-parity typed errors (`Ollama unreachable at …`,
   `LLM API error: HTTP {status}: …`, `invalid completion body`,
   `missing choices[0].message`), content string/array/null normalization,
   tool-call parsing with `{}` argument default, 600 s cap (LangChain parity).
   `Stream`: `data:` lines, `[DONE]`, CRLF + `: comment` tolerance, split
   `data:` payloads (bufio), mid-stream error object → typed error, fragmented
   `arguments` passed through raw (reassembly is the Phase 3 loop's job).
   Per-call `LlmOptions`: evaluator sends temp 0.0 and **no top_p**, chat
   sends 0.6 + 0.95 (D9).
6. Unit tests against a scripted in-process HTTP server (`httptest`, stdlib):
   stream reassembly, split tool_call args, error JSON, connection refused,
   `finish_reason` handling.
   *Exit criterion: `go test ./core/...` green for the client.*
   — **done (2026-11-03).** `core/llm_test.go` — 16 tests, all green:
   evaluator wire body pin (temp 0.0, top_p ABSENT), chat temp+top_p pin,
   content-as-array, tools + `tool_choice:"required"` forwarding,
   args-default-`{}`, 400 body verbatim, connection-refused, malformed body
   ×3, stream reassembly + `[DONE]` + `finish_reason`, fragmented tool_call
   pass-through, CRLF/comments/trailing line without newline, data payload
   split across flushed writes, malformed-data typed error, mid-stream error
   object. PLUS `core/llm_live_test.go` live smoke against real
   `qwen3.8:latest` (skip-safe): Complete `"pong"`, Stream 13 text bytes,
   3.85 s. `go build && go vet && go test -count=1 ./core/...` green.
### Phase 3 — Go core: agent engine + tools (~1–2 days) (✅ 2026-11-03)
7. Port `evaluator_node` → `runEvaluator(query) (language, endpoints)`:
   `set_language`-style tool + `tool_choice:"required"`, exact prompt and enum
   values, **derived-endpoints** rule (§4.4).
   — **done (2026-11-03), wire shape corrected against live evidence.**
   `core/evaluator.go`: 3-attempt budget (Python `range(3)`), accepts both
   answer shapes (tool call validated 1:1 against the pydantic parity rules —
   3 required fields — and the `de`/`en` text fallback), per-attempt
   transport-error retry (Python `continue`), exact `RuntimeError` message
   verbatim. **Wire divergence found + fixed (supersedes plan D3):** the
   adapted `set_language` tool + `tool_choice:"required"` + 1 property made
   `qwen3.8` answer `{"language": …}` ONLY → rejected 0/3 by the
   (pydantic-parity-correct) 3-field validator → exhaustion error live.
   Captured the real LangChain wire (capture server + `evaluator_node`):
   `bind_tools([model_schema])` sends the pydantic CLASS NAME as tool name,
   `""` function description, all THREE required properties with the
   verbatim field descriptions, NO tool_choice. `EvaluatorToolSchema` is now
   byte-exact (pinned in `schema_test.go` against a Python-`json.dumps`
   literal, re-derived LIVE for the full shape by `parity_test.go` §4). Same
   schema live: 6/6 evaluator successes (6/6 in Python as well).
8. Port `agent_node` → one streamed call, per-invocation tool schemas
   (`search_instar_wiki` exposes only `query`+`limit` with the same docstring;
   `scrape_wiki_page` as-is), fresh system prompt per call
   (`BASE_SYSTEM_PROMPT` + "Always answer in {language}").
   — **done (2026-11-03).** `core/agent.go` `streamTurn`: one streaming
   `Complete`→`Stream` call per agent turn with the per-call schema set for
   THAT tool pair (search `query`+`limit` only — endpoints never model-visible;
   scrape as-is); fresh system prompt per call — `SystemPrompt(language)` =
   `BASE_SYSTEM_PROMPT` + ` Always answer in {German|English}.` + the `\n`
   segment join (byte-pinned vs live `_system_prompt` in `parity_test.go`;
   camera/codebase segments land Phase 8/9).
9. Port `tool_node` → dispatch loop with `ToolMessage` (`tool_call_id` echo),
   exact not-found/failure strings; loop-back = the Python conditional edge.
   — **done (2026-11-03).** `core/agent.go` `dispatch`: decode raw arguments →
   run named tool → on failure the EXACT model-visible text back into the
   conversation: `Tool not found: {name}` (unknown name, loop continues),
   `Tool call failed: {err}` (tool-level failure — model sees it, no crash);
   `ToolMessage` echoes the `tool_call_id`; loop-back = the Python conditional
   edge. Per-chunk event rule (§4.4 / `_iter_answer_events` L944–964): a
   chunk with a tool decision → ONE `status:search` (no dedup), a chunk with
   assistant text → `token` (even mixed chunks — the first non-empty field
   wins per chunk, no merging).
10. Port `tools.go`: ES `GET …?q=` + hit mapping (title / score rounded 3 /
    description ≤700 / `url = wiki_base+sublink1` or null) + `"No wiki pages
    found for: …"`; scraper with URL whitelist, skip-tag set
    (`script,style,noscript,svg,head,template`), whitespace collapse, 5000-char
    truncation. HTML extraction: `golang.org/x/net/html` tokenizer (already in
    the module graph via wails — promote to a direct require), mapped 1:1 onto
    Python's `HTMLParser` skip logic.
    — **done (2026-11-03).** `core/tools.go`: search = `GET {api}?q=` with the
    `User-Agent`, 20 s timeout, urllib-style `HTTP StatusText` error text
    (pinned byte-exact in `tools_test.go` incl. the 199-status boundary); hit
    mapping 1:1 (title / score rounded to 3 / description ≤700 / `url =
    wiki_base+sublink` or null; 2 000-char truncation marker). scrape = URL
    whitelist (scheme + host, `http→https` normalization pinned), skip-tag
    set, **whitespace collapse = exact port of the Python `re.sub(
    r"\s{2,}" …)` semantics** (Unicode `\s` via `unicode.IsSpace` + the BOM
    trap `0xFEFF` is NOT `\s` in either engine — both keep it, pinned),
    5 000-char truncation. HTML extraction: `golang.org/x/net/html`
    `Tokenizer` (promoted to a direct `go.mod` require) mapped 1:1 onto
    Python's `HTMLParser` skip logic (`html.go`). Limit parsing:
    `float64/int` switch + `<0 → 0` clamp; **documented divergence** — Go
    rejects non-int and negative limits differently than Python's
    `ValidationError` (both rejected, texts differ; pinned + reported).
11. `core/agent.go` top-level: `RunStream(query, emit func(AgentEvent))`
    producing **exactly** the Python event sequence including the
    "tool-decision chunk → `status:search`" rule; `Run(query) string` as the
    non-streaming wrapper (parity with `run_query`).
    — **done (2026-11-03).** `core/agent.go` `RunStream`:
    `status:thinking` → `runEvaluator` → agent/`streamTurn` loop →
    `done: {answer}` where answer = `"".join(full)` — PLAIN CONCATENATION of
    the token texts, byte-parity with Python's stream_query L1020 (verified:
    a trailing space at the end of one chunk carries through, exactly as
    Python's does); LLM/evaluator errors become `error` events with the
    Rust-parity message strings (never a panic, never silent); ctx
    cancellation respected between chunks. `Run(query) string` is the
    non-streaming wrapper (drains `RunStream`, returns the `done` text) —
    parity with `run_query`.
12. Unit tests (scripted mock LLM): (a) direct answer, (b) search→answer,
    (c) search→scrape→answer, (d) tool error keeps loop alive, (e) zero answer
    text → `done("")`, (f) transport failure → `error`, (g) DE query selects DE
    endpoints.
    — **done (2026-11-03).** `core/engine_test.go` — scripted LLM (queue:
    call order = queue order, wire body captured per call) + HTTP doubles for
    the two wiki endpoints — ALL 11 plan cases (a)–(k): (a) `e` direct, (b)
    `s_text1` search→answer, (c) `s_scrape` search→scrape→answer (TLS double
    asserted), (d) `s_toolfail` tool-failure feedback keeps the loop alive,
    (e) `s_text2` zero-hit `done("")`, (f) 500 transport → `error "HTTP Error
    500: Internal Server Error"` verbatim, (g) `ede` German → DE endpoints +
    German system prompt, (h) `s_mixed` text-then-fallback, (i) `enotoken` raw
    text (not JSON) → fallback, (j) `ejunk` junk → fallback, (k) `efallback`
    text fallback after an invalid tool call — PLUS evaluator wire pin (name
    `model_schema`, temp 0, top_p ABSENT, no tool_choice, exact system prompt,
    `q`/`limit` args passed, per-tool schema forwarding in the agent step).
    `core/tools_test.go` — search response mapping (all 6 hit fields, 199/200
    boundary, 2 000-char truncation marker), limit parsing (float64/int/
    non-int/negative), scrape (host/scheme whitelist + `http→https`
    normalization, skip-tag set, BOM trap, 5 000-char truncation).
    `core/schema_test.go` — byte-pinned wire schemas vs Python-`json.dumps`
    literals (search, scrape, evaluator — the last pasted verbatim from a
    live `convert_to_openai_tool(model_schema)` dump). `core/parity_test.go`
    — LIVE re-derivation: every prompt constant, all three schemas, the
    evaluator failure message, the contract strings, and the derived
    endpoints, compared against the running Python package (fails with a
    per-field drift report).
    *Exit criterion: core suite green **and** a `go run` console harness that
      runs one real Ollama query end-to-end and prints the event log.*
    — **done (2026-11-03).** `go test -count=1 ./core/...` green (~5 s,
    incl. the live parity suite). `cmd/console` — one-real-Ollama-
    query harness, `go run ./cmd/console "<query>"`, both languages verified
    end-to-end against `http://localhost:11434/v1` + `qwen3.8:latest`:
    *"How do I configure MQTT publishing?"* → `status thinking` → `status
    search` (×3) → token stream → `done` (6-step English answer, cites
    `wiki.instar.com/en` 1440p/1080p MQTT pages). *"Wie richte ich MQTT
    ein?"* → `status thinking` → `status search` (×4) → token stream →
    `done` (German answer, cites `wiki.instar.com/de` MQTT + Home Assistant
    pages). Evaluator succeeded on the first attempt in BOTH runs (after the
    wire fix above).

### Phase 4 — Wails wiring (~½ day) (✅ 2026-11-03)
13. `app.go`: `StreamQuery` (goroutine + single-run guard + `context` cancel on
    `StopQuery()` and `shutdown()`), `OpenURL(u string)` via
    `runtime.BrowserOpenURL`; remove `Greet`; keep `OnStartup` saving the ctx.
    — **done (2026-11-03).** `app.go` is the full Phase 4 surface: `StreamQuery`
    claims the slot (`runCtx` derived via `context.WithCancel` from the app ctx),
    spawns the run goroutine, and releases the slot **from inside the goroutine**
    (token match) so a destroyed webview can't wedge it — the Rust track's
    RunSlot semantics verbatim, second call refused with the **Rust Busy text**:
    "a query is already running; please wait for it to finish" (rejection, never
    abort). New: `StopQuery()` (cancels the in-flight run; "no query is running"
    when idle — no Rust equivalent, documented) and `OpenURL(u)` — http(s)
    only, else the Rust `Refused` text verbatim ("Refused: only http(s) URLs may
    be opened (got …)"), then `runtime.BrowserOpenURL`; `shutdown(ctx)` (Wails
    `OnShutdown`) cancels the active run. `Greet` already gone (Phase 1). One
    shell-level addition: `NewApp` honors `LLM_BASE_URL` (key per `.env.example`)
    so the smoke could point the app at a dead endpoint without touching the
    real Ollama — Phase 8's typed Settings supersede it.
14. Bindings regenerate automatically (`wailsjs/go/main/App.*`) — verify the
    generated `StreamQuery` import lands in `agent.ts`.
    — **done (2026-11-03).** `wails build` regenerated
    `frontend/wailsjs/go/main/App.{js,d.ts}` with all three bound methods
    (`OpenURL`, `StopQuery`, `StreamQuery`); `agent.ts` still imports
    `StreamQuery` from exactly that path (frozen Phase 1 contract, unchanged).
15. Smoke: one `wails build`, run the window, send a question through the still
   -stub UI's console hook (or a temporary `window.ask()` debug button) and
    watch `EventsOn` print raw events in the webview console.
    *Exit criterion: live query round-trips UI → Go → Ollama → UI with streamed
      text; Ollama-down case shows a readable error event, no crash.*
    — **done (2026-11-03), both halves green.** `wails build` green (13.1 s;
    final-state re-run 2.5 s). The Rust track's headless approach was ported to
    the Phase 1 harness (`App.tsx`): it now logs every raw event to the webview
    console (step 15 literal) and, when `frontend/e2e.json` (untracked) carries
    `{q, capture}`, **auto-fires one turn on load** and POSTs each event to the
    capture hook (sequential queue ⇒ capture order = wire order). The hook
    (`/tmp/opencode/go_phase4_capture.py`) needed **CORS** (OPTIONS preflight +
    `Access-Control-Allow-Origin`) because Wails' webview is a real browser —
    Tauri's is not, which is why the Rust probe worked without it. Dev quirk:
    Wails v2.17's dev-server host guard rejects the webview's
    `wails.localhost` origin unless `WAILS_DEV_ALLOWED_HOSTS=wails.localhost` —
    documented in `main.go`. Live round-trip (EN query "What does the MQTT
    broker do?", real `qwen3.8:latest` on local Ollama): 574 events in order —
    `status:thinking` → `status:search` ×2 → 569 `token`s → `done` (2 278-char
    answer; **token-join byte-equal to the `done` text**); zero events after the
    terminal. Ollama-down half (`LLM_BASE_URL=http://127.0.0.1:9`):
    `status:thinking` → `error "Ollama unreachable at http://127.0.0.1:9: Post
    …: dial tcp 127.0.0.1:9: connect: connection refused"` — readable text,
    fast-fail matches Python's `evaluator_node` (the 3-attempt budget is for
    malformed answers, not transport refusal), app kept running (no crash).
    Transcripts: `tests/ab_artifacts/go_phase4/go_phase4_events_{1,2}.log`
    (gitignored, as the sibling A/B artifacts) + `/tmp/opencode/` copies.
    *Exit criterion: met.* Green gate: gofmt clean, `go build` green,
    `go vet` green, `go test -count=1 ./core/...` green (no core behavior
    changed), `wails build` green, bindings + `agent.ts` verified.
### Phase 5 — React UI port (~1–2 days) (✅ 2026-11-11)
16. `theme.css` tokens + base layout (centered column, header, scrollable
    thread, pinned composer); drop boilerplate sample CSS/markup; self-host the
    Material Symbols font under `src/assets/`.
    — **done (2026-11-11).** `theme.css` already carried over from the Rust
    track and stayed: the four token values verbatim from
    `.streamlit/config.toml` (`#212121`/`#2b2b2b`/`#ececec`/`#10a37f`),
    derived shades, the `:shimmer[label]`-analog gradient animation, the
    streaming caret, the centered 780 px column with scrollable thread and
    pinned composer. Boilerplate dropped: the Phase 1 harness `style.css`
    deleted, its import removed from `main.tsx` (only `theme.css` now),
    harness markup/comments gone. **Deviated on the font** (shared with the
    Rust track): native emoji/text-glyph icons instead of a self-hosted
    Material Symbols webfont — no network fetch, renders in the offline
    shell; documented in `StatusCue.tsx`/`Composer.tsx` with the Streamlit
    original icon names in comments. `index.html` title now
    "INSTAR Wiki Agent".
17. `i18n.ts` — copy the full EN/DE `STRINGS` tables from `main.py` verbatim
    (authoritative), including the 3 localized suggestions per language.
    — **done (2026-11-11).** Inherited copy carried over from the Rust track,
    but it had gone **stale** against `main.py` (the camera sentences added on
    the Python side were missing from EN+DE `subtitle`/`placeholder`) —
    brought back to verbatim parity: EN subtitle
    "…cited with their URLs. You can also inspect or change settings on your
    own camera — every change needs your approval first.", EN placeholder
    "…'How do I configure the INSTAR MQTT Broker?' or 'Turn on motion area 1'",
    same for DE. All 3 localized suggestions per language present. `Strings`
    interface, `UI_CODES`, `langLabel`, `t(lang)` with the Python-equivalent
    fallback — unchanged.
18. Components (order): `MessageBubble` → `StatusCue` (states: thinking →
    searching → thought/error/no-answer, CSS shimmer, matching the §3.2
    lifecycle exactly) → `Composer` (Enter sends, Shift+Enter newline, disabled
    while active) → `SuggestionPills` (empty thread only, click = submit) →
    `Header` (title, subtitle, EN/DE toggle, New chat, language note,
    clickable cited-URL spans → `OpenURL`).
19. `App.tsx`: state `messages[]`, `active`, `lang`; wire `runAsk(q)` to
    `agent.ts`: append user bubble → consume events (status → cue, token →
    grow the assistant bubble, done/error → finalize); on error: cue in error
    state, **no** assistant message, composer re-enabled; New chat clears.
    *Exit criterion: pixel-close dark UI, all six §3.2 behaviors working
      against live Ollama in the built window.*
    — **done (2026-11-11).** Replaced the Phase 1 harness with the full UI:
    state is `Turn[]` (`user`/`assistant`/`cue`) + `active` + `lang` +
    `draft` — one turn owns the whole §3.2 lifecycle, so the cue renders in
    its Streamlit position (between the user bubble and the answer).
    `runAsk` guards via a synchronous `busyRef` (the Go slot-guard refuses a
    second call anyway), appends the user bubble with the shimmering
    `thinking` cue, and calls `transport.send`. Events are consumed on the
    subscription (frozen `agent.ts` transport, unchanged): `status` →
    localized cue (exact wire codes thinking/search/executing/rejecting),
    first `token` → cue collapses to `Thought` while tokens grow the assistant
    bubble, `done` → keep the text (token-join ≡ done by design) or the
    `no_response` cue if the bubble stayed empty, `error` → `Something went
    wrong: …` cue with **no** assistant message, `approval` → the `Plan ready
    for your approval` cue (the ApprovalPanel itself is Phase 8 per plan, not
    this step); `send` rejection (busy text) maps to the same error-cue
    shape. New chat clears `turns`+`draft`, refuses mid-turn. Composer is
    disabled while `active`. Pills show only on an empty, idle thread and
    clicking one submits it straight. The `e2e.json` probe (auto-fire +
    sequential capture POST) survived from Phase 4 inside the new App — it is
    the headless live-verification path. Six §3.2 behaviors all exercised:
    thinking→searching→streaming, error-no-assistant-message (LLM-down run),
    empty-state pills, new-chat clear, EN/DE toggle, clickable cited URLs.
    *Exit criterion: met (see report entry for the live evidence).*

### Phase 6 — Parity tests (~1 day) (✅ 2026-11-12)
20. Extend core tests (Phase 3) with one multi-step conversation asserting the
    *exact* event sequence against the scripted mock (structure, not text).
    — **done (2026-11-12).** No new test needed — the Phase 3 suite already
    carries the requirement, and I verified rather than duplicated:
    `TestEngine_SearchThenAnswer_ToolsEchoAndOutputBytes` (evaluator →
    search → answer) and `TestEngine_SearchThenScrape_AllowlistAndPipeline`
    (evaluator → search → scrape → answer) are multi-step conversations driving
    the real ReAct loop against the **scripted Ollama double**, each asserting
    the **exact** event sequence via `checkSeq` (status codes + token text +
    single terminal `done` last, `done.text` = Σ tokens) plus the exact
    wire/tool-echo the model reads next. This is the Rust track's
    `run_stream_multi_step_conversation_emits_the_exact_event_sequence`
    (their step 21), already present here. Fresh `go test ./core/... -count=1`:
    49 top-level tests, **0 failures**.
21. React component tests (Vitest + Testing Library + jsdom): mirror the four
    `test_main.py` scenarios 1:1 with the `MockTransport`
    (empty state; turn streams & reassembles; error adds no assistant message;
    New chat clears).
    — **done (2026-11-12).** New `frontend/src/App.test.tsx`: the four
    `test_main.py` UI scenarios mirrored 1:1 — *renders the empty state*
    (title, composer, EN/DE radiogroup, New chat, 3 localized pills, 0
    bubbles), *streams a turn and reassembles every token* (assistant bubble =
    the mock's 3-fragment answer; user bubble = the question; cue collapses to
    "Thought", live "Searching" cue gone), *error path without fabricating an
    assistant message* (exactly one bubble — the user's — + the localized
    "Something went wrong: …" cue), *New chat clears the history* — plus the
    German-interface-toggle bonus the Rust track also carries. Setup mirrors
    the Rust track: new devDeps (`vitest`/`jsdom`/`@testing-library/react` /
    `@testing-library/dom`), `test: {environment:"jsdom"}` in `vite.config.ts`,
    `npm test` script. The mock replaces the frozen `./agent` `transport`
    (the React analog of patching `agent.stream_query` before `AppTest` runs
    `main.py`) and re-plays the **Python-verbatim** mock scripts —
    `status thinking → status search → token×3 → done`, and
    `status thinking → error "boom: simulated failure"` — synchronously on the
    registered listener, so the suite is timer-free and deterministic; the
    "assistant bubble equals the mock text" checks are self-validating exactly
    as in Python. `vitest run`: **5 passed**. `npm run build` (strict `tsc` +
    vite) green.
22. **A/B parity run**: script running N fixed questions (EN + DE) through
    Python `agent.py::stream_query` **and** Go `core.RunStream`, both against
    real Ollama; record status/tool/token/terminal events; compare structural
    equivalence (same tool names/args, same terminal, non-empty and
    language-matched answers) — LLM outputs differ run-to-run, so compare
    structure not text. `e2e_live.py` assertions are the spec.
    *Exit criterion: green suites + one saved A/B transcript under `tests/`.*
    — **done (2026-11-12).** Two new files, both committed:
    `src/instar-wiki-agent-go/cmd/ab_parity/main.go` (the driver — one real
    Ollama query through `core.RunStream`, stdout as canonical
    `{"type","code?","text?"}` JSON-lines, exit 0 on `done`/1 otherwise; no
    hard deadline — a long answer is not a timeout, the harness owns the
    wall-clock budget) and `tests/ab_parity_go.py` (the 1:1 harness mirror of
    the Rust track's `tests/ab_parity.py`: Python `stream_query` in-process vs
    the Go binary, same fixed EN+DE pairs, same structural checker — shape
    `status* → token+ → one terminal last`, `thinking` first, `search` before
    the first token, `done` = Σ tokens, language-matched answer, ≥1
    `wiki.instar.com` citation — with the harness's 3-attempt retry on the
    Python side mirroring the engine's evaluator budget). Transcripts record
    under the `ab_go_` prefix so they never clobber the Rust track's `ab_`
    record. **Live evidence
    (`tests/reference_transcripts/ab_go_2026-11-12.txt`):** EN pair PASS both
    sides (`done`; python 807.9 s / 757 events / 3 citations, go 80.8 s / 893
    events / 4). DE pair first run FAILED on `[python]` only — the model
    answered the German question from parametric memory 3/3 with **no**
    `search` status (yet cited `wiki.instar.com`); Go searched and passed.
    Confirmed not an engine/prompt defect — the DE prompt line is byte-identical
    on both sides and the EN pair proved the search tool wired. Labelled
    **DE re-run → `RE-RUN VERDICT: PASS`** (python 1439.4 s / 1083 events /
    4194 chars / 4 citations, searched; go 65.9 s / 691 events / 2604 chars /
    4 citations) — same flake class, resolved the same way, as the Rust
    track's own `ab_2026-10-22.txt` (their Python DE was *worse*: it crashed
    `'NoneType' … 'language'`). No checker loosened. Gates: core suite 49
    tests / 0 failures; `npm test` 5/5; strict `npm run build` green;
    `gofmt`/`go vet` clean.
### Phase 7 — Packaging & release (~½ day) (✅ 2026-11-13 — DE packaged line a
documented deviation, everything else green)
23. `wails build` (production, tags from `wails.json`); verify the packaged
    binary in `build/bin/` outside the repo clone (fresh shell) — it must run
    without Node/Python, needing only Ollama + GTK/WebKit runtime libs.
    Rename/brand: `wails.json` `name`/`author`, window title, app icon
    (`build/` assets + `wails build` icon flags), `productName`.
    — **done (2026-11-12).** Product name "INSTAR Wiki Agent" in `wails.json`
    (`name`/`outputfilename`) and `main.go` (`Title`), parity with the Rust
    track and the Python `page_title`. Build tags `production,webkit2_41` —
    discovered the trap here: without `production` Wails compiles a
    deliberate **no-op stub that exits 0** ("works", does nothing), so a
    plain `go build` is not a smoke test of anything. `build/bin/instar-wiki-agent`
    verified outside the clone: `ldd` fully resolved (only system
    WebKitGTK/GTK needed at runtime), zero probe payload inside the binary.
24. Smoke on a clean user account (Ollama running): EN + DE question, error
    path with Ollama stopped → readable localized state, zero crashes.
    — **done (2026-11-13), with one documented deviation.** Rig:
    `tests/smoke_packaged_go.py` (orchestrator) + `tests/smoke_hook.py`
    (LLM hook doubles as the capture point; per-case admit tag — foreign
    probes get 403 + DENY log, all six admit/deny behaviours curl-verified;
    double reaping before launch and after teardown). Launch outside the
    repo clone, clean env, one turn per launch. **EN PASS** (678 events:
    4 status / 673 token / 1 done, terminal last, `done`=Σ tokens, 5
    citations, ~40 min inside the budget); **DOWN PASS** (correct
    `thinking → error` unreachable contract, zero tokens); **DE:
    4 labelled draws, zero structural violations** — each failure
    time-only (parity-frozen 600 s evaluator deadline ×3; wall-clock budget
    ×1, after which the budget was raised 2400→5400 s with the measured
    turn cited). Structural parity for DE stands on the headless A/B
    (`tests/reference_transcripts/ab_go_2026-11-13.txt`: Go DE `done`,
    920 events, 6 searches, 4 citations, German, checker-verified against
    the Python reference on the same box). No checker or parity constant
    moved; user-cleared close (2026-11-13); re-roll is
    `tests/smoke_packaged_go.py de`. Transcripts:
    `smoke_go_2026-11-12.txt`, `smoke_go_2026-11-13.txt`.
25. Update top-level `README.md`: Go/Wails app as the primary deliverable
    (build/run/test incl. §5 proxy notes), Python demoted to
    "reference & parity harness"; decide keep-vs-archive (keep, recommended).
    — **done (2026-11-13).** README now Go/Wails-first: product intro,
    getting started (tag gotcha + `goproxy.cn` note from §5), how it works
    (evaluator → ReAct → event protocol), UI, tests, live parity
    (`ab_parity.py` + `ab_parity_go.py`); repository layout lists all three
    tracks. Python section kept byte-identical (keep-vs-archive: **keep**,
    as this plan recommends — it is the authoritative behavioural reference
    and runs the parity harness); Rust track demoted to "earlier full
    migration" wording; docs order now leads with `go_migration_report.md`.
    (Committed as the follow-on commit of this close.)
    *Exit criterion: installable binary + README.* ✅ (binary verified 23;
    README this step; DE line deviation documented in
    `go_migration_report.md` Phase 7)

### Phase 8 — Camera settings & approval gate (✅ 2026-12-10 via the fallback clause — live camera check recorded deferred while the camera was unreachable; CLOSED 2026-12-12: camera reachable, live check green end-to-end, evidence in `tests/live_camera_transcript_go.md`)

> **Added 2026-11-02 to match the Rust plan:** the Python codebase gained
> INSTAR camera REST-API control (`src/instar_wiki_agent/commands.py`,
> `camera.py`, the propose/approve/execute gate in `agent.py`) **and** moved
> every formerly hard-coded string into the `.env` file loaded at startup
> (`config.py` + `dotenv`). Both arrive here together, because the config
> layer is what the camera layer needs.
>
> **Execution protocol (same as Rust Phase 8):** each step closes only when,
> in order: all suites green → this file marks the step ✅ with its exit
> evidence → `go_migration_report.md` appends the step (issues + time taken)
> → commit. One step per context window; whatever is half-finished is
> documented here, so the next session resumes from a file, not from memory.
> **No phase may end without the report entry + commit.**

#### Step 1 — Core camera port (registry + device I/O + env config)

- Port the 20-command registry 1:1 from `commands.py` into `core/commands.go`
  — field-spec kinds (toggle / int-range / choice / hex / polygon / 96-slot
  schedule), `ValidateKey`, `ValidateChanges` (incl. the
  bool-is-not-an-int, flat-carries-a-key and duplicate-key rejections),
  `CommandReference()` and `FormatChangeLines()`. The registry is the single
  source of truth for what may be written; the exact rejection-message suite
  from `tests/test_camera.py` (12 parametrized rejections + happy paths) is
  mirrored in the Go tests.
- `core/camera.go`: `parseFlat` / `parseGroup` (line-based parsers for
  `field="v";`, `field[1]="v";`, `field['snap']="v";`, ignoring
  `cmd`/`response` lines); `deviceRequest` (`net/http` + `SetBasicAuth`,
  per-request timeout, CGI-path validation `^/param\.cgi$`, plus the
  **empty-200-body guard** — unauthenticated cameras answer `200` with an
  empty body → hard error, never parsed as "empty state");
  `currentState` / `readCommand` (read-only GETs); `buildWrite` (merged
  full-field write: current state + overrides, per-key for group commands,
  no partial writes); `executePlan` (revalidate → read current state → one
  merged write per change → read-back → per-key verification report
  `ok`, `results[]`, `verification[cmd/key].verified`).
- `core/config.go` (NEW — the `.env` change from the Python side): a small
  **stdlib-only `.env` loader** (read the file, parse `KEY=VALUE` lines,
  ignore `#` comments and blank lines, `export ` prefix, optional quotes;
  no dependency — `joho/godotenv` stays out of `go.mod`) called once at app
  start **before** building the typed `Settings` — same env keys as Python
  (`INSTAR_DEVICE_URL/USERNAME/PASSWORD`, `INSTAR_WIKI_BASE_EN/DE`,
  `INSTAR_SEARCH_EN/DE`, `LLM_MODEL/LLM_BASE_URL[, LLM_API_KEY]`,
  `LLM_TEMPERATURE/LLM_TOP_P`), same validation rules, same defaults
  (`max_plan_age_seconds = 600`, `max_response_length = 10000`). At config
  time: path/queries/credentials embedded in the device base URL are
  rejected. The device section is **optional**: a missing `INSTAR_DEVICE_URL`
  produces an unconfigured device — never a config error — and the app starts
  camera-less. `.env` stays git-ignored, `.env.example` is the committed
  reference (unchanged from the Python side).
- New Go needs (no new modules): 12-hex `plan_id` from `crypto/rand` (like
  Python's `uuid.uuid4().hex[:12]`), `regexp` for the validation patterns.
- Evaluator parity hardening (landed alongside this in the Python reference —
  the Rust plan caught it as a WIP deviation): text fallback
  `languageFromText` (parity with Python `_language_from_text`), a dedicated
  `EVALUATOR_TEMPERATURE = 0.0` for the classification call, joining Ollama's
  `content`-as-array replies (parity `_content_to_text`), and after
  `EVALUATOR_MAX_ATTEMPTS` the **exact Python `RuntimeError` message** is
  surfaced — never a silent-English fallback.

*Exit criteria:* `go test ./core/...` green — the camera/config/validator
tests mirror `tests/test_camera.py` (the exact rejection strings are
byte-pinned); `wails build` clean; the app still boots camera-less
(`INSTAR_DEVICE_URL` unset → both camera tools answer `NO_CAMERA_MESSAGE`,
the approval flow is unreachable); plan ✅ + report entry + commit.
Known state: `executePlan` / `validateChanges` are unit-tested but
**unreachable from the running app** — the LLM has no camera tools yet.
Deliberate: that wiring is Steps 2–5.

— **Done (2026-11-14) ✅** `core/commands.go` (NEW, 936 lines — registry,
validators, `CommandReference`, `FormatChangeLines`, py-repr/str shims),
`core/camera.go` (NEW, 439 lines — parsers, `DeviceRequest` with
empty-body + `response="…"` refusal guards, `BuildWrite`, `ExecutePlan`,
`NewPlanID`), `core/settings.go` (NEW, 407 lines — stdlib `.env` loader,
typed `Settings`, `ConfigError`). 39 new top-level tests
(`core/commands_test.go` 21 incl. the 12 byte-pinned rejection subtests,
`core/settings_test.go` 18 incl. the wire-order + Basic-auth pins).
Gate (re-run at close, not assumed): `go vet ./...` clean; `go test ./...`
green (`core` ok 4.8 s); `go build -tags 'production,webkit2_41'` exit 0
(the `wails build` equivalent on this box); camera-less boot confirmed
(production binary, `INSTAR_DEVICE_URL/USERNAME/PASSWORD` unset → alive ≥6 s,
clean shutdown, no config error). Evaluator hardening items (L857–863)
verified present, not re-landed: `EvaluatorTemperature = 0.0`
(config.go:19), `languageFromText` (evaluator.go:121), `NormalizeContent`
(llm.go:366), pinned exhaustion message (evaluator.go:32).
Documented deviations: (1) the CGI-path check follows the byte-pinned
Python behavior (`startswith("/")`, not `"//"`, error
`Invalid CGI path: {path!r}`), not the `^/param\.cgi$` shorthand in this
plan text — the pinned test asserts a non-CGI path; (2) a plan with several
bad fields reports the first failure in REGISTRY order, not JSON insertion
order (no pinned test exercises multi-field failure); (3) `pyInt` rejects
underscore digit separators which Python's `int()` accepts — micro-deviation,
documented in-code, no fixture uses them; (4) the config port lives in NEW
`core/settings.go` rather than `core/config.go` (already taken by the
constants+prompts file — nothing clobbered); (5) wire params are an ordered
`[]Param` slice — Go's `url.Values.Encode()` would sort keys and break the
camera's require-`cmd`-first query.

#### Step 2 — Read-only `investigate_device` tool

- `App` gains access to loaded `Settings`; the Wails shell
  (`app.go::StreamQuery`) loads `config.Load()` **per call** before the run
  starts — a broken `.env` fails with a structured `Config` error (Python's
  verbatim `get_settings()` message), never a silent default.
- `investigateDevice(commandID)` in `core/agent.go` — the exact Python order:
  unknown id **first** (listing the 20 sorted ids), then unconfigured camera
  (`NO_CAMERA_MESSAGE`), then `camera.currentState` read. Group entries are
  `{"key": k, ...fields}` with Python's `sorted()` key order (non-numeric
  keys first alphabetical, then digits as **ascending integers** — an area
  "2" sorts before "10", which a lexicographic sort gets backwards — pinned
  by a dedicated test). Success payload is **rune-sliced** to
  `settings.MaxResponseLength` (parity with Python
  `json.dumps(payload, ensure_ascii=False)[:n]`).
- `runTool` dispatch branch added; missing `command_id` argument →
  `"Tool call failed: missing 'command_id' argument"`.
  `investigateDeviceSchema()` exposes `command_id` only — the device URL and
  credentials never leak into a model-visible tool argument (§4.4, same rule
  as the search endpoints).
- **System prompt becomes byte-exact with Python's `_system_prompt` up to the
  Phase-9 codebase segment**: `BASE + " Always answer in {language}.\n" +
  CAMERA_SYSTEM_RULES + "\n" + commandReference()`. The `CODEBASE_RULES`
  segment (Python's tail) is deliberately **not** added yet — it names tools
  the engine does not dispatch; it arrives with its tools in Phase 9.
- Golden-string tests pin the base prompt, the camera rules, and the assembly
  order against the Python source, so a word-drop in this class can never go
  quiet again.

*Exit criteria:* branch + schema + tests green; EN/DE shared prompt segment
byte-exact with Python's `_system_prompt` (only the language line differs)
→ plan ✅ + report entry + commit.
Known state: `investigate_device` is callable from the model and reads; it
has **no write path**, so it physically cannot mutate the camera.

— **Done (2026-11-20) ✅** `investigateDevice` in `core/agent.go` (the five
branches in exact Python order — unknown id **first** listing the 20 sorted
ids, then `NO_CAMERA_MESSAGE`, then read failure, group, flat — with
byte-pinned error texts, `InvestigateSchema()` exposing `command_id` only,
`sortedInvestigateGroups` digit-as-integer order, dispatch branch + the
missing-argument message); `dumpsCompact` in `core/tools.go` (both
`ensure_ascii` modes byte-pinned, surrogate-pair escape + DEL + float-repr
verified against `json.dumps` in the repo venv); the `ReadCommand` read path
in `core/camera.go` (exact error strings); per-call `LoadSettings()` in
`app.go::StreamQuery` (slot held) and both cmd drivers — a broken `.env`
fails with the verbatim `*ConfigError` before the run, never a silent
default; `SystemPrompt` full assembly
(`BASE + language + CameraSystemRules + CommandReference()`). 12 new
top-level tests: `core/investigate_test.go` (12 tests, 291 lines — 10
`TestInvestigateDevice*` byte-pinned against `agent.py` L384–426 with the
`fakeCamera` httptest wire fixture, + `TestDumpsCompactFloatParity` /
`TestDumpsCompactEscapeModes`) + the prompt golden pins
(`engine_test.go::fullSystemPrompt`, `parity_test.go` `camera_rules` /
`base_prompt` / `investigate_schema`). Gate (2026-11-20, re-run at close,
not assumed): `go test ./core/...` ok 7.6 s (incl. live-venv
`TestPythonParity`); `uv run pytest tests/test_main.py -q` 8 passed;
`~/go/bin/wails build` exit 0; camera-less boot from a marker-less
directory — the model called `investigate_device`, got `NO_CAMERA_MESSAGE`
verbatim, terminal `done`, no config error; live A/B
`uv run python tests/ab_parity_go.py` → **A/B PARITY PASS (EN, DE)**
(transcript `tests/reference_transcripts/ab_go_2026-11-20.txt`).
Documented deviations: (1) missing **or non-string** `command_id` →
exactly `"Tool call failed: missing 'command_id' argument"` — Python
surfaces its own pydantic failure text at that spot, we surface one stable
model-readable message (pinned); (2) `isAllDigits` is ASCII-only where
Python's `str.isdigit()` also accepts Unicode digits (`3`, `²`) — no camera
group key is a Unicode digit, divergence reachable only by hypothetical
input; (3) per-call fresh `LoadSettings()` vs Python's process-level
`lru_cache`'d `get_settings()` — stricter (config edits take effect without
a restart; message bytes identical); (4) the `investigate_device` schema is
compared semantically via `canon()` (sorted-key JSON round-trip) in
`TestPythonParity`, not byte-compared — structurally identical OpenAI tool
shapes; (5) branch-3 texts are `str(exc)` parity — `HTTPError` renders
`HTTP Error 401: Unauthorized`, transport failures
`device request failed: …` — byte-pinned, documented as parity, not
deviation. Verified parity, not deviations: the surrogate-pair escape
(`𝄞` → `\ud834\udd1e`), DEL raw only under `ensure_ascii=False`,
`json.dumps(-0.0)` (the Go sign-bit path is unreachable for literals and no
float ever reaches the live payload), flat duplicate keys (first position,
last value), and `response="200"` passing the guard.

#### Step 3 — `propose_device_changes` + approval pause

- `core/agent.go`: the second camera branch —
  `proposeDeviceChanges(changesJSON)`: JSON-string array in; invalid JSON →
  `"changes_json is not valid JSON: …"` (never a crash); then parse →
  `validateChanges` (rejections stay model-visible errors — loop continues) →
  build `{plan_id, changes, created_at}` (`plan_id` = 12-hex); **never
  writes**. When a valid plan is produced the loop **pauses**: a process-wide
  parking store (`core/approvals.go`: `park`/`take`/`peek` under a
  `sync.Mutex`) holds the pending plan + the paused `AgentState`, and the
  turn terminates with the new event
  `AgentEvent{kind:"approval", plan_id, changes, expires_in_seconds}`
  (terminal, exactly like `done`; added to `core/events.go` and the TS
  `AgentEvent` type in the same step so the wire contract stays 1:1).

*Exit criteria:* invalid-JSON / invalid-changes / awaiting-and-stored tests
green (mirror the three propose tests in `test_camera.py`) → plan ✅ + report
entry + commit.

— **Done (2026-11-21) ✅** `proposeDeviceChanges` in `core/agent.go` (the
four branches in exact Python order — `agent.py` L429–478: no-camera pinned
FIRST, invalid-JSON mapped through the CPython-style renderer,
`ValidateChanges` text verbatim, success → `{ok, status, plan{plan_id,
changes, created_at}, message}` (status = `awaiting_user_approval`) with
`changes` serialized once and reused in payload + parked plan),
`ProposeSchema()` (docstring byte-exact incl. the 96-char line, `changes_json`
string-only, appended LAST to the tools slice), `dispatch` now returns
`(string, *PendingPlan)`, and the `RunStream` terminal fork: when the last
valid proposal wins it parks it and the turn terminates with the
`approval` event `{plan_id, changes, expires_in_seconds, pair}` (pair last —
wire order pinned by `events_test`), otherwise the existing `done` path.
`core/approvals.go` (NEW): `sync.Mutex`-guarded park/take/peek/forget store,
`changesJSON` (entry order `command_id, key, params`, key always present /
normalized, params lexicographic — byte matching `validate_changes`/
`validate_params`), and the invalid-JSON mapper (`pyJSONDecodeError` +
`pyLineColumnChar` from Go's `syntax.Offset`). Propose NEVER writes and NEVER
parks itself — the hit-counter fixture asserts zero camera I/O. Tests:
`core/propose_test.go` (NEW, 5 tests: the three `test_camera.py` mirrors at
L480/L493/L510 + the no-camera pinned bytes + the empty-input invalid-JSON
message whole-message byte-exact); `core/parity_test.go` gains
`propose_schema` (canon-equal to the LIVE `convert_to_openai_tool`) + the
`changes_json is not valid JSON: ` contract string; `core/engine_test.go`
pins the tool set at 4 with `propose_device_changes` last. Gate (2026-11-21,
re-run at close, not assumed): `go vet ./...` clean; `go test ./...` ok
7.5 s (incl. live-venv `TestPythonParity`); `pytest tests/ -q` 102 passed;
`~/go/bin/wails build` exit 0; camera-less boot from a marker-less directory
— the model called `propose_device_changes`, got the pinned no-camera error
verbatim, answered the user, terminal `done`, no config error.
Documented deviations: (1) missing **or non-string** `changes_json` →
exactly `"Tool call failed: missing 'changes_json' argument"` (Step-2
`command_id` idiom — Python surfaces its own pydantic text there); (2) the
invalid-JSON tail is CPython-*style* but MAPPED from Go's `SyntaxError`
(message + offset, CPython's line/column formula) — the prefix is
byte-pinned and the tail is byte-exact only where both parsers provably
agree (empty input pinned whole-message); Go and CPython can flag the same
input at different offsets (`1 2`, `[1`), so those tails are documented,
not hidden.

#### Step 4 — `resolveApproval` Wails method + server-side gates

- `app.go`: bound method `ResolveApproval(planID, decision string)` —
  **the only entry point that reaches `executePlan`** (the write path is
  unreachable from the LLM). Server-side checks, identical to the Python
  approval node + actor node: decision must be `approve`/`reject`; `plan_id`
  must match the parked plan exactly; the plan must be unexpired
  (`max_plan_age_seconds = 600`); a plan is consumed on its first decision
  (no re-execution). Rejected / expired / wrong-id decisions produce a
  structured failure, fed back into the agent as a ground-truth message
  (`"Device execution result (ground truth…": <json>` shape), and the loop
  continues to a final answer. Approve → `executePlan` (the merged
  full-field write) → verification report into the final answer.
- Resume reuses the paused `AgentState` via a shared `finishTurn(state,
  emit)` — the resume run continues the same conversation with no
  re-evaluation (parity with the Python `resume_query` continuing the
  LangGraph checkpoint).
- The single-run guard in `app.go` must cover a parked run AND its resume —
  one run at a time, including across a decision.
- `StatusKind` "executing" / "rejecting" status events for the resume cues
  (the wire contract gains the two codes).

*Exit criteria:* actor-cluster mirror tests green (no-plan / id-mismatch /
rejected / expired / executes-and-consumes / failed-report), with the
zero-writes invariants holding at engine level → plan ✅ + report entry +
commit.

— **Done (2026-11-30) ✅** `core/resume.go` (NEW, 129 lines):
`Resume(ctx, planID, decision, emit)` — cue BEFORE consumption (approve →
`status executing`, reject → `status rejecting`), invalid decision → a
single `error` event `"decision must be 'approve' or 'reject'"` with the
parked plan untouched, not-found → `error` with the pinned
`planNotFoundMessage` (`it may already have been decided or expired`) and
the WHOLE store cleared (documented Go/Rust divergence — Python's
`approval_node` rejects and routes back); approved-and-unexpired →
`ExecutePlan` exactly once, then the verification report is appended as a
ground-truth `user` message (`"Device execution result (ground truth…) :"`
+ compact JSON, `{"ok": false, "error": "Execution failed: …"}` on failure)
and `runLoop` re-narrates the parked transcript; reject/expired consume the
plan and append NO message. `planExpired` is strict `>` on wall-clock float
seconds vs `max_plan_age_seconds` (default 600). `app.go`: bound method
`ResolveApproval(planID, decision)` mirroring `StreamQuery`'s guard — nil
check, empty-planID check, single-run slot claimed under `a.mu`
(same busy text — L1059-1060 covered: one run at a time, including **across
a decision** of a parked run), `core.LoadSettings` while holding the slot
(config error → cancel + synchronous release), goroutine defers the release
and calls `a.agent.Resume`; failures are EVENTS, never bound-method errors.
Frontend (minimal, per plan — the panel is Step 5): `Transport.resolve` in
`frontend/src/agent.ts` (interface + `wailsTransport` delegate + mock
reject-on-bad-decision), hand-added `ResolveApproval` to the wailsjs
bindings (`App.js` + `App.d.ts`, mirroring the existing hand-edited
`StreamQuery` shape; struct binding in `main.go` needs no change). Tests:
`core/resume_test.go` (NEW, 9 `TestResume*`): invalid decision leaves the
plan parked and emits exactly one error; not-found (unknown id) → pinned
message + zero camera hits; wrong id clears the store, a second decision on
the surviving parked plan reaches not-found (single-consumption); reject →
consumed, zero writes, no message appended; expired (created 601 s back,
strict `>`) → approved-plan path refused, zero writes; approved
executes-once → exactly 2 read GETs + 1 SET write against the `httptest`
fake, `ok` report, re-narration over the parked transcript (`s_text2`
`"First "` + `"World!"` → `done`), and a second `Resume` on the same id is
not-found. Fixture lesson pinned in the file: Go raw strings do not
interpret `\n` — the fake `setmdattr` reply needs a real newline for the
`^response="([^"]*)";` refusal anchor (`camera.go` L48) to match.
Gate (2026-11-30, re-run at close, not assumed): `go vet ./...` clean;
`go test ./...` — `core` ok 4.3 s (full suite green); `go build ./...`
clean, `gofmt` clean on the touched files; `pytest tests/ -q` 102 passed,
1 skipped (byte parity — Python untouched this step); frontend
`tsc && vite build` green, `vitest run` 5/5.

#### Step 5 — `ApprovalPanel` UI (EN/DE) + composer lock

- `ApprovalPanel` React component (mirror of Rust's, `agent.ts` transport is
  the only Go-specific surface): plan rows (via a `formatChangeLines`
  port in `approvalFormat.ts`), the "nothing written yet" hint, expiry
  caption, Approve (thumbs-up, primary) / Reject (thumbs-down, secondary)
  buttons disabled while a resume is in flight; EN/DE strings copied
  verbatim from `main.py` (`approval_title`, `approval_hint`,
  `approval_ready`, `approve`, `reject`, `executing`, `rejecting`,
  `expires`). Rendered when the `approval` event arrives and while the
  thread still holds a pending plan. Composer stays disabled until the
  decision is made.

*Exit criteria:* `npm test` scenarios green (panel appears, approve path,
reject path, new-chat clear) → plan ✅ + report entry + commit.

Gate (2026-12-09, re-run at close, not assumed): `go vet ./...` clean;
`go test ./...` — `core` ok 13.5 s (full suite green); `pytest tests/ -q`
102 passed, 1 skipped (byte parity — Python untouched this step); frontend
`tsc && vite build` green (bundle 235.59 kB), `vitest run` 12/12 (2 files,
1.0 s); `~/go/bin/wails build` green in 11.9 s. `gofmt -l` flags five
PRE-EXISTING committed files (comment-alignment / struct-tag padding from
earlier steps; Step 5 touched zero Go files) — fixed in a separate
formatting-only commit. The TS `formatChangeLines` port was verified
byte-identical against the LIVE Python `format_change_lines` on every shape
the unit tests pin (group row, flat row, `(no fields)`, missing
`command_id`, non-dict fallback incl. the `'oops'` repr quoting).

#### Step 6 — Invariant suite (httptest camera + scripted LLM) + optional camera

Mirrors `tests/test_camera.py::test_graph_*` end-to-end (stdlib `httptest`
instead of wiremock — same invariants):

- **zero** `set*` requests hit the mock before a decision;
- exactly **one** merged full-field write after approve (exact param set
  asserted, e.g. `cmd=setmdattr, area=1, enable=1, rect=1, s=80, …`);
- read-back present and `verified: true`;
- reject / wrong `plan_id` / expired plan → zero writes + structured failure
  surfaced in the final message;
- flat command (`odattr`) flow through the same gate, key omitted in the
  write;
- empty-200-body → hard error; bad CGI path → config/build-time rejection.
- **Optional camera** (parity with the Python change): with the device
  section unset, both camera tools answer the single structured
  `NO_CAMERA_MESSAGE`, the approval flow is unreachable (no proposal can
  ever be built), and `executePlan` keeps the same guard as a last line of
  defence. Test: the unconfigured camera never emits a request to the mock.

*Exit criteria:* httptest suite green with the zero-writes-before /
single-write-after invariants → plan ✅ + report entry + commit.

Gate (2026-12-10, re-run at close, not assumed): `go vet ./...` clean;
`go test -count=1 ./...` — `core` ok (full suite green, incl. the 5 new
`TestInvariant*` end-to-end proofs: full mdattr approve flow, reject
flow, wrong-plan-id wipe, flat odattr flow, camera-unset guards);
`pytest tests/ -q` 102 passed, 1 skipped (byte parity — Python untouched
this step); frontend `tsc && vite build` green (bundle 235.59 kB,
unchanged — Step 6 touched zero frontend files), `vitest run` 12/12 (2
files); `~/go/bin/wails build` green in 3.2 s. `gofmt -l` clean on the
project tree (the untracked vendored `wails-2.17.0/` tree carries
pre-existing third-party formatting debt — out of scope). The six SSE
fixture bodies were generated from the Python reference and spliced
verbatim; the wire-order merged-write RawQuery, the approval `Changes`
bytes, and the read-back verification shapes are byte-pinned, not
eyeballed.

#### Step 7 — Close: live check (camera permitting) + report + gate

Live check against the real camera (same as the Python app): investigate →
propose → panel → approve → verified report; then reject a fresh plan →
camera state unchanged (read before/after). **If no camera is reachable from
this box, the Step-6 httptest suite is the exit criterion and the live check
is recorded as deferred with the reason.**
Finish the Phase 8 sections of `go_migration_report.md` (issues + time per
step), tick the Phase 8 lines of the acceptance checklist (§9), commit.

*Exit criteria:* live flow green (or recorded deferred) + report complete +
checklist ticked → **Phase 8 complete, committed.**

Gate (2026-12-10, re-run at close, not assumed): `go vet ./...` clean;
`go test -count=1 ./...` — `core` ok (7.55 s, full suite green incl. the
Step-6 invariant proofs); `uv run pytest tests/ -q` 102 passed, 1 skipped
(byte parity — Python untouched this step); `gofmt -l` clean on the project
tree (vendored `wails-2.17.0/` third-party debt out of scope). Frontend +
Wails build untouched since Step 6's green gate (`f1cb17a`): zero frontend
files changed this step, so no rebuild was needed.

**Live camera check: DEFERRED, with evidence.** `.env` sets
`INSTAR_DEVICE_URL=http://192.168.2.224/…`, but two independent probes from
this box failed: first probe HTTP 000 after ~3 s timeout, second probe HTTP
000 in 0.61 s with curl exit 6 (host unreachable); the close re-probe gave
curl exit 7 (connection refused). The camera is simply not on this network
segment. Per this step's own fallback clause ("If no camera is reachable from
this box, the Step-6 httptest suite is the exit criterion and the live check
is recorded as deferred with the reason"), the Step-6 `httptest` invariant
suite is the exit criterion and Phase 8 closes on it. The live check can be
re-run from a network that can reach the camera without any code change.

**UPDATE 2026-12-12 — deferral closed: live check run and green.** The camera
came back onto this network segment. New driver
`src/instar-wiki-agent-go/cmd/live_camera/main.go` (state-independent by
design — it moves a value through the real approval gate, verifies the move by
read-back, restores the original value, then rejects a fresh plan and verifies
the camera did not move; exit 5 on any net-zero outcome, so the Rust
`live_camera_flow.rs` false-positive trap cannot recur). Run against
`http://192.168.2.224/` (admin), LLM `qwen3.8:latest`: **exit 0,
`LIVE_CHECK_OK`** — approve moved `enable[1]` 1→0 (1 value genuinely moved vs
BEFORE), driver-built revert restored 0 differing lines, reject left all 82
state lines identical. Evidence: `tests/live_camera_transcript_go.md`. Camera
left exactly as found. This closes the camera deferral recorded above; no code
change was needed beyond the driver.

§9 checklist ticks: the three unambiguously-Phase-8 lines are ticked (camera
writes only via approval flow; reject/wrong-id/expired never write;
ApprovalPanel). Two compound lines deliberately left unticked: the
byte-exact-system-prompt line (its codebase tool-set-leak clause is Phase 9;
the byte-exact prompt clause itself is already proven by
`core/parity_test.go` check #1 and check #5) and the Go-core-tests line (its
two-stage codebase turn test is Phase 9). Neither is skipped by oversight —
both get their Phase-9 tick when those clauses land.

### Phase 9 — Codebase RAG tools (object-detection source search) (✅ 2026-12-11 — all 3 steps done; live A/B byte-identical top-k + top-function; embeddings-down contract pinned)

> **Added 2026-11-02 to match the Rust plan.** Second new Python feature:
> read-only source search + context over the object-detection code, exposed
> as a two-stage tool pair (vector similarity → full block).

**Index format — DELETED (Python-side decision, 2026-10-25).** The
static versioned artifact is implemented as
`scripts/export_code_index.py` and **already generated**:
`db/object_detection/code_index.json` — `"format": "instar.codeindex"`,
`format_version: 1`, 621 chunks, 35 files, 1024-d vectors,
`qwen3-embedding:0.6b`, each chunk carrying its precomputed `enclosing`
span. The Go app loads this artifact read-only — **no SQLite / HNSW /
Chroma in the Go side**, no index-format risk. `scripts/build_code_db.py`
stays Python-only (it only runs when the source changes) and is deliberately
**not** ported. Two read-only tools, the same two-stage pattern as wiki
search → scrape: `search_codebase(query, limit)` (stage 1, vector
similarity — returns `{source, chunk_index, start_index, snippet}` per hit,
plus `ok`) and `get_code_context(source, chunk_index)` (stage 2 — the FULL
enclosing function/class from the stored span or a character-window
fallback, capped at 12k chars).

#### Step 1 — `core/codebase.go` (load, embed, rank, context)

- `searchCode(query, limit)` — embeds the query via the Ollama embeddings
  endpoint (small addition to the LLM client; same server via
  `LLM_BASE_URL`, model `CODE_EMBEDDING_MODEL`), ranks the in-memory chunks
  by cosine — ~621 × 1024-f vectors ≈ 2.5 MB, hand-rolled dot product, **no
  extra modules** — and returns the same JSON shape as the Python tool:
  `{"ok": true, "results": [{source, chunk_index, start_index, snippet}]}`.
- `getCodeContext(source, chunkIndex)` — resolves the file (stored
  `absolute_path` first, then `CODE_ASSETS_DIR/source`), slices the
  precomputed `enclosing` span (`lines[start_line-1..end_line]`, same header
  format, 12k cap); a null span means the character window around
  `start_index`. **No AST port**: the spans come from the artifact.
  Rune (code-point) slicing throughout, matching Python's `str` indexing.
- Identical readable error strings as Python (the four error shapes in
  `core/codebase.py`), byte-pinned by tests.
- Config: keys + defaults already live in `Settings` since Phase 8 Step 1
  (`CODE_COLLECTION`, `CODE_DB_DIR`, `CODE_ASSETS_DIR`,
  `CODE_EMBEDDING_MODEL`, `CODE_EMBEDDING_BASE_URL` → falls back to
  `LLM_BASE_URL`). Missing index/model → the readable "not built" message
  instead of a crash.

*Exit criteria:* no-crash matrix green (index missing / file missing / no
chunk for the pair / embeddings endpoint down — each yields the matching
readable tool error, the turn still terminates, never a panic);
span-slice + window tests mirror `tests/test_codebase.py` → plan ✅ + report
entry + commit.

Gate (2026-12-10, re-run at close, not assumed): `go vet ./...` clean;
`go test -count=1 ./...` — `core` ok (7.31 s post-gofmt), incl. the 10 new
`core/codebase_test.go` tests (7 `get_code_context` branches mirroring
`tests/test_codebase.py` stage-2 at :148/:172/:191/:209/:231/:246/:269,
shape-1 missing-index + shape-2 bad-limit gates, and the Go-only cosine
ranking test); `uv run pytest tests/ -q` 102 passed, 1 skipped (Python
untouched this step); frontend vitest 12/12 (2 files — zero frontend files
changed this step); `~/go/bin/wails build` green in 3.32 s; `gofmt -l`
clean on the project tree after `-w` on the two new files (vendored
`wails-2.17.0/` third-party debt out of scope). All four Python error
shapes byte-pinned in the tests (shape 1 with the model in SINGLE QUOTES
`'qwen3-embedding:0.6b'`, mirroring Python's `_fake_settings`); the
ranking test uses tools_test.go's fixed-body `newHTTPDouble` and
hand-computable vectors (query [1,0,0]; a aligned, b orthogonal, c
anti-aligned → limit 2 keeps [a, b]). Artifact audit correction: the plan
and the report's earlier inventory said 621 chunks / 35 files; the real
`db/object_detection/code_index.json` holds **2474 chunks / 96 files /
1024-d** — no behaviour impact (ranking is in-memory O(n·d)), recorded in
the report's Step-1 entry.

#### Step 2 — Tool wiring + two-step turn + live A/B

- `core/agent.go`: register `search_codebase(query, limit=5)` and
  `get_code_context(source, chunk_index=0)` branches + the model-visible
  schemas (arg names exactly as the Python tools); the tool array is the six
  Python-order tools, prompt rule "cite the file name" from
  `CODEBASE_RULES` now **appended** to the system prompt (byte-exact vs
  Python, gold-pinned).
- Scripted-LLM test: the two-step turn
  (`search_codebase` → `get_code_context` with the same `source` +
  `chunk_index`) runs in order and the final answer cites the file name.
- Live A/B: the same question through `agent.py::stream_query` (Python, real
  Ollama) and the Go engine (real Ollama — same local
  `qwen3-embedding:0.6b`, so top-k is comparable): same top-k sources and the
  same full function for the top hit. Transcript saved under `tests/`.

*Exit criteria:* suite green + A/B transcript saved → plan ✅ + report entry
+ commit.

Gate (2026-12-11, re-run at close, not assumed): `go vet ./...` clean;
`go test -count=1 ./...` — `core` ok (8.19 s), incl. the 2 new
`core/agent_codebase_test.go` tests (no-index structured error; two-step
turn through the full engine) and the re-pinned `engine_test.go` wire
asserts (6 tools, indices 0–5, codebase tools BETWEEN scrape and
investigate, matching Python's `_tools_for`); `uv run pytest tests/ -q`
102 passed, 1 skipped (Python untouched this step); frontend vitest 12/12
(zero frontend files changed this step); `~/go/bin/wails build` green —
binary rebuilt (11,125,984 bytes). Live A/B: `tests/run_codebase_ab_go.sh`
→ **LIVE_AB_PARITY: PASS** — top-k identical on both halves
(`start_watchdog.py#6, start_watchdog.py#1, run_od_model_server.py#8,
start_watchdog.py#0, cloud_pipeline/_detector.py#0`) and the stage-2 block
byte-identical (8999 bytes each); transcript committed at
`tests/ab_codebase_transcript_go.md`. Turn-level status-cue counts differ
(PY 9 vs GO 8 search calls) — nondeterministic model behavior, recorded not
diffed, per the runner's header convention. Two honest notes: (1) the first
A/B run reported a stage-2 "mismatch" that turned out to be a DRIVER
extraction artifact — Python's `print(top_fn)` appends a trailing newline,
the Go driver's `fmt.Print` did not, so the `GO_TOPFN_END` marker glued to
the block's last line and the awk extractor swallowed everything after it;
fixed with `fmt.Println`, re-run green. (2) The November transcript's
8343-byte stage-2 block is stale — the asset snapshot changed outside git
(8343→8999); the Go twin transcript records the current figures. Public
surface renamed this step to mirror Python/Rust: `CodebaseRow`,
`SearchCodebase`, `GetCodeContext` exported (word-boundary sed; the
wrapper methods `searchCodebaseTool`/`getCodeContextTool` stay unexported,
matching the wiki tools' private wrappers). Parity check upgraded: the
prompt invariant in `parity_test.go` went from prefix to FULL equality
(`BASE + language line + camera rules + command reference + CODEBASE_RULES`,
in that order) against live Python's `_system_prompt`; both codebase schemas
are byte-compared against `convert_to_openai_tool` output from the live
`.venv`.

#### Step 3 — Close: report + docs + gate

Finish the Phase 9 sections of `go_migration_report.md` (issues + time per
step), README (codebase tools; the `CODE_*` `.env` keys are already
documented in `.env.example`), tick the Phase 9 lines of the acceptance
checklist (§9), commit.

*Exit criteria:* report complete + checklist ticked → **Phase 9 complete —
all Go phases executed, committed.**

## 7. Risks & open questions (defaults in bold)

1. **`wails dev` unusable on this machine** (gotcha 2). **Default: dev-loop A
   (§6 Phase 1)** — Vite HMR + MockTransport for UI, full `wails build`
   (≈17 s) for integrated runs. Only escalate to B (patch local Wails source)
   if the rebuild loop hurts; C remains free on 4.0-equipped machines.
2. **The no-op `go build` trap** (gotcha 1). Mitigation: §5 rules + a CI-style
   `make build` that *always* passes tags; treat any GTK-free ELF as a bug, not
   a build.
3. **SSE `tool_calls` chunk reassembly** (arguments fragmenting across deltas,
   multi-call index ordering) — mitigated by Phase 2's scripted-LLM tests using
   a captured real-Ollama recording (capture one during Phase 3 step 12's live
   run and keep it as a fixture).
4. **HTML-text fidelity** vs Python's `HTMLParser` (Go's tokenizer is stricter
   on malformed markup). **Mitigation:** port the skip-tag list verbatim and
   diff extracted text on ~10 sample wiki pages (EN+DE) — script it, diff files.
5. **Model non-determinism** → parity = structure + tool calls + language,
   never text equality (Phase 6 step 22).
6. **Ollama is a hard runtime dependency** inside a desktop app (newly user
   facing): show a localized "Ollama not reachable" state on `error` events —
   small, do it in Phase 4/5, not a settings screen.
7. **China network for *users***: the binary itself only needs Ollama +
   webkit/gtk libs; `go install golang.org/x/...` is never needed at runtime —
   but **document the goproxy.cn/npmmirror settings** so a rebuild from source
   on a CN network doesn't surprise anyone (already in §5).
8. **Wails version drift**: v2.17 pinned across CLI binary, `go.mod`, and the
   vendored source. Don't mix versions; if Wails later adds a proper
   `--tags`/webkit-config for `dev`, prefer that over any local patch.
9. **Concurrency correctness**: one agent goroutine at a time (guard); window
   close cancels via context. Test the close-mid-stream path explicitly in
   Phase 4 step 15's smoke.
10. **Config sourcing (Phase 8)** — the Python app now reads all config from
    the environment (`.env`); the Go app must do the same (Step 1 of Phase 8,
    stdlib-only loader) with the identical keys/validation. A settings UI is
    explicitly out of scope. New: **camera credentials in `.env` are live
    secrets** — `.env` stays git-ignored, `.env.example` carries only dummies;
    the Go app must never log the password (the `Authorization` header goes
    into transport logs easily — keep the device client's request logging at
    warn-or-silent for the device module, and the tests must not print it).
11. **Secrets otherwise**: none — Ollama is local, the API key is the dummy
    string (keep the same value so request payloads compare), wiki APIs are
    unauthenticated (as today).
12. **Code-index format drift (Phase 9).** Chroma's SQLite + HNSW blob layout
    is an internal format that can change between `chromadb` releases, and the
    Go app must not have to care. **Mitigation:** default to the
    self-describing static artifact (`db/object_detection/code_index.json`,
    generated by `scripts/export_code_index.py`), and re-verify the snapshot
    test whenever that script runs against a newer chromadb.
13. **Platform matrix**: dev + target = this Linux box (Arch/Omarchy). Windows
    boilerplate dir exists in the repo; a Windows release is a `wails build`
    story elsewhere — deferred, not in scope here.
## 8. Dependencies to add

Go (`go.mod`) — deliberately minimal, stdlib-first:

| Module | Why | Notes |
|---|---|---|
| `golang.org/x/net` (`html`) | tokenizer for the scraper (Phase 3 step 10) | already in the graph via wails — promote to a direct require; reachable through goproxy.cn |
| *(none else required)* | `net/http` (SSE+JSON), `context`, `encoding/json`, `strings`, `net/url` are stdlib | if Phase 1 picks option (b): `sashabaranov/go-openai` instead of `llm.go` |

Dev-only (Go): none — `net/http/httptest` covers the mock-LLM server.

Frontend (`frontend/package.json`):

| Dep | Why |
|---|---|
| *(production: none new)* | React 19 + Vite + TS already in the boilerplate |
| `vitest`, `@testing-library/react`, `jsdom`, `@testing-library/jest-dom` (dev) | mirror the four `test_main.py` scenarios (Phase 6) |
| Material Symbols font files (self-hosted under `src/assets/fonts/`, woff2) | icons identical to the Streamlit app, no CDN dependency |

No component library needed — ~6 small components + plain CSS keeps the surface
small (same stance as the Rust plan).

Tooling (not Go/npm deps): the bundled `wails` CLI 2.17.0 (repo copy), `gcc`
+ `pkg-config` + gtk3/webkit2gtk-4.1 dev files (all present, §2).
## 9. Acceptance checklist (definition of done)

The Go/Wails app is "done" when, with Ollama running:

- [x] EN question → English answer, EN wiki endpoints hit; DE question
      (e.g. *"Wie konfiguriere ich den INSTAR MQTT Broker?"*) → German answer,
      DE endpoints hit (verified in the A/B transcript). (Phase 6:
      `tests/reference_transcripts/ab_go_2026-11-20.txt` — Q(EN) + Q(DE)
      both sides, `VERDICT: PASS`; the DE answer is German and both sides
      cite `wiki.instar.com`.)
- [x] Multi-step turns (search → scrape → answer) complete and are cited with
      URLs that open in the **system** browser. (A/B transcripts show the
      search → scrape → answer turns completing; citation URLs open via
      `wailsruntime.BrowserOpenURL` — `app.go:248`, the Wails system-browser
      call, never the webview.)
- [x] Token-by-token streaming visible; status cue cycles thinking → searching
      → thought/complete in the same order as the Streamlit app. (Order
      identical on both tracks: `thinking` first, `search` cues before the
      first token, exactly one terminal last — pinned structurally in every
      A/B transcript and the frontend's streaming test.)
- [x] Composer disabled while streaming; one run at a time; window close during
      a run leaves no zombie goroutine and no partial assistant message.
      (Composer: `disabled={active || hasPendingPlan}` — `App.tsx:410`;
      one-run-at-a-time: the synchronous `busyRef` double-submit guard
      (`App.tsx:107/242`). Window close: the run ctx derives from the Wails
      app ctx (`app.go:65-73`), the stream loop aborts on ctx cancellation
      (`llm.go:262`), and the error path fabricates no assistant message
      (frontend test, 1 bubble). The zombie-goroutine clause is by design
      (Wails runtime behaviour), not headlessly pinned — honest note.)
- [x] EN/DE interface toggle changes **labels only**. (Frontend test: the
      toggle switches interface copy to German; the reply language is decided
      by the evaluator from the question, never from the toggle — README
      states this explicitly.)
- [x] New chat clears the thread; suggestion pills appear only when the thread
      is empty and act as one-click prompts. (Frontend tests: empty state
      shows the three localized pills; New chat clears the thread, the
      pending-approval panel and re-locks the composer.)
- [x] Ollama error / empty answer handled without a crash or a phantom
      assistant message (localized, readable state). (Frontend error-path
      test: exactly one bubble (the user's), localized prefix + payload;
      engine-side typed error events for transport failures and HTTP 500;
      packaged DOWN smoke reaches `thinking → error` with the unreachable
      contract text and zero tokens — Phase 7 transcript.)
- [x] Go core tests (mock LLM, stdlib `httptest`) + React component tests
      (Vitest + fake transport) + one live A/B transcript all green.
      (133 top-level Go Test funcs, `go test ./core/...` green; vitest
      12/12; live A/B transcripts committed under
      `tests/reference_transcripts/` + `tests/ab_codebase_transcript_go.md`.)
- [x] `wails build` produces a packaged binary that runs without
      Node/Python/Go installed (GTK3 + WebKit2GTK 4.x runtime present).
      (Phase 7: production-flags build (`production,webkit2_41`), `ldd`
      all-resolved self-contained binary; smoke launches it outside the repo
      clone in a clean env — EN PASS, DOWN PASS; the DE packaged line is the
      documented Phase-7 deviation: four time-based draws, zero structural
      violations, headless DE A/B structurally perfect.)
- [x] `README.md` documents build/run/test, including the §5 proxy notes for
      CN-network machines. (README: build/run/test blocks + the GOPROXY
      `goproxy.cn` note; test counts corrected at this close — 133 Go /
      12 vitest.)
- [x] All runtime config comes from `.env` (loaded at startup by
      `core/config.go`), byte-for-byte the same keys/validation/defaults as
      Python's `config.py`; the app starts camera-less when
      `INSTAR_DEVICE_URL` is unset (never a config error). (`settings_test.go`
      — 17 tests: required wiki keys, temperature validation, dotenv parsing
      + real-env precedence, trailing-slash trim, embedded-credential
      rejection, `TestDeviceIsOptionalWhenURLIsMissing` = camera-less start.)
- [x] Camera writes only ever happen through the approval flow: the httptest
      camera shows **zero** `set*` requests before an Approve and exactly
      **one** merged full-field write after; the write is read back and
      verified. (Step 6/7: `core/invariants_test.go` — 5 `TestInvariant*`
      proofs, wire-order merged write byte-pinned; live camera check CLOSED
      2026-12-12 against `http://192.168.2.224/` — approve moved a real
      value, revert restored it, reject left 82 lines identical, exit 0;
      `tests/live_camera_transcript_go.md`.)
- [x] Rejecting, approving a wrong `plan_id`, or letting a plan expire never
      writes; the failure is surfaced in the final answer. (Step 6: reject
      flow = 1 read 0 writes; wrong-plan-id → executing cue + terminal
      ErrorEvent + whole-store wipe, zero LLM calls; expired plan pinned by
      `TestResumeApproveExpiredPlanNeverWrites`.)
- [x] `ApprovalPanel` shows the plan, localised strings, and disables the
      composer + decision buttons while a resume is in flight. (Step 5:
      EN/DE strings pinned; composer lock + in-flight disable covered by the
      frontend test suite, 12/12 green.)
- [x] The Go system prompt is **byte-exact** with Python's `_system_prompt`
      for the active feature set (EN and DE differ only in the language line);
      the camera and codebase tool sets carry no device URL, credentials or
      index paths in a model-visible argument (§4.4). (Phase 9: `parity_test.go`
      checks FULL equality of the assembled prompt — `BASE + language line +
      camera rules + command reference + CODEBASE_RULES`, in that order —
      against live Python output; both codebase schemas pinned byte-exact
      from Python's `convert_to_openai_tool` (`schema_test.go`): the model
      sees only `query`/`limit` and `source`/`chunk_index` — no URL,
      credential or path.)
- [x] Codebase two-stage tools wired in the Go ReAct loop: `search_codebase`
      (stage 1, vector) + `get_code_context` (stage 2, full block) — both
      read-only, exact Python argument names + error strings. (Phase 9: tool
      order pinned at 6 (`search_instar_wiki, scrape_wiki_page,
      search_codebase, get_code_context, investigate_device,
      propose_device_changes`); wrapper branches mirror `agent.py:346-378`
      — compact error envelope, plain-string no-hits, ensure_ascii=False
      success envelope; `agent_codebase_test.go` drives the full loop via
      `scriptedLLM`.)
- [x] Codebase no-crash matrix: missing index / missing chunk / missing file /
      embeddings-down each yield a readable tool error and the turn
      terminates — never a panic (mirrors `tests/test_codebase.py`). (Phase 9:
      missing index → `TestSearchCodebaseReportsAMissingIndex` +
      `TestAgentSearchCodebaseToolWithoutIndexReturnsStructuredError`;
      missing chunk → `TestGetCodeContextRejectsUnknownSourceChunk`; missing
      file → `TestGetCodeContextReportsAMissingSourceFile`; embeddings-down →
      `TestEngineSearchCodebaseEmbeddingsDownTurnTerminates` — readable error
      as an ordinary tool message, turn terminates, endpoint hit exactly once,
      no retry storm.)
- [x] Codebase live A/B: the same question through Python (Chroma) and Go
      (`code_index.json`) returns the SAME top-k and the SAME full top
      block, byte-identical, against the same local embeddings. (Phase 9:
      `tests/ab_codebase_transcript_go.md` — top-k AND top-function
      byte-identical across halves, stage-2 block 8999 bytes on both sides,
      same `qwen3-embedding:0.6b` at localhost:11434.)
- [x] **Go core tests green** (`go test ./core/...`) with the exact-camera-
      rejection suite, the two-stage codebase turn test, and the camera
      zero-writes-before / single-write-after invariants pinned. (Phase 9
      close: 133 top-level Test funcs, `go test -count=1 ./...` ok, `go vet`
      clean; camera rejection = `resume_test.go`/`invariants_test.go`,
      codebase turn test = `agent_codebase_test.go`, invariants =
      `invariants_test.go` 5× `TestInvariant*`.)

## Appendix — how this track differs from `rust_migration.md`

| | Rust/Tauri | **Go/Wails (this plan)** |
|---|---|---|
| IPC | Tauri commands + `Channel<AgentEvent>` | Wails bound methods + runtime `EventsOn`/`EventsEmit` |
| HTTP/SSE | `reqwest` + tokio | stdlib `net/http` (goroutine = the "runtime") |
| HTML parse | `scraper`/`kuchikiki` | `golang.org/x/net/html` tokenizer |
| LangGraph replacement | hand-rolled loop in `core/agent.rs` | hand-rolled loop in `core/agent.go` (same conclusion) |
| Linux webkit | webkit2gtk-4.1 (Tauri v2 needs 4.1) | webkit2gtk-4.1 via Wails' `webkit2_41` build tag (default 4.0 absent here) |
| Unique gotchas | cargo feature verification | no-op `go build` trap, `wails dev` tag limits, `build:tags` in wails.json |
| Effort | moderate–high | moderate (slightly lower: stdlib covers the LLM client; UI port identical) |

The parity target (§3), event protocol (§4.3) and acceptance bar (§9) are the
same in both tracks, so either deliverable can be chosen against the *same*
checklist.
