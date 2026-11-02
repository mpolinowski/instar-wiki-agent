# INSTAR Wiki Agent — Migration plan: Python/Streamlit → Rust/Tauri

*Date: 2026-10-20* · Status: proposal (no code written yet)

## 1. Goal and scope

Replace the Python app (Streamlit UI + LangGraph ReAct agent + Ollama/LangChain
stack) with a **native Tauri 2 desktop application**:

```bash
React 19 + TypeScript (Vite)      ── Tauri IPC (serde JSON events) ──         Rust core (tokio)                      ── HTTPS ──
┌────────────────────────────┐      (invoke + streamed AgentEvent)       ┌──────────────────────────┐        ┌──────────────────────────┐
│ chat UI (dark, EN/DE)      │ ───────────────────────────────────────▶ │ evaluator / agent loop   │ ────▶ │ Ollama (OpenAI-compat.   │
│ composer, status cue,      │ ◀─────────────────────────────────────── │ tools: wiki search/scrape│        │ localhost:11434/v1       │
│ suggestions, i18n          │     streamed events, streaming answer     └──────────────────────────┘        │ Elasticsearch +          │
└────────────────────────────┘                                                                               │ wiki.instar.com scraping │
                                                                                                             └──────────────────────────┘
```

- **Keep ALL functionality** of the current app (see §3 inventory): evaluator
  language detection, per-invocation tool binding, ReAct loop, streaming
  answer, status cues, EN/DE interface toggle, new chat, suggestion pills,
  error handling, the same event protocol shape.
- The Python tree (`src/instar_wiki_agent/`) is **kept as the reference
  implementation** for parity testing and remains runnable until (or unless)
  the Rust app is retired at the very end.
- Deliverable per platform: one bundled desktop executable (no Python runtime,
  no local web server). Tauri's release profile in the boilerplate is already
  tuned for that (`lto = true`, `strip = true`, `panic = "abort"`).

Out of scope (explicitly *not* part of "full functionality", only listed so
they don't sneak in): settings UI, persisted chat history, multiple
concurrent runs, other LLM providers, markdown rendering (the system prompt
forbids markdown in answers).

## 2. Verified baseline (checked during this planning pass)

Everything below was verified on this machine before writing the plan:

| Check | Result |
|---|---|
| `rustc` / `cargo` | 1.98.1 ✅ |
| `node` / `npm` | 26.7.0 / 12.0.2 ✅ (`node_modules` already installed in the boilerplate) |
| Ollama | running, v0.40.6 at `http://localhost:11434` ✅ |
| webkit2gtk-4.1 (Tauri Linux req.) | 2.54.1 present ✅ |
| Tauri boilerplate `cargo check` (src-tauri) | **passes** (32 s cold-cache free) ✅ |
| React boilerplate `npm run build` | **passes**, dist output produced ✅ |
| **Ollama tool calling with `qwen3.8:latest`** (the single most important technical assumption) | live `chat/completions` call with `tool_choice: "required"` returned a proper `tool_calls[0]` (id + JSON `arguments`) for the German test query ✅ |

That last check is decisive: both the Python evaluator node
(`with_structured_output(..., method="function_calling")`) and the ReAct
tool-node rely on exactly this OpenAI-compatible tool-calling mechanism, and
it works against the local Ollama. The Rust core can therefore drive the model
with plain `POST /v1/chat/completions` (streaming + tools) instead of needing a
LangChain/LangGraph port at all.

## 3. Inventory of the current app = the parity target

### 3.1 Agent core (`src/instar_wiki_agent/agent.py`)

1. **Model** — `ChatOpenAI` against Ollama: `model="qwen3.8:latest"`,
   `temperature=0.6`, `top_p=0.95`, `base_url="http://localhost:11434/v1"`,
   dummy key `"ollama"`. (Hard-coded; the Rust port keeps the same values as
   constants.)
2. **Evaluator node** (runs exactly once first) — structured output
   (`model_schema`: `language` as the single source of truth; the model's
   own `wiki_base`/`wiki_api` fields are deliberately *derived* from the
   language decision, not taken from the model) → German ⇒
   `https://wiki.instar.com/de` +
   `https://search.instar.wiki/wiki_de/_search`, else the `en` variants.
3. **Agent node** — one model call per turn, tools **bound per invocation**
   (the search tool is rebuilt with the language-specific endpoints), message
   list = fresh `SystemMessage` (base prompt + "Always answer in
   {German|English}") + accumulated messages. Call is *streamed*; chunks are
   folded back into one clean `AIMessage` for state.
4. **Tool node** — executes each `tool_call` from the last AIMessage, appends
   one `ToolMessage` per call echoing `tool_call_id`. Failures do **not**
   crash the loop: they are returned to the model as the strings
   `"Tool not found: {name}"` / `"Tool call failed: {exc}"`.
5. **Routing** — `tools` if the last AIMessage has `tool_calls`, else `END`;
   `tool_node` always loops back to the agent. No checkpointing, no
   interrupts, no persistence, no parallel fan-out. **The graph machinery we
   actually consume is: 3 node calls, 1 conditional edge, message
   accumulation, and node-tagged message streaming.**
6. **Tools**
   - `search_instar_wiki(query, limit)` — `GET {wiki_api}?q={url-encoded query}`
     → top `limit` hits as a JSON array of
     `{title, score (rounded to 3), description (≤700 chars), url =
     wiki_base + sublink1 (`null` when absent)}`;
     `"No wiki pages found for: {query}"`;
     `"Search failed: {exc}"`.
   - `scrape_wiki_page(url)` — refuses URLs not starting with
     `https://wiki.instar.com/`
     (`"Refused: this tool only allows scraping pages from https://wiki.instar.com/"`);
     extracts visible text *skipping* `script, style, noscript, svg, head,
     template`; collapses ≥2 whitespace to one space;
     truncates at 5000 chars + `"... [truncated]"`;
     `"Scrape failed: {exc}"`.
   - Both share an HTTP helper (User-Agent `Mozilla/5.0 (INSTAR-Intro/0.5)`,
     20 s timeout, lossy UTF-8 decode).
7. **Public API / event protocol** — `stream_query(q)` / `run_query(q)`
   yielding `("status", "thinking"|"search")` → `("token", text)*` →
   `("done", full_text)` or `("error", text)`. Only **agent-node** tokens are
   surfaced; the evaluator call is invisible. A chunk that *looks like a tool
   call* (has `tool_calls`/`tool_call_chunks` and no text) emits
   `("status", "search")` instead of text.

### 3.2 UI (`main.py` + `.streamlit/config.toml`)

- Dark theme: `backgroundColor #212121`, `secondaryBackgroundColor #2b2b2b`,
  `textColor #ececec`, `primaryColor #10a37f`, sans-serif.
- Centered layout, title `INSTAR Wiki` (videocam icon) + localized subtitle.
- Header row: EN/DE **interface** toggle (segmented control) + **New chat**
  button + a one-line note that the toggle only affects menu language — the
  *answer* language is decided by the evaluator from the question.
- Chat history as native bubbles (native avatars) from a session-state list.
- When the thread is **empty**, suggestion pills (3 localized prompts) offer
  alternatives and one click becomes the prompt.
- Composer is disabled while a reply is streaming (`submit_mode="disable"`).
- Reply lifecycle: compact **status cue shimmers** through "Thinking" →
  "Searching the wiki"; on the first token it collapses to "Thought"
  (complete) and the answer **streams in token-by-token** above the composer;
  error → status shows "Something went wrong: …" (error state); zero tokens →
  "The agent returned no answer." A failed turn must **not** create an
  assistant message.
- Material Symbols icons; no hand-rolled HTML/CSS.

### 3.3 Tests to replicate

- `tests/test_main.py` (4 scenarios, mocked agent, no network): empty state
  renders; a turn streams and reassembles every token; the error path does not
  fabricate an answer; New chat clears history.
- `tests/e2e_live.py` (real Ollama + network): asserts the event protocol
  `status* → token+ → done` and a non-empty answer for a default MQTT-broker
  question.
- `tests/test_camera.py` (fake camera + scripted LLM, no network except one
  optional live read): parsers, `validate_changes` rejections, `_build_write`
  full-field merges, device guard rails (no embedded creds/paths, bad CGI
  path, empty-200-body), the propose tool, the approval node, the actor node,
  and the full graph flows — **zero writes pre-approval, exactly one merged
  full-field write post-approval, verified read-back; reject/wrong-id → zero
  writes.** These invariants are the safety contract the Rust port must keep.

## 4. Target architecture

### 4.1 Crate / project layout (built on the existing boilerplate)

The boilerplate (`src/instar-wiki-agent-rust/`) is a standard Tauri 2 app:
Vite + React 19 + TS shell, `tauri = "2"`, `tauri-plugin-opener`,
`serde`/`serde_json`, a tuned release profile. We extend it in place (a
sibling workspace member or a plain `src-tauri` + `core/` folder are both
fine — **decision**, default: plain folders, no workspace):

```
src/instar-wiki-agent-rust/
├── … (existing: index.html, src/, vite.config.ts, package.json)
├── src/                      React UI (replaces the greet sample)
│   ├── App.tsx               root: theme, i18n, state
│   ├── components/           Header, ChatThread, MessageBubble, StatusCue,
│   │                         Composer, SuggestionPills
│   ├── i18n.ts               STRINGS en/de (copied from main.py)
│   ├── agent.ts              TS client: invoke() + event types (AgentEvent)
│   ├── theme.css             dark theme tokens from .streamlit/config.toml
│   └── App.css
├── src-tauri/
│   ├── Cargo.toml            + reqwest, tokio, sse/eventsource, html parsing,
│   │                         thiserror, (dev: wiremock)
│   ├── src/
│   │   ├── main.rs / lib.rs  tauri::Builder + invoke_handler (greet removed)
│   │   ├── core/             ★ agent core, Tauri-free (pure Rust crate-ish modules)
│   │   │   ├── llm.rs        Ollama OpenAI-compatible client: completions,
│   │   │   │                 SSE streaming, tool schemas (tokio + reqwest)
│   │   │   ├── agent.rs      graph: evaluator / agent-step / tool-step / loop,
│   │   │   │                 state, message aggregation (port of agent.py)
│   │   │   ├── tools.rs      search_instar_wiki + scrape_wiki_page (ported,
│   │   │   │                 incl. exact error strings & URL whitelist)
│   │   │   ├── events.rs     AgentEvent enum ({status|token|done|error}) —
│   │   │   │                 the contract the UI consumes
│   │   │   └── config.rs     model, base_url, temperature, top_p, endpoints
│   │   └── commands.rs       #[tauri::command] thin wrappers: stream_ask()
│   │                         pushing AgentEvent via tauri Channel; abort
│   │                         handling via tokio AbortHandle
│   ├── capabilities/default.json   (keep core:default + opener:default)
│   └── tauri.conf.json             (product name, bundler targets: keep)
```

Key design rules:

1. **The `core/` modules never import `tauri`** — that lets the agent engine
   be unit-tested with a mock LLM server (like `test_main.py`) and keeps the
   Tauri layer a ~100-line shell.
2. **All outbound HTTP happens in Rust** (Ollama, Elasticsearch, wiki
   scraping). The React shell never touches the network → no CSP/network
   permissions needed, and the `csp: null` in the boilerplate stays fine.
3. **Streaming over a Tauri v2 `Channel`**: `stream_ask(query, Channel)`.
   Rust pushes `AgentEvent` (serde JSON: `{"type":"status","code":"thinking"}`,
   `{"type":"token","text":"…"}`, `{"type":"done","text":"…"}`,
   `{"type":"error","text":"…"}`) as it happens; JS consumes with `channel.onMessage(cb)`.
   (Alternative if you prefer: `emit`/`listen` — same effect, weaker typing.)
4. **`events.rs` mirrors the Python event protocol 1:1** — this keeps the UI
   port a mechanical translation of the `main.py` turn handler and makes
   A/B parity testing exact (same event sequence expectations as
   `e2e_live.py`).

### 4.2 What replaces what (component map)

| Python/Streamlit piece | Rust/Tauri replacement |
|---|---|
| `ChatOpenAI` + Ollama | `reqwest` → `POST /v1/chat/completions`, non-streaming (evaluator) & SSE streaming (agent). Verified working against local Ollama (see §2). |
| `with_structured_output(method="function_calling")` | plain tool call with `tool_choice: "required"` (exactly what the verified curl did) |
| LangGraph `StateGraph` + nodes + conditional edge | hand-rolled async ReAct loop in `core/agent.rs`: `evaluator → loop { agent-step; if tool_calls { tool-step } else break }` |
| `st.session_state.messages` | React state in `App.tsx` (session history; cleared by New chat) |
| `st.chat_message` / avatars | `MessageBubble` CSS (`user` / `assistant` classes) |
| `st.chat_input(submit_mode="disable")` | `Composer` — `<textarea>` + send button, both `disabled` while a run is active |
| `st.status` + `:shimmer[...]` | `StatusCue` component with CSS shimmer (or simple spinner) |
| `st.write_stream` | incremental `assistantMessage += event.text` as channel events arrive |
| `st.segmented_control` EN/DE | two-button segmented control (or `@headlessui`) switching `i18n` |
| `st.button` New chat | button calling `setMessages([])` |
| `st.pills` suggestions (empty thread only) | `SuggestionPills` rendered only when `messages.length === 0` |
| `.streamlit/config.toml` theme | `theme.css` custom properties: `#212121 / #2b2b2b / #ececec / #10a37f` |
| Material Symbols | `@font-face`/Google-fonts web font + `material-symbols` spans |
| `st.rerun` model | none needed — React is event-driven |

### 4.3 Behavior-parity details that must survive the port

- Evaluator decision is the **single source of truth** for answer language
  *and* wiki endpoints; the EN/DE toggle stays cosmetic-only.
- The search tool schema exposed to the model exposes only `query` + `limit`;
  endpoints are injected — do *not* leak endpoints into tool args.
- Tool errors are **returned to the model** as strings (loop continues);
  transport-level run errors surface as an `error` event and end the turn.
- Failed turns add **no** assistant message; the composer re-enables.
- Only agent-step text is shown; evaluator/structured-output chatter is
  invisible (trivial in Rust since the evaluator is a separate non-streamed
  call).
- Exact strings: `"No wiki pages found for: …"`, `"Search failed: …"`,
  `"Scrape failed: …"`, `"Refused: this tool only allows scraping pages from
  https://wiki.instar.com/"`, `"... [truncated]"` — keep them identical (they
  shape the model's behavior and appear in the prompt log).
- One run at a time (guard in `commands.rs` + Composer disabled).

## 5. Phased migration steps

Effort is a rough estimate for the *core* code (not polish).

### Phase 0 — Baseline & toolchain (✅ already verified, §2)
- [x] Toolchain present (Rust 1.98.1, Node 26.7.0, webkit2gtk-4.1, Ollama).
- [x] Boilerplate `cargo check` + `npm run build` green.
- [x] Ollama tool-calling verified with `qwen3.8:latest`.
- [ ] (optional, 5 min) run the Python app once (`uv run instar-wiki-agent`)
      and grab a few real Q/A transcripts for the A/B parity tests in Phase 6.

### Phase 1 — Design decisions & skeleton (½ day)
1. **Framework decision gate (do this first).** Evaluate the Rust agent
   crates named in `LangGraph-to-Rust-or-Go.md` (`langgraph`, `langchainrust`)
   against three hard requirements: (a) OpenAI-compatible endpoint + Ollama,
   (b) streaming completions with tool calls, (c) structured output via tool
   calls. If one comfortably covers them, use it for the loop; if not (likely,
   given how small our graph is), **hand-roll the ReAct loop in
   `core/agent.rs` (~300–400 lines) — this is the recommended default.** We
   do not use any LangGraph persistence, interrupts, or parallelism, so a
   graph framework buys little.
   *Exit criterion:* a written note (append to this file) choosing the path.
2. Pin the crate set in `Cargo.toml` (see §7).
3. Create the `core/` modules with empty types: `AgentEvent`, `AgentState`,
   `Message` (role, content, tool_calls, tool_call_id), `ToolCall`,
   `WikiEndpoints`, and the two tool signatures.
4. Define the TS-side `AgentEvent` type + `src/agent.ts` (invoke wrapper,
   event listener) — freeze the IPC contract.
   *Exit criterion:* `cargo check` green with the skeleton; contract frozen.

### Phase 2 — Rust core: LLM client (½–1 day)
5. `core/llm.rs`: `reqwest` JSON round-trip (non-streaming) — used by the
   evaluator; then SSE streaming of `chat/completions` (parse `data:` lines,
   handle `[DONE]`, accumulate `choices[0].delta` incl. `tool_calls` chunks).
6. Unit tests against a mock server (dev-dep `wiremock` or a tiny in-test
   hyper listener): stream reassembly, multi-chunk tool_call args, error
   JSON, connection-refused.
   *Exit criterion:* client passes unit tests; `cargo test --lib green`.

### Phase 3 — Rust core: agent engine + tools (1–2 days)
7. Port `evaluator_node` → `run_evaluator(query) -> (language, endpoints)`
   using the `set_language` tool + `tool_choice: "required"` (exact prompt,
   enum values, and the *derived-endpoints* rule from §4.3).
   Leniency parity: the Python reference also accepts a bare `de`/`en` text
   answer (the local model drops the mandatory tool call — see README); the
   Rust side keeps `tool_choice: "required"` plus the 3-attempt retry.
8. Port `agent_node` → one streamed call with the per-invocation tool schemas
   (search tool args = only `query`, `limit`; same docstrings as tool
   descriptions), fresh system prompt per call ("Always answer in …").
9. Port `tool_node` → dispatch, `ToolMessage` with `tool_call_id`, exact
   error strings for not-found/failure; loop-back logic = the conditional
   edge in `route_after_agent`.
10. Port `tools.rs`: Elasticsearch `GET ...?q=`, hit mapping (title/score
    r3/description ≤ 700/url or null), `No wiki pages found`; scraper with
    URL whitelist + skip-tag list + whitespace collapse + 5000 truncation.
    (HTML parsing: `scraper`+`html5ever` or `kuchikiki` — pick in Phase 1.)
11. `events.rs` + `run_query(stream)`: implement `run_stream(query, sender)`
    producing exactly the Python event sequence (`thinking` → `search`* →
    `token`* → `done` | `error`), including the "looks like a tool decision"
    rule that converts tool-decision chunks to `("status","search")`.
12. Unit tests: mock-LLM scenarios covering (a) answer in 1 step,
    (b) search → answer, (c) search → scrape → answer, (d) tool error keeps
    the loop alive, (e) no answer text → `done("")` → UI "no answer",
    (f) transport failure → `error`.
    *Exit criterion:* core test suite green; a small CLI example (or a test
    binary) that runs one real Ollama query end-to-end and prints the events.

### Phase 4 — Tauri wiring (½ day)
13. `commands.rs`: `#[tauri::command] stream_ask(query: String, channel:
    Channel<AgentEvent>) -> Result<String, AgentError>` — spawn the core
    streaming run, guard against concurrent runs (per-window `Mutex<Option<AbortHandle>>`),
    map transport errors to structured `AgentError`s.
14. Replace `greet`, register the command in `lib.rs`; keep
    `tauri-plugin-opener` and add a `open_url` command (or call the opener
    plugin directly from React) so cited wiki URLs open in the system browser
    — **not** inside the webview.
15. Verify: `npm run tauri dev` — the shell can send one query and print the
    raw events in the console (UI not yet built).
    *Exit criterion:* one live query round-trips shell → Rust → Ollama → shell
    with streamed text visible.

### Phase 5 — React UI port (1–2 days)
16. `theme.css` tokens + base layout (centered column, header, scrollable
    thread, pinned composer); drop the boilerplate sample CSS/markup.
17. Port `i18n.ts` (copy the full EN/DE `STRINGS` tables from `main.py` —
    they are the authoritative copy).
18. Components (order of work): `MessageBubble` → `StatusCue` (shimmer
    states: thinking → searching → thought/error/no-answer, matching the
    §4.3 lifecycle) → `Composer` (Enter submits, Shift+Enter newline,
    disabled while active) → `SuggestionPills` (empty thread only, click →
    submit) → `Header` (title, subtitle, EN/DE segmented toggle,
    New-chat, language note).
19. `App.tsx`: state `messages[]`, `active` flag, `lang`; wire
    `runAsk(q)` to `src/agent.ts`; append user bubble, stream tokens into the
    growing assistant bubble, then persist it; on error → StatusCue error
    state, no assistant message; New chat clears.
20. Icons: Material Symbols web font; `title/subtitle/button` text identical
    to the Streamlit app.
    *Exit criterion:* pixel-close dark UI, all six behaviors of §3.2 working
    manually against live Ollama.

### Phase 6 — Parity tests (1 day)
21. **Rust core tests** (already landed in Phase 3) — extend with an
    integration test that drives `run_stream` against a scripted mock LLM and
    asserts the *exact* event sequence for a multi-step conversation.
22. **React component tests** (Vitest + React Testing Library — dev-deps
    `vitest`, `@testing-library/react`, `jsdom`): mirror the four
    `test_main.py` scenarios 1:1 (empty state; turn streams and reassembles;
    error path adds no assistant message; New chat clears) with a fake
    `agent.ts` transport.
23. **A/B parity run**: script that runs N fixed questions through
    `agent.py::stream_query` (Python, real Ollama) and `core::run_stream`
    (Rust, real Ollama), records status/tool/token/terminal events; compare
    structural equivalence (same tool names/args, same terminal, non-empty
    and language-matched answers). LLM outputs differ run-to-run, so compare
    *structure*, not text. (Port `e2e_live.py` assertions — they are the spec.)
    *Exit criterion:* green suites + one A/B transcript saved under `tests/`
    (or docs/) for the record.

### Phase 7 — Packaging & release (½ day)
24. `tauri build` (release profile is already tuned); verify bundles for the
    targets you ship (`"all"` currently — realistically: Linux `.deb`/
    `.AppImage` + Windows). Rename: `productName` + `identifier` + icons are
    already generic Tauri assets — swap for INSTAR branding.
25. Smoke the packaged binary on a clean user account (Ollama running) — the
    app must show a readable error when Ollama is down, not crash.
26. Update the top-level `README.md`: add the Rust app as the primary
    deliverable (build/run/test), demote the Python app to "reference &
    parity harness". Decide: keep Python tree (recommended) or archive it.
    *Exit criterion:* installable package + README.

### Phase 8 — Camera settings & approval gate

> **Execution protocol (2026-10-30):** the phase runs as discrete, individually
> committed steps. Each step closes only when, in order: all suites green →
> this file marks the step ✅ with its exit evidence →
> `rust_migration_report.md` appends the step (issues + time taken) → commit.
> One step per context window; whatever is half-finished is documented here,
> so the next session resumes from a file, not from memory.

#### Step 1 — Core camera port (registry + device I/O + config) ✅ DONE 2026-10-30

- The 20-command registry ported 1:1 from `src/instar_wiki_agent/commands.py`
  into `core/commands.rs` (the plan originally said "22"; both reference
  registries actually contain **20** — caught on inventory, 2026-10-30; plan
  corrected, and the Rust test
  `registry_contains_all_21_commands_in_python_order` renamed to `…_20_…` —
  its body always asserted the 20 ids, only the name was stale): field-spec kinds (toggle / int-range / choice / hex / polygon /
  96-slot schedule), `validate_key`, `validate_changes` (incl. the
  bool-is-not-an-int, flat-carries-a-key and duplicate-key rejections),
  `command_reference()` and `format_change_lines()`. The registry is the
  single source of truth for what may be written; the exact
  rejection-message suite from `tests/test_camera.py` (12 parametrized
  rejections + happy paths) is mirrored in the Rust unit tests.
- `core/camera.rs`: `parse_flat` / `parse_group` (line-based parsers for
  `field="v";` and `field[1]="v";` / `field['snap']="v";`, ignoring `cmd` /
  `response` lines); `device_request` (`reqwest` + `.basic_auth`, per-request
  timeout, CGI-path validation `^/param\.cgi$`, plus the
  **empty-200-body guard** — unauthenticated cameras answer `200` with an
  empty body → hard error, never parsed as "empty state");
  `current_state` / `read_command` (read-only GETs); `build_write` (merged
  full-field write: current state + overrides, per-key for group commands,
  no partial writes); `execute_plan` (revalidate → read current state → one
  merged write per change → read-back → per-key verification report
  `ok`, `results[]`, `verification[cmd/key].verified`).
- `core/config.rs`: `dotenvy` load (`dotenv_load` in `run()`) before building
  the typed `Settings` — same env keys as Python
  (`INSTAR_DEVICE_URL/USERNAME/PASSWORD`, `INSTAR_WIKI_BASE_EN/DE`,
  `INSTAR_SEARCH_EN/DE`, `LLM_MODEL/LLM_BASE_URL[, LLM_API_KEY]`), same
  validation rules, same defaults (`max_plan_age_seconds = 600`,
  `max_response_length = 10000`). At config time: path/queries/credentials
  embedded in the device base URL are rejected. The device section is
  **optional**: a missing `INSTAR_DEVICE_URL` produces an unconfigured device
  — never a config error — and the app starts camera-less. `.env.example`
  carries the camera keys (shipped with the Python commits `907b1f9` /
  `822b0a7`; verified, not redone). The typed `Settings` also already carries
  the Phase-9 `codebase` section (`CODE_COLLECTION`, `CODE_DB_DIR`,
  `CODE_ASSETS_DIR`, `CODE_EMBEDDING_MODEL`).
- Evaluator parity hardening (was riding along in the same uncommitted WIP,
  documented here as its own part): text fallback `language_from_text`
  (parity with the Python `_language_from_text`), a dedicated
  `EVALUATOR_TEMPERATURE = 0.0` for the classification call, joining Ollama's
  `content`-as-array replies (parity `_content_to_text`), and after
  `EVALUATOR_MAX_ATTEMPTS` the **exact Python `RuntimeError` message** is
  surfaced (the previous silent-English fallback — a deviation recorded in
  Phase 0 issue 1 — is gone; Python now errors here too, so behaviour is
  parity).
- New dependencies (`Cargo.toml`): `uuid v1` (`v4` feature — plan_id is 12-hex
  like Python's `uuid.uuid4().hex[:12]`), `regex 1` (validation patterns),
  `dotenvy 0.15`.

*Exit criteria (met 2026-10-30):* `cargo test` 80/80 green (34 camera /
config / validator tests mirror `tests/test_camera.py`); `npm test` 5/5;
`npm run build` clean; plan + report updated; committed (two commits: code,
then step documentation).
Known state: `execute_plan` / `validate_changes` are unit-tested but
**unreachable from the running app** — the LLM has no camera tools yet.
Deliberate: that wiring is Steps 2–5.

#### Step 2 — Read-only `investigate_device` tool ✅ DONE 2026-10-30

- `Agent` gains `pub settings: config::Settings` + a `with_settings(llm,
  settings)` builder; `Agent::new(llm)` is source-compatible (camera-less
  `Settings::default()`). The Tauri `stream_ask` loads `Settings::load()`
  **per call** (before the slot is claimed — a broken `.env` fails with a new
  `AgentError::Config` carrying Python's verbatim `get_settings()` message,
  never shows up as "busy") and builds the agent via `with_settings`.
- `investigate_device(command_id)` in `core/agent.rs` — the exact Python
  order: unknown id **first** (listing the 20 sorted ids), then unconfigured
  camera (`NO_CAMERA_MESSAGE`), then `camera::current_state` read. Group
  entries are `{"key": k, **fields}` with Python's `sorted()` key order
  (non-numeric keys first alphabetical, then digits as **ascending
  integers** — an area "2" sorts before "10", which a lexicographic sort
  gets backwards — pinned by a dedicated test). Success payload is
  **char-sliced** to `settings.max_response_length` (parity with
  `json.dumps(payload, ensure_ascii=False)[:n]`).
- `run_tool` dispatch branch added; missing `command_id` argument →
  `"Tool call failed: missing 'command_id' argument"`.
  `investigate_device_schema()` exposes `command_id` only — the device URL
  and credentials never leak into a model-visible tool argument (§4.3, same
  rule as the search endpoints).
- The tool list is now 3 (`search_instar_wiki`, `scrape_wiki_page`,
  `investigate_device`); the one existing test that pinned the old two-name
  list is updated to pin three.
- **System prompt is now byte-exact with Python's `_system_prompt` up to
  the Phase-9 codebase segment.** The Rust `system_prompt` was reworked to
  `BASE + " Always answer in {language}.\n" + CAMERA_SYSTEM_RULES + "\n" +
  command_reference()`. Two bugs found and fixed here:
  1. `BASE_SYSTEM_PROMPT` was missing the phrase *"and helps configure the
     user's own INSTAR camera"* that Python added in the same wave as the
     camera rules (a word-drop from the Phase-5 base-prompt port, before the
     camera feature existed). Verified byte-exact after fixing.
  2. `CAMERA_SYSTEM_RULES` is a **verbatim** port (rules 1–8 plus the
     `ALLOWED COMMANDS` header) — it is part of the model contract, rules
     5–7 being the write-gate in prose.
  The `CODEBASE_RULES` segment (Python's tail) is deliberately **not** in
  the Rust prompt yet — it names tools the engine does not dispatch. Adding
  it before Phase-9 Step 2 would point the model at a tool the loop can't
  call; it arrives together with its tools.
- Three **golden-string tests** pin the prose against the Python source so
  this class of regression can never go quiet again:
  - `base_system_prompt_is_verbatim_python`
  - `camera_system_rules_are_verbatim_python`
  - `system_prompt_orders_base_language_rules_and_registry` (assembly order,
    the DE-vs-EN "only the language line differs" guarantee, and that the
    command reference closes the prompt). The registry (command lines) is
    already pinned line-by-line in `commands.rs`.

*Exit criteria (met 2026-10-30):* the branch + schema + 6 new tool tests
green; the EN shared prompt segment (up to the codebase rules) is
**byte-exact** with Python's `_system_prompt` and DE differs only in the
language line (verified end-to-end, 8019-char shared segment); `cargo test`
**89/89** (86 prior + 3 golden/structural); `npm test` **5/5**;
`npm run build` clean; Python parity trio `test_camera.py` /
`test_codebase.py` / `test_evaluator.py` **93 passed / 1 skipped**. Golden
pins committed; the throwaway `examples/prompt_dump.rs` parity probe deleted.

Known state: `investigate_device` is callable from the model and reads; it
has **no write path**, so it physically cannot mutate the camera. The
propose/approval/actor path is Steps 3–5.

#### Step 3 — `propose_device_changes` + approval pause ✅

`core/agent.rs`: the second camera branch —
`propose_device_changes(changes_json)`: JSON-string array in; invalid JSON →
`"changes_json is not valid JSON: …"` (never a crash); then parse →
`validate_changes` (rejections stay model-visible errors — loop continues) →
build `{plan_id, changes, created_at}` (`plan_id` = 12-hex uuid); **never
writes**. When a valid plan is produced the loop **pauses**: a per-thread
in-memory parking store holds the pending plan + run state, and the run
terminates with the new typed event
`AgentEvent::Approval { plan_id, changes, expires_in_seconds }` (added to
`events.rs`; it is terminal for the turn, exactly like `done`). The TS
`agent.ts` event type is extended in the same step so the wire contract
stays 1:1.

*Exit criteria:* invalid-JSON / invalid-changes / awaiting-and-stored tests
green (mirror the three propose tests in `test_camera.py`) → plan + report
updated → commit.

Done 2026-10-30. Delivered:
- `core/approvals.rs` (new): process-global parking store (`park`/`take`/
  `peek`) + `pending_from_tool_output` (the `tool_node` capture shape-check)
  + 2 unit tests. Test concurrency note: tests must NOT call
  `clear_for_tests()` mid-suite (parallel threads share the store) —
  unique plan ids keep tests apart.
- `core/events.rs`: `AgentEvent::Approval { plan_id, changes,
  expires_in_seconds }` — terminal, `carries_text()` false, wire-shape test
  pins the exact JSON (frozen contract: `type`/`plan_id`/`changes`/
  `expires_in_seconds`; Python's extra `type`/`message` fields dropped by
  design — the panel localizes in Step 5).
- `core/agent.rs`: `AgentState.pending_plan` (parity: LangGraph state key);
  `propose_device_changes` with the exact Python check order (no camera → `NO_CAMERA_MESSAGE`
  → invalid JSON → `validate_changes` → success); `run_tool` now `&mut`
  with the `propose_device_changes` branch (missing arg →
  `missing 'changes_json' argument`; capture into `pending_plan` via the
  same defensive shape-check); `run_stream` parks a captured plan and ends
  the turn with `Approval` (expires = `settings.max_plan_age_seconds`)
  instead of `Done`; `propose_device_changes_schema()` (description = the
  Python docstring near-verbatim) added to the 4-tool vec.
- `src/agent.ts`: `approval` variant added to `AgentEvent`.
- Tests added (7): `park_and_take_roundtrip_is_removal`,
  `capture_requires_the_exact_awaiting_shape` (approvals.rs); and in
  agent.rs `propose_rejects_invalid_plan_and_writes_nothing` (parity:
  `sensitivity` error, no plan), `propose_returns_awaiting_approval_with_a_validated_plan`
  (12-hex id, normalized `key:"1"`, `created_at` ≈ now, verbatim freeze
  message, nothing parked at tool level), `propose_rejects_malformed_json`,
  `propose_without_camera_is_unconfigured_not_a_crash`, and E2E
  `run_stream_pauses_for_approval_instead_of_completing` (scripted
  evaluator → propose call → narration): asserts
  `thinking` → `search` → token(s) → terminal `Approval`, park
  `take()`-able then gone, zero camera traffic, no `Done`/`Error`.
- Two stale tool-name assertions updated to the 4-tool list.

Exit evidence (2026-10-30, HKT): cargo test 96/96; npm test 5/5 +
`npm run build` clean; Python parity trio 93 passed / 1 skipped.

#### Step 4 — `resolve_approval` IPC + server-side gates ✅

`commands.rs` (Tauri IPC): `resolve_approval(thread_id, decision, plan_id)`
— **the only entry point that reaches `execute_plan`** (the write path is
unreachable from the LLM). Server-side checks, identical to the Python
approval node + actor node: decision must be `approve`/`reject`; `plan_id`
must match the parked plan exactly; the plan must be unexpired
(`max_plan_age_seconds = 600`); a plan is consumed on its first decision
(no re-execution). Rejected / expired / wrong-id decisions produce a
structured failure, fed back into the agent as a ground-truth message
(`"Device execution result (ground truth…": <json>` shape), and the loop
continues to a final answer. Approve → `execute_plan` (the merged full-field
write) → verification report into the final answer.

*Exit criteria:* actor-cluster mirror tests green (no-plan / id-mismatch /
rejected / expired / executes-and-consumes / failed-report), with the
zero-writes invariants holding at engine level → plan + report updated →
commit.

Done 2026-10-31. Delivered:
- `core/approvals.rs`: `ParkedPlan { plan, state }` (the parked run = plan
  + its `AgentState`, so a resume continues EXACTLY the paused turn —
  parity: `resume_query` continuing the LangGraph checkpoint);
  `resolve(decision, plan_id, settings)` gate cluster in the Python order
  (identity → expiry → decision; **expiry wins over `reject`**; a decision
  for a foreign id still CONSUMES the parked slot — parity:
  `test_approval_node_rejects_a_decision_for_a_different_plan` asserts
  `pending_plan is None`; invalid decision → `InvalidDecision`, plan left
  parked); `Resolution::Final { status, report, state }` with the report
  present ONLY on the approved path — an execution failure is a report
  (`ok:false`), never a `Err`. `clear()` (renamed from `clear_for_tests`,
  now a production fn used by `resolve()`'s foreign-id branch) + a
  `#[cfg(test)]` `test_lock()` (`tokio::sync::Mutex`): the foreign branch
  wipes the process-global store, so every test that parks/takes/
  resolves holds the guard for its whole body (a std `MutexGuard` is
  `!Send` and would break `#[tokio::test]`). 7 new `resolve_*` tests.
- `core/events.rs`: `StatusKind::Executing` / `StatusKind::Rejecting` +
  wire doc (`"executing"` / `"rejecting"` — `resume_query`'s cues).
- `core/agent.rs`: `run_stream` split into the LLM loop +
  `finish_turn(state, sink)` (loop + approval-pause), shared by a fresh
  turn and a resumed one — `finish_turn` is what the shell calls after a
  decision, no re-evaluation. 1 new E2E:
  `resume_flow_approves_executes_once_and_narrates_the_result` —
  stateful camera (AtomicBool write gate), 4-mock LLM script served in
  wiremock registration order (`up_to_n_times(1)` per turn), the full
  flow: `run_stream` → terminal `Approval` (changes carry `key: null`
  for flat commands) → core `resolve("approve")` → report
  `ok:true` / `results` / `verification got==expected` → the test
  mirrors the shell's ground-truth user push (the exact Python
  `_finish_actor` prefix) → `finish_turn` →
  `[Token, Done("Applied: motion detection is now enabled.")]` →
  **exactly one `setodattr` write** → a second decision is `rejected`
  with no state, still one write.
- `commands.rs`: `resolve_approval(plan_id, decision, channel)` Tauri
  command (shares the `RunGuard` slot with `stream_ask` — one run at a
  time: a parked run AND its resume) + `resolve_approval_run`:
  `InvalidDecision` → the exact `resume_query` text; `state: None` → a
  structured "no plan" error event; else `Status(Executing|Rejecting)`
  → the ground-truth user push (approved path only) → `finish_turn` on
  `LlmClient::default()`, the same event protocol as a turn
  (`token*` → `done`; or `approval` again if the model re-proposes).
- `lib.rs`: handler registered.
- TS surface: `agent.ts` `AGENT_STATUS` = 4 codes + `resolveApproval`
  (invoke with a channel, same shape as `streamAsk`);
  `StatusCue.tsx` `CueTone` + `TONE_ICON` (+ active class) extended with
  `executing` (`"sync"` icon) / `rejecting` (`"block"`) — provisional
  wording; the panel owns the wording in Step 5; `i18n.ts` EN/DE
  `executing` / `rejecting`; `App.tsx` status branch maps all four codes.

Exit evidence (2026-10-31, HKT): cargo test 104/104; npm test 5/5 +
`npm run build` clean; Python parity trio (`test_camera.py` /
`test_codebase.py` / `test_evaluator.py`) 93 passed / 1 skipped. Note:
the two shell-level error texts (`decision must be 'approve' or
'reject'`, `No plan with id '…' …`) are self-worded — the exit criteria
pin the ENGINE-level invariants (gate order, single execution, zero
writes on every non-approved path), which the 7 `resolve_*` tests + the
E2E hold.

#### Step 5 — `ApprovalPanel` UI (EN/DE) + composer lock ✅

`ApprovalPanel` React component: plan rows (via `format_change_lines`), the
"nothing written yet" hint, expiry caption, Approve (thumbs-up, primary) /
Reject (thumbs-down, secondary) buttons disabled while a resume is in flight;
EN/DE strings copied verbatim from `main.py` (`approval_title`,
`approval_hint`, `approval_ready`, `approve`, `reject`, `executing`,
`rejecting`, `expires`). Rendered when the `Approval` event arrives **and**
on re-render while the thread still holds a pending plan (the equivalent of
the Streamlit panel surviving reloads). Composer stays disabled until the
decision is made.

*Exit criteria:* `npm test` scenarios green (panel appears, approve path,
reject path, new-chat clear) → plan + report updated → commit.

Done 2026-10-31. Delivered:
- `i18n.ts`: the 8 panel strings verbatim from `main.py`'s EN/DE tables
  (101–108 / 139–146): `approval_title`, `approval_hint`, `approval_ready`,
  `approve`, `reject`, `expires` (with the `{seconds}` placeholder) — and
  the Step 4 provisional short labels `executing`/`rejecting` swapped to
  the verbatim full sentences ("Applying the approved changes..." /
  "Cancelling the plan. No changes will be made."; DE likewise). In Python
  the same two strings serve DOUBLE duty: the resume status cue
  (`main.py:331`, `t.get(payload, payload)`) and the post-decision panel
  caption (`main.py:230`) — Step 5 keeps that one-string-two-roles design.
- `approvalFormat.ts`: `formatChangeLines`, a verbatim port of
  `commands.py::format_change_lines` — `- {id}/{key_field}={key}: k=v, …`
  (fields via `Object.keys(params).sort()`, exactly Python's
  `sorted(params.items())`), `- {id}: (no fields)`, non-dict →
  `- {pyRepr}`. Registry knowledge = `GROUP_KEY_FIELD`: the 5 `key_group`
  commands from `core/commands.rs` (itself ordered like `commands.py::COMMANDS`):
  `sdaction`/`ftpaction`→`type`, `coverattr`/`mdattr`→`area`,
  `scheduleex`→`ename`.
- `components/ApprovalPanel.tsx`: the React port of
  `main.py::_render_approval_panel`, 1:1 in structure and copy — title
  (bold) → hint caption → `<pre>` of the plan rows → `expires` caption with
  seconds filled → two buttons (thumbs_up/thumbs_down, already in the
  loaded Material Symbols set) → the post-decision executing/rejecting
  caption. Buttons freeze the moment a decision is set (`disabled`), so a
  plan can be decided at most once per render.
- `components/StatusCue.tsx`: `CueTone`/`TONE_ICON` + `approval`
  (`task_alt` icon, steady `cue--done` styling — Streamlit's
  `approval_ready` complete state; not shimmering, awaiting a decision).
- `App.tsx`: the `Turn` model split into `assistant` (pre-pause narration)
  + `resume` (post-decision narration) + `approval? { plan, decision }`;
  `runAsk` now handles the terminal `approval` event (park the plan,
  `approval_ready` cue, release `active`, keep the composer locked);
  `hasPendingPlan(turns)` locks the composer AND blocks new questions until
  a decision is made; `decideTurn(idx, decision)` freezes the buttons first
  (double-submit impossible), calls `resolveApproval(plan_id, decision)`,
  streams the resume into `turn.resume`, parks a fresh `decision: null`
  plan if the model re-proposes, and turns an `error` into the error cue.
  Render order mirrors Python: proposal narration → panel → (decided)
  caption → resume narration as a separate assistant message.
- `theme.css`: the `.approval*` section — primary-accented panel border,
  muted captions, monospaced `<pre>` block, pill buttons (primary green /
  secondary outline), dimmed `:disabled`.
- `App.test.tsx`: the `./agent` mock factory now exports
  `resolveApproval`; 4 new scenarios — panel appears on the `approval`
  event (byte-exact rows for the group command `mdattr/area=1` + the flat
  `odattr`, `expires` filled with 600, both buttons enabled, composer
  LOCKED), approve path (`resolveApproval` called exactly once with the
  exact `plan_id`+`"approve"`, resume narration lands in its own bubble,
  both buttons frozen, executing caption shown, composer UNLOCKED, exactly
  3 bubbles), reject path (same invariants, `"reject"` + rejecting
  caption), new-chat clears a pending panel and unlocks the composer.
- `approvalFormat.test.ts`: 3 unit pins for the line shapes the App-level
  tests don't reach — `(no fields)`, missing-`command_id` `?` prefix,
  non-dict `- <repr>` defensive rendering.

Exit evidence (2026-10-31, HKT): npm test 12/12 (9 App incl. the 4 new
approval scenarios + 3 formatter pins); `npm run build` clean (tsc strict);
cargo test 104/104 (unchanged — frontend-only step); Python parity trio
(`test_camera.py`/`test_codebase.py`/`test_evaluator.py`) 93 passed /
1 skipped.

#### Step 6 — Invariant suite (wiremock camera + scripted LLM) + optional camera ✅

Mirrors `tests/test_camera.py::test_graph_*` end-to-end:

- **zero** `set*` requests hit the mock before a decision;
- exactly **one** merged full-field write after approve (exact param set
  asserted, e.g. `cmd=setmdattr, area=1, enable=1, rect=1, s=80, …`);
- read-back present and `verified: true`;
- reject / wrong `plan_id` / expired plan → zero writes + structured failure
  surfaced in the final message;
- flat command (`odattr`) flow through the same gate, key omitted in the
  write;
- empty-200-body → hard error; bad CGI path → config/build-time rejection.

Plus **optional camera** (parity with the Python change, 2026-10-24): with
the device section unset, both camera tools answer with the single
structured, non-crashing
error (`NO_CAMERA_MESSAGE`: `"No camera is configured. Set INSTAR_DEVICE_URL
…"`), the approval flow is unreachable (no proposal can ever be built), and
`execute_plan` keeps the same guard as a last line of defence (an approved
plan executed against an unconfigured camera reports a clean failure,
wrote nothing). Test: the unconfigured camera never emits a request to the
wiremock.

*Exit criteria:* wiremock suite green with the zero-writes-before /
single-write-after invariants → plan + report updated → commit.

Done 2026-10-31. Coverage audit against every bullet, then the two gaps
closed:
- **zero `set*` before a decision** — `run_stream_pauses_for_approval_…`
  (zero camera traffic at the pause) and now measured explicitly in the new
  `approve_flow_…` test right after turn 1.
- **exactly one merged full-field write after approve, exact param set** —
  `execute_plan_happy_path_writes_once_and_verifies` pins the exact 13-field
  `setmdattr` merge at engine level; the new **`approve_flow_group_plan_
  merges_the_full_field_set_and_verifies`** E2E mirrors
  `test_graph_approve_flow_writes_exactly_once_and_verifies` over the WHOLE
  flow: investigate → propose → pause → core `resolve("approve")` → report
  (`ok`/`mdattr/1`/`verified: true`, `got==expected`) → the shell's
  ground-truth push mirrored in the test → `finish_turn` →
  `[Token, Done]` → on the wire: exactly ONE write carrying the exact
  golden param set (percent-decoded), exactly **3 reads** (investigate +
  current-state + read-back — Python's read count), a second decision
  → `rejected`/no state, still one write.
- **read-back + `verified: true`** — both E2E flows assert the verification
  entry (`expected`/`got` byte-exact).
- **reject → zero writes + structured final message** — the new
  **`reject_flow_never_writes_and_narrates_the_decline`** E2E mirrors
  `test_graph_reject_flow_writes_nothing`: same group plan decided
  `reject` → `Final { status: "rejected", report: None, state: Some }` →
  the shell pushes ground truth on the approved path ONLY, so the model
  narrates the refusal straight from the conversation → `[Token, Done]` →
  on the wire: **zero `set*` requests in the entire flow**, exactly ONE
  read (the investigation — the actor never ran, Python parity), the plan
  CONSUMED (a second decision, any, finds nothing).
- **wrong `plan_id` / expired → zero writes + structured failure** — the
  engine pins from Step 4 (`resolve_refuses_a_decision_for_a_different_plan`
  = slot consumed; `resolve_marks_a_stale_plan_expired_even_when_approved`
  = expiry beats approve; `resolve_with_no_parked_plan_…`; the shell's
  structured `error` events for the two shell-visible cases).
- **flat `odattr` through the same gate, key omitted in write** — the
  Step 4 E2E (`resume_flow_approves_executes_once_…`, exact
  `{"cmd":"setodattr","enable":"1"}` + one write) plus
  `execute_plan_flat_writes_the_minimal_param_set`.
- **empty-200-body hard error / bad CGI path** — `device_request_
  tolerates_non_200_and_empty_body` (exact error strings) and
  `device_request_refuses_bad_cgi_paths`.
- **optional camera** — `read_command_unconfigured_…`, `investigate_
  unconfigured_…`, `propose_without_camera_…` (with "no camera traffic"
  asserted), `execute_plan_unconfigured_…` (clean failure, nothing written),
  all on the verbatim `NO_CAMERA_MESSAGE`; the approval flow is unreachable
  (a proposal can't be built) and `execute_plan` keeps its last-line guard.

2 new E2E tests; `parse_write_query` helper (percent-decoding the wire
query, the same unescape rules as `camera.rs`'s test helper).

Exit evidence (2026-10-31, HKT): cargo test 106/106 (104 baseline + 2 new
E2E), `cargo build` clean; npm test 12/12 + `npm run build` clean
(unchanged); Python parity trio 93 passed / 1 skipped (untouched spec).

#### Step 7 — Close: live check (camera permitting) + report + gate ✅

Live check against the real camera (same as the Python app): investigate →
propose → panel → approve → verified report; then reject a fresh plan →
camera state unchanged (read before/after). **If no camera is reachable from
this box (the Python `test_live_camera_read_only` auto-skips here), the
Step-6 wiremock suite is the exit criterion and the live check is recorded
as deferred with the reason — same treatment as the reference suite.**
Finish the Phase 8 sections of `rust_migration_report.md` (issues + time per
step), tick the Phase 8 lines of the acceptance checklist (§8), commit.

Done 2026-11-01. The camera **was** reachable, so the deferred path was not
taken — the live check ran in full against the real device (`192.168.2.224`):

- Confirmed the camera is live: a bare `socket.create_connection` probe
  succeeds, and the Python `test_live_camera_read_only` skip is a red
  herring — it skips because the test's own `os.environ.setdefault` defaults
  `INSTAR_DEVICE_URL` to `http://127.0.0.1:9` for bare-clone runs, so its
  probe targets the discard port, not the real camera. Rust `Settings::load`
  reads the real `.env` and connects fine.
- Added two manual (non-`cargo test`) examples in the Tauri crate:
  - `examples/live_camera.rs` — read-only GET of `odattr` + `mdattr`
    (the Rust twin of `test_live_camera_read_only`), prints the raw body.
  - `examples/live_camera_flow.rs` — the full approval flow against the
    real device: read BEFORE → park the reference area-1 plan
    (`enable=1`, a net-zero write on this camera) through the production
    `approvals::resolve` → `execute_plan` → verified report → read AFTER
    (state unchanged, net-zero verified) → park a FRESH plan →
    `resolve("reject")` (no report, nothing executed) → read AFTER
    (state unchanged, no write on the reject path). Exits non-zero with a
    distinct code per failure mode.
  - Live run output: approve report
    `{"ok": true, "results": [{"command": "mdattr/1", "applied": true}],
    "verification": {"mdattr/1": {"verified": true, "expected":
    {"enable": "1"}, "got": {"enable": "1"}}}, "executed_at": …}`, then
    "AFTER APPROVE: state unchanged (net-zero write verified)" and
    "AFTER REJECT: state unchanged (no write on the reject path)",
    `LIVE_FLOW_OK`.
  - First live run surfaced and confirmed a real parity gate: a plan with
    **no usable `created_at`** resolves `rejected` and is never executed —
    matching Python `approval_node`'s type-check (approvals.rs:172–175).
    The flow's payloads now carry `created_at` (as production's
    `propose_device_changes` always stamps one).
- Phase 8 acceptance lines ticked (§8): zero-`set*`-before / one-verified
  write-after, reject/wrong-id/expire-never-write, and `ApprovalPanel`
  localised + composer/buttons lock.

Exit evidence (2026-11-01, HKT): `cargo build --examples` clean;
`cargo test --lib` 106/106; `npm test` 12/12 + `npm run build` clean;
Python parity trio 93 passed / 1 skipped; live approval flow verified green
against the real camera. **Phase 8 complete.**

### Phase 9 — Codebase RAG tools (object-detection source search)

> Same execution protocol as Phase 8: step → green suites → plan → report →
> commit.

**Index format — ✅ DECIDED & SOLVED (Python side, 2026-10-25).** The
recommended static, versioned artifact (the original step-36 option (b)) is
implemented as `scripts/export_code_index.py` and **already generated**:
`db/object_detection/code_index.json` — `"format": "instar.codeindex"`,
`format_version: 1`, 621 chunks, 35 files, 1024-d vectors,
`qwen3-embedding:0.6b`, each chunk carrying its precomputed `enclosing`
span. The Rust app loads this artifact read-only — **no SQLite / HNSW /
Chroma in the Rust side**, no index-format risk; the original format spike
is closed by the Python-side decision. `scripts/build_code_db.py` stays
Python-only (it only runs when the source changes) and is deliberately **not**
ported. Two read-only tools, the same two-stage pattern as wiki
search → scrape: `search_codebase(query, limit)` (stage 1, vector
similarity — returns `{source, chunk_index, start_index, snippet}` per hit,
plus `ok`) and `get_code_context(source, chunk_index)` (stage 2, "slow but
complete" — the FULL enclosing function/class or a character-window
fallback, capped at 12k chars).

#### Step 1 — `core/codebase.rs` (load, embed, rank, context) ✅

- `search_code(query, limit)` — embeds the query via the Ollama embeddings
  endpoint (small addition to `LlmClient`; same server via `LLM_BASE_URL`,
  model `CODE_EMBEDDING_MODEL`), ranks the in-memory chunks by cosine —
  ~621 × 1024-f vectors ≈ 2.5 MB, hand-rolled dot product, **no `ndarray`** —
  and returns the same JSON shape as the Python tool: `{"ok": true,
  "results": [{source, chunk_index, start_index, snippet}]}`.
- `get_code_context(source, chunk_index)` — resolves the file (stored
  `absolute_path` first, then `CODE_ASSETS_DIR/source`), slices the
  precomputed `enclosing` span (`lines[start_line-1..end_line]`, same header
  format, 12k cap); a null span means the character window around
  `start_index` (port of `codebase._window_around` — plain arithmetic, no
  parser). **No AST port**: the spans come from the artifact, computed by
  the same `enclosing_span` code the Python runtime uses; non-Python files
  (Dockerfile, README) and syntax-error files land on the window path,
  exactly as in Python.
- Identical readable error strings as Python: `"Codebase index not found at
  {dir}. Build it with `python scripts/build_code_db.py` (needs Ollama…)"`,
  `"No chunk {i} found for '{src}'. Run search_codebase first…"`,
  `"Source file for '{src}' not found on disk (tried {a} and {b})…rebuild
  the index…"`, `"limit must be >= 1, got {k}"`.
- Config: keys + defaults already live in `Settings` (Phase 8 Step 1:
  `CODE_COLLECTION`, `CODE_DB_DIR`, `CODE_ASSETS_DIR`,
  `CODE_EMBEDDING_MODEL`, `CODE_EMBEDDING_BASE_URL` → falls back to
  `LLM_BASE_URL`). Missing index/model → the readable "not built" message
  instead of a crash; Ollama-down mid-call → the standard LLM-error UX from
  Phase 4.

*Exit criteria:* no-crash matrix green (index missing / file missing / no
chunk for the pair / embeddings endpoint down — each yields the matching
readable tool error, the turn still terminates with `error`, never a panic);
span-slice + window tests mirror `tests/test_codebase.py` — `enclosing_*`
and the `get_code_context` cluster ✓ → plan + report updated → commit.

Done 2026-11-02 (HKT).
- `LlmClient::embed(input) -> Result<Vec<f32>, LlmError>` added (llm.rs):
  `POST {base}/embeddings` with `{model, input}`, parses `data[0].embedding`,
  same `Unreachable`/`Api` error mapping as `complete` (a bad body or a
  connection refusal is a typed error, never a panic).
- `core/codebase.rs` (new, registered in `core/mod.rs`): `load_index` (reads
  `CODE_DB_DIR/code_index.json`, the static artifact — no Chroma/SQLite),
  `search_code` (k≥1 gate → embed → hand-rolled cosine over the parallel
  `chunks[]`/`vectors[]` → top-k `{source, chunk_index, start_index, snippet}`),
  and `get_code_context` (stored `enclosing` span sliced from the on-disk file,
  a null span → the ±800-char window, a null offset → the 12k module header,
  all capped at 12,000 chars with `# ... [truncated]`). Character (code point)
  slicing throughout, matching Python's `str` indexing. All four Python error
  strings reproduced exactly. No AST port, no `ndarray`.
- 10 new tests mirror `tests/test_codebase.py`: the no-crash matrix (limit<1,
  missing index, missing chunk, missing source file, embeddings endpoint down)
  plus the `enclosing`/window/offset-zero/offset-missing span cluster, and a
  wiremock-embedded cosine-ranking test confirming hit shape + ordering.

Exit evidence (2026-11-02, HKT): `cargo test --lib` 116/116 (was 106; +10
codebase); `cargo clippy --lib` clean for `codebase.rs` (pre-existing lints in
other files untouched); `cargo build --examples` clean; `npm test` 12/12 +
`npm run build` clean; Python parity trio 93 passed / 1 skipped.

#### Step 2 — Tool wiring + two-step turn + live A/B ✅

`core/agent.rs`: register `search_codebase(query, limit=5)` and
`get_code_context(source, chunk_index=0)` branches + the model-visible
schemas (arg names exactly as the Python tools). Scripted-LLM test: the
two-step turn (`search_codebase` → `get_code_context` with the same
`source` + `chunk_index`) runs in order and the final answer cites the file
name (prompt rule). Live A/B: the same question through
`agent.py::stream_query` (Python, real Ollama) and `core::run_stream` (Rust,
real Ollama — same local `qwen3-embedding:0.6b`, so top-k is comparable):
same top-k sources, and both deliver the same full function for the top
hit. Transcript saved under `tests/` for the record.

*Exit criteria:* suite green + A/B transcript saved → plan + report updated
→ commit.

Done 2026-11-02 (HKT).
- `core/agent.rs`: two dispatch arms (`search_codebase` → `query` + `limit`,
  default 5; `get_code_context` → `source` + `chunk_index`, default 0) and two
  Agent methods — `search_codebase` (async; error → compact `{"ok": false,
  "error": …}` via the new `tool_error` helper, no hits → `No code sections
  found for: {query}`, hits → pretty `{"ok": true, "results": […]}`) and
  `get_code_context` (sync; ok → the RAW context string, not JSON; error →
  compact `{"ok": false, …}`) — plus `search_codebase_schema()` /
  `get_code_context_schema()` with the exact Python argument names. The tool
  array is now the six Python-order tools; both tool-name asserts updated.
- Scripted-LLM turn test `run_loop_two_stage_codebase_search_then_context`:
  `search_codebase` → `get_code_context` (same `source` + `chunk_index`) → a
  final answer that cites `worker.py`. Asserts the six-message transcript, the
  stage-1 pretty JSON echoing `source` + `chunk_index`, the stage-2 raw
  full-function text (not JSON), and exactly one embeddings call.
- Live A/B (Ollama `qwen3-embedding:0.6b`, same local artifacts): Python reads
  Chroma, Rust reads `code_index.json`; both slice the same on-disk file via
  the same stored span. `tests/run_codebase_ab.sh` diffs the deterministic layer
  for the query *"how are object detection events queued and processed by the
  worker"* → **stage-1 top-k IDENTICAL** and **stage-2 top function IDENTICAL**
  (8343 bytes, `# Full block (ClassDef: EventDetector) in start_watchdog.py`).
  Both halves also record one full turn (`stream_query` / `run_stream`) into
  `tests/ab_codebase_transcript.md` (record-only, not asserted).

Exit evidence (2026-11-02, HKT): `cargo test --lib` 117/117 (was 116; +1
two-step turn test); `cargo clippy --lib` clean for new `agent.rs` code (the
3 pre-existing `if`-collapse lints untouched); `cargo build --examples` clean;
`npm test` 12/12 + `npm run build` clean; Python parity trio 93 passed / 1
skipped. Live A/B: `top-k` and `top-function` `diff` both empty (byte-identical
8343-byte top block) → `LIVE_AB_PARITY: PASS`.

#### Step 3 — Close: report + docs + gate ✅

Finish the Phase 9 sections of `rust_migration_report.md` (issues + time per
step), README (codebase tools; the `.env` codebase keys are already
documented), tick the Phase 9 lines of the acceptance checklist (§8),
commit.

Done 2026-11-02 (HKT). No code — the close step folds up the docs and re-runs
the gate.

- Phase 9 report sections complete: Step 1 (core port + 10 tests) and Step 2
  (tool wiring + two-step turn + live A/B) both closed above with green gate +
  issues + time; this closing step adds the Step 3 close entry.
- README: fixed the now-stale "camera + codebase not in the Rust engine yet"
  note — both layers are ported and verified (Phase 8 camera, Phase 9
  codebase). The codebase tools (`search_codebase` / `get_code_context`) and
  the `CODE_*` `.env` keys were already documented and are left as-is.
- Phase 9 acceptance lines ticked (§8): the two-stage tool wiring + arg/error
  parity, the no-crash matrix, and the live A/B top-k + top-block byte parity —
  added alongside the existing Phase 8 camera lines.

Exit evidence (2026-11-02, HKT): `cargo test --lib` 117/117; `npm test` 12/12
+ `npm run build` clean; Python parity trio 93 passed / 1 skipped; live A/B
`LIVE_AB_PARITY: PASS` (top-k + 8343-byte top function identical). All of
Phases 0–9 now ✅. **Phase 9 complete — the Rust migration plan is fully
executed.**

> **Phase 10 (bug closeout) ✅ 2026-11-02** — post-migration live-bug fixes.
> The camera write that "succeeded" but didn't land (root cause: the camera
> requires `cmd` to be the first query param; Rust's `BTreeMap` ordering
> broke it; the `response="301"` refusal body was mistaken for success on
> both stacks) and the offline icons (Material Symbols = Google webfont) —
> both fixed, both verified live, full detail in
> `rust_migration_report.md` §Phase 10.


## 6. Risks & open questions (defaults in bold)

1. **LangGraph crate vs hand-rolled loop.** The `langgraph`/`langchainrust`
   crates may not (yet) cover Ollama-compatible streaming + tool calls to our
   satisfaction; and our graph genuinely doesn't need a framework.
   **Default: hand-rolled ReAct loop; revisit only if Phase 1's spike shows a
   crate fits perfectly (spike = one morning, capped).**
2. **SSE/`tool_calls` chunk reassembly subtleties** (args arriving as JSON
   string fragments across deltas) — mitigated by Phase 2's mock-server
   tests with a canned multi-chunk recording of a real Ollama response
   (record one during Phase 3 step 12's live check).
3. **HTML-text fidelity vs Python's `html.parser`** — Rust's DOM crates are
   stricter; risk on weird wiki markup. **Mitigation:** port the skip-tag
   list verbatim, then diff extracted text (Python vs Rust) on ~10 sample
   wiki pages in Phase 3 step 10.
4. **Model non-determinism** makes text-level parity impossible to assert —
   parity = event-structure + tool-call + language checks (Phase 6 step 23).
5. **Ollama is a hard runtime dependency** (same as today, but now inside a
   desktop app) — decide error UX for "connection refused": **show the
   localized error state (no crash), optionally add a "Ollama not reachable"
   hint — small, do it in Phase 4.**
6. **Windows/macOS webview differences** (fonts, shimmer CSS). Linux dev is
   verified; if we ship Windows, add a CI matrix (GitHub Actions +
   `tauri build`) — cheap, defer to Phase 7.
7. **Cancellation** — Python can't cancel a rerun mid-stream; Tauri lets the
   user close the window. **Default:** on window close the abort handle
   cancels the tokio task (free win, no scope growth).
8. **Config sourcing** — the Python app now reads all config from the
   environment (`.env`); the Rust app must do the same via `dotenvy`
   (Phase 8 step 29) with the identical keys/validation. A settings UI is
   explicitly out of scope. New: **camera credentials in `.env` are live
   secrets** — `.env` stays git-ignored, `.env.example` carries only dummies;
   the Tauri app must never log the password (reqwest `basic_auth` header
   goes into transport logs by default — keep the device client's
   `RUST_LOG` at `warn` for the device module).
9. **Secret handling:** none needed — Ollama is local, the API key is the
   dummy string `"ollama"` (keep the same dummy value so request payloads
   compare).
10. **Code-index format drift (Phase 9).** Chroma's SQLite + HNSW blob layout
   is an internal format that can change between `chromadb` releases, and
   the Rust app must not have to care. **Mitigation:** default to the
   self-describing static artifact (Phase 9 step 36 option (b)), pin
   `chromadb` (currently 1.5.9 via `langchain-chroma 1.1.0`) in `uv.lock`,
   and re-verify the snapshot test whenever `scripts/build_code_db.py` runs
   against a newer chromadb.

## 7. Dependencies to add (Phase 1 step 2)

Rust (`src-tauri/Cargo.toml`) — all standard, stable crates:

| Crate | Why | Notes |
|---|---|---|
| `reqwest` (`json`, `stream`) | HTTP client (Ollama, ES, scraping) | `rustls-tls` to keep it boring; timeouts ~20 s as in Python |
| `tokio` (`rt-multi-thread`, `macros`, `sync`) | async runtime, `AbortHandle`, mpsc for events | tauri v2 is async-ready for command results; our streaming uses `Channel` directly |
| SSE parsing — `eventsource-stream` (or hand-rolled `data:` split in `llm.rs`) | stream `chat/completions` delta chunks | hand-rolled is ~30 lines and avoids an extra dep; decide in Phase 1 |
| `scraper` + `html5ever` (or `kuchikiki`) | HTML → visible text w/ per-tag walking | `krates`-ish tag-walk matches Python's `HTMLParser.skip` logic |
| `thiserror` | typed errors across core/commands boundary | added for the camera layer (Phase 8) |
| `dotenvy` | load `.env` for device/wiki/LLM config (Phase 8) | same keys as the Python `.env` |
| `futures-util` (or `async-stream`) | stream combinators in `llm.rs`/`agent.rs` | only if SSE crate needs it |
| `serde`/`serde_json` | already present (boilerplate) | — |
| `wiremock` (dev) | mock Ollama/ES in tests | dev-dependency only |
| `ndarray` (optional, Phase 9) | cosine ranking for codebase search | hand-rolled ~30-line dot product over ~600 f64 vectors also works — decide in Phase 9 step 36 |

Frontend (`package.json`):

| Dep | Why |
|---|---|
| `@tauri-apps/api`, `@tauri-apps/plugin-opener` | already present (boilerplate) |
| `vitest`, `@testing-library/react`, `jsdom`, `@testing-library/jest-dom` (dev) | mirror `test_main.py` scenarios |
| Material Symbols font (self-hosted copy under `public/fonts/`) | icons match the Streamlit app's look |

No React component library needed — the UI is ~6 small components and the
boilerplate ships plain-CSS (`App.css`); keep it dependency-light.

## 8. Acceptance checklist (definition of done)

The Rust/Tauri app is "done" when, with Ollama running:

- [ ] EN question → English answer, EN wiki endpoints hit; DE question
      (e.g. *"Wie konfiguriere ich den INSTAR MQTT Broker?"*) → German
      answer, DE endpoints hit (verified in A/B transcript).
- [ ] Multi-step turns (search → scrape → answer) complete and are cited
      with URLs that open in the external browser.
- [ ] Token-by-token streaming visible; status cue cycles thinking →
      searching → thought/complete — same order as the Streamlit app.
- [ ] Composer disabled during streaming; one run at a time.
- [ ] EN/DE interface toggle changes **labels only**.
- [ ] New chat clears the thread; suggestion pills only shown when empty and
      act as one-click prompts.
- [ ] Ollama error / empty answer handled without a crash or a phantom
      assistant message.
- [ ] Rust core tests (mock LLM) + React component tests (fake transport)
      + one live A/B transcript all green.
- [ ] `tauri build` produces an installable bundle for the target platform
      that runs without Node/Python installed.
- [x] Camera writes only ever happen through the approval flow: wiremock
      shows **zero** `set*` requests before an Approve and exactly **one**
      merged full-field write after; the write is read back and verified.
- [x] Rejecting, approving a wrong `plan_id`, or letting a plan expire
      never writes; the failure is surfaced in the final answer.
- [x] `ApprovalPanel` shows the plan, localised strings, and disables the
      composer + decision buttons while a resume is in flight.
- [x] Codebase two-stage tools wired in the Rust ReAct loop: `search_codebase`
      (stage 1, vector) + `get_code_context` (stage 2, full block) — both
      read-only, exact Python argument names + error strings, no index path or
      endpoint in a tool argument (§4.3).
- [x] Codebase no-crash matrix: missing index / missing chunk / missing file /
      embeddings-down each yield a readable tool error and the turn terminates
      — never a panic (mirrors `tests/test_codebase.py`).
- [x] Codebase live A/B: the same question through Python (Chroma) and Rust
      (`code_index.json`) returns the SAME top-k and the SAME full top block,
      byte-identical, against the same local embeddings
      (`tests/ab_codebase_transcript.md`).
- [x] A **live camera write** actually lands and reads back verified:
      `examples/live_camera_write.rs` (real 1→0 value change through the
      production path) exits `LIVE_WRITE_OK` against the real device;
      the `cmd`-first query contract and the `response="301"` refusal shape
      are pinned by tests (regression of Phase-8's "succeed" bug).
- [x] The **icons render offline**: all icon sites use native emoji / text
      glyphs (no webfont); `dist/` contains no external font references
      (regression of the oversized-`thumbs_up`-text bug).
- [ ] README documents build, run, and test for the Rust app — including
      the `.env` camera/LLM setup.

## 9. Phase 1 decision notes (appended during execution, 2026-10-20)

### 9.1 Framework decision gate → **hand-rolled ReAct loop**

Checked live crate status (crates.io API):

| Crate | Latest | Last activity | Assessment vs. our 3 hard requirements |
|---|---|---|---|
| `langgraph` (Onelevenvy fork) | 0.2.5 | 2026-07-01 (stale ~4 months) | Rust port of LangGraph; we use none of its value-adds (persistence, interrupts, parallelism). (b)/(c) unverified for Ollama SSE streaming with tool deltas. |
| `langchainrust` | 0.27.0 | 2026-10-11 (active) | General LangChain port; openai-compatible provider exists, but SSE `chat/completions` streaming with `tool_calls` chunk reassembly and `tool_choice: "required"` structured output are exactly the risky bits we would inherit, not own. |
| plain `reqwest` + hand-rolled loop | — | — | The whole graph is 3 node calls + 1 conditional edge; the SSE/`tool_calls` reassembly is ~150 lines we can mock-test deterministically. **Chosen.** |

Decision: hand-roll the loop in `core/agent.rs`, drive Ollama with plain
`POST /v1/chat/completions` (non-streaming for the evaluator, SSE for the
agent step). Crates for HTML: **`scraper`** (+ `html5ever` transitively) — its
tree iterator matches the Python `HTMLParser` walk (skip-tag subtrees dropped,
text nodes collected), and it is the de-facto standard. SSE parsing is
**hand-rolled** (line state machine in `llm.rs`) to avoid an extra dependency —
the plan's recommended default, and it keeps the chunk-fragment edge cases
visible in unit tests.

### 9.2 Pinned crate set (Phase 1 step 2)

- `reqwest 0.12` — `json`, `stream`, `rustls-tls` (default features off)
- `tokio 1` — `rt-multi-thread`, `macros`, `sync`, `time`
- `futures-util 0.3` — `StreamExt` for consuming `bytes_stream()`
- `percent-encoding 2` — mirror `urllib.parse.quote` behavior for the ES `?q=`
- `scraper 0.2x` — DOM walk for the text extractor
- `thiserror 2` — typed errors
- dev: `wiremock 0.6`
