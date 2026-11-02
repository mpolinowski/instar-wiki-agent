# Rust migration report — Python/Streamlit → Rust/Tauri

*Companion to `rust_migration.md`. Each phase records: what was done, issues hit
and how they were fixed, wall-clock time taken, and a running difficulty
read-out. The goal is to measure the cost of migrating this app so the same
app (or a more complex one) can be compared across languages.*

Timing note: "time" = wall-clock time the migration work was active in that
phase (includes debugging and fix iteration, excludes waiting on user
decisions). Model calls to local Ollama count since they are part of the work.

---

## Phase 0 — Baseline & toolchain

- **Result:** all §2 baseline checks re-confirmed on the execution day:
  Rust 1.98.1, Node 26.7.0, Ollama v0.40.6 at `localhost:11434`, and the
  Python reference app runs green.
- The optional step (capture reference transcripts) was executed so the Phase 6
  A/B parity run has a concrete baseline:
  - `tests/reference_transcripts/python_en_2026-10-20.txt` — EN question,
    `E2E_PASS`, protocol `thinking → search×3 → 815 tokens → done`.
  - `tests/reference_transcripts/python_de_2026-10-20.txt` — DE question,
    `E2E_PASS` on retry, protocol `thinking → search → 642 tokens → done`.
- **Issues:**
  1. *The first German e2e run of the Python reference app failed* with
     `error: 'NoneType' object has no attribute 'language'` — the evaluator's
     structured-output call returned `None` for one prompt (model
     non-determinism of `qwen3.8:latest`, the tool call sometimes missing).
     Retry succeeded. **Impact on the port:** the Rust evaluator must treat
     "no tool call returned" as a retryable condition rather than crashing
     (the Python version propagates an ugly `AttributeError` into the UI).
     Recorded as a known reference-implementation quirk, not fixed in Python.
- **Time taken:** ~10 min (toolchain re-check + 3 live runs incl. one retry).
- **Difficulty read:** trivial; everything the plan assumed is present.

---

## Phase 1 — Design decisions & skeleton

- **Done**
  - Decision gate (plan §5.1 step 1) executed and recorded in
    `rust_migration.md` §9: `langgraph` (0.2.5, stagnant since 2026-07-01) and
    `langchainrust` (0.27.0, active) both assessed against the three hard
    requirements; **hand-rolled ReAct loop** chosen (default from the plan).
    SSE parsing hand-rolled in `llm.rs` too.
  - Crate set pinned in `src-tauri/Cargo.toml` (reqwest 0.12 +rustls-tls/stream,
    tokio, futures-util, percent-encoding, scraper 0.27, thiserror; dev: wiremock).
  - `core/` skeleton landed: `config.rs` (all constants verbatim from agent.py),
    `events.rs` + wire-shape serde test, `messages.rs` (Message/Role/ToolCall),
    `tools.rs` (SearchTool/ScrapeTool with model-visible schemas frozen, invoke
    stubs), `llm.rs` (LlmClient + Stream* wire types + LlmError), `agent.rs`
    (AgentState/Agent/EventSink/VecSink boundary). No Tauri import in core.
  - IPC contract frozen in `src/agent.ts` (`AgentEvent`, `streamAsk`).
- **Issues hit & fixed**
  1. **Rust has no adjacent string-literal concatenation (C/Python idiom).**
     `agent.py`'s multi-line prompt constants (and most long prompts) use
     adjacent string literals; the Rust port of that idiom fails to parse
     (`expected `;``). Fix: `concat!(…)` for `const &str`. *Language-specific
     gotcha — systematic across the codebase (every prompt string).*
  2. **Derives must be explicit for every composite used in a `#[derive(Debug,
     Clone)]` struct** — `AgentState` holding `SearchTool` failed until
     `Debug`/`Clone` derived on `SearchTool`/`ScrapeTool`. Rust's expected
     strictness; 2 fix iterations.
  3. **Stub bodies referencing not-yet-existing symbols** (`unimplemented!`
     format strings with `{…}` captures, leftover placeholder `let _ = …`
     lines) — compiler caught all; fixed with static strings (1 iteration).
  4. **My own test assertion was semantically wrong**: I asserted an `error`
     event `carries_text()`; by protocol the error payload is a *description*,
     distinct from display answer text (`token`/`done`). Fixed the assertion,
     kept the API — the test caught a real ambiguity in the contract and I
     made the distinction explicit.
  5. **Tauri JS `Channel` API** is `channel.onmessage = cb` (property
     setter), not `channel.onMessage(cb)` as I first wrote from convention —
     `tsc` flagged in the first build; one-line fix.
- **Environment friction (not a language cost):** the DSH file sandbox is
  workspace-write-only; `cargo` needs `~/.cargo/registry` for new crates, so
  each new `cargo` invocation that downloads anything needs one-sentence
  sandbox escalation (3x this phase). Same for `npm install` (later phases).
- **Time taken:** ~45 min active work (decision research, 2 `cargo check`
  fix rounds, 1 test fix round, TS contract + build). Excluded: the ~12 h
  network-outage gap (router restart) between check runs.
- **Difficulty read:** easy. The friction is "language strictness" (no string
  concat, explicit derives) — predictable and compiler-guided. The hand-roll
  decision removes the riskiest dependency class (agent framework) before
  writing any real code — good plan call either way.

---

## Phase 2 — LLM client against Ollama (core/llm.rs)

- **Delivered:** OpenAI-compatible client with the two call shapes the agent
  needs, plus the hand-rolled SSE stream (plan §4.2 / §9.1 decisions):
  - `LlmClient::complete(messages, tools, tool_choice)` — non-streaming
    `POST /v1/chat/completions`; canonical request body (model, temperature
    0.6, top_p 0.95, bearer `"ollama"`), `tool_choice: "required"` forwarding,
    tool-call parsing into typed structs.
  - `LlmClient::stream(messages, tools)` → `SseStream: Stream<Item name="Result&#xA;    &lt;StreamChunk, LlmError">>`: line-buffered SSE parser (byte-chunk splits,
    CRLF, `: keep-alive` comments, `[DONE]` termination).
  - Error split: `Unreachable {base_url, reason}` vs `Api {status, body}` —
    both carry readable text for the eventual UI event.
  - Wire types fixed in `messages.rs`: `ToolCall`/`ToolCallFunction` with the
    **nested** `function` object (OpenAI shape), `arguments` kept as raw JSON
    *string* (plan §6 risk 2: parse only after full assembly).
  - 9 `cargo test --lib` tests, all green:
    - canonical request body asserted byte-for-byte (messages/temperature/
      top_p/stream), bearer header;
    - tool_choice forwarding + tool-call parse (the evaluator call);
    - 400 API error surfaced verbatim; connection-refused → `Unreachable`;
    - SSE: text chunk reassembly, fragment-split `tool_calls` arguments pass
      through raw, keep-alive/CRLF tolerance, malformed `data:` → clean error;
    - `[DONE]` ends the stream.
  - Live sanity check against real Ollama (`examples/live_chat.rs`, manual):
    non-streaming answer + 34-chunk SSE stream both OK end-to-end.
- **Issues hit & fixed**
  1. **wiremock 0.6.5 API differs from what I knew**: `MockBuilder.to(server)`
     and `.respond(…)` don't exist here — it's `.mount(server).await` and
     `.respond_with(…)`. Discovered only via `cargo test` + reading the
     vendored source. Two naming fixes. *(Ecosystem drift; Python has no
     equivalent since the reference uses plain mocks/patching.)*
  2. **`reqwest::ByteStream` is not a public type in reqwest 0.12** — I held
     the SSE body as an opaque `impl Stream`; fix: boxed it
     (`futures_util::StreamExt::boxed()`) and named the element type with a
     new direct dep `bytes = "1"`. One-line structural fix + Cargo.toml.
  3. **`StreamExt` trait not in scope** for `.boxed()` — added the import
     (plain Rust hygiene, compiler pointed at it).
  4. **ToolCall wire shape** — first draft put `name`/`arguments` top-level;
     the OpenAI wire nests them under `function`. Would have broken the moment
     an assistant tool-call message was echoed back in the loop. Fixed before
     any tests, then covered by the round-trip tests above.
  5. **My own test data was invalid JSON in 3 of the 3 new stream tests**
     (mismatched braces / wrong escape depth in hand-written SSE payloads,
     incl. one where the *parser correctly rejected* my malformed payload —
     the parser was right, my data wrong). Each caught by the test itself;
     root cause: hand-writing nested JSON escapes inside raw strings is
     error-prone. Kept as a note for Phase 6 A/B tooling (generate fixtures
     programmatically where possible).
  6. **Idle-timeout turn cuts** (session-level): two `write`/`bash` turns died
     at the 300 s idle limit mid-phase (apparently while the LLM was quiet for
     a long stretch). Not an app issue — but it meant a few `cat >>` appends
     landed in pieces and one stray `}` had to be restored; all caught by
     `cargo` on the next run. *Process friction, not a language cost; noted so
     it's not misattributed to Rust.*
- **Time taken:** ~1.5 h active (client impl + 2 test-writing rounds + wiremock
  API fix + live check + 2 session-restart interruptions).
- **Difficulty read:** moderate, and mostly *self-inflicted* (test-fixture
  JSON, unfamiliar crates-API versions). The language itself was a steady
  uphill: async trait impl (`Stream::poll_next`) is more code than Python's
  `yield`, but the compiler caught every shape error before runtime. The
  hand-rolled SSE parser (~120 lines + tests) is now the most valuable
  non-obvious piece of the port and it's fully unit-tested — the biggest
  Phase 2 risk (plan §6 risk 2) is retired with tests, matching the plan's
  intent.

---

## Phase 3 — Agent engine, tools & event protocol (core/agent.rs, core/tools.rs)

- **Delivered:** the whole ReAct engine, hand-rolled per plan §9.1 (no agent
  framework), mapped 1:1 onto `agent.py` nodes:
  - `core/tools.rs` — `SearchTool` (endpoints injected by the evaluator,
    model-visible schema is only `query` + `limit`; exact error strings
    `"No wiki pages found for: {query}"` / `"Search failed: {exc}"`;
    700-char description cap; key-order-preserving pretty JSON) and
    `ScrapeTool` (hard whitelist on `https://wiki.instar.com/` with the exact
    refusal string, fetch → visible-text → 5000-char truncation with
    `"... [truncated]"`); pure `visible_text` / `truncate_chars` helpers for
    unit testing; `SKIP_TAGS` list verbatim from Python.
  - `core/agent.rs` — `run_evaluator` (the `set_language` tool +
    `tool_choice: "required"`, tolerant decision parser, English-endpoint
    fallback), `agent_step` (one streamed call, fresh system prompt,
    per-invocation tool schemas, chunks aggregated into one assistant message
    — the aggregated text is what feeds `done`), `run_tool` (one `ToolMessage`
    per call echoing `tool_call_id`; `"Tool not found: {name}"` /
    `"Tool call failed: {exc}"`; failures returned to the model, loop survives),
    `run_loop` (loop node + `route_after_agent`), `run_stream` (the public
    entry: `thinking` → `search`/`token` → `done`; empty answer → `done("");`
    transport failure → terminal `error` event while the run still returns
    `Ok`).
  - `examples/ask.rs` — the Phase-3 exit criterion: a CLI that runs one real
    query end-to-end and prints the event wire protocol.
  - Tests: **31 green** (`cargo test --lib`), incl. 14 agent-scenario tests
    against wiremock: evaluator parsing (de/en), retry-then-fallback,
    transport-error-no-retry scenario (a), search-then-answer with the exact
    request JSON + reassembled split SSE arguments (b), off-whitelist scrape
    refusal verbatim (c), no-pages error surfacing (d), unknown tool (e),
    empty answer (f), and a dead-sink abort.
  - **Live e2e (exit criterion):** `cargo run --example ask` against real
    Ollama (`qwen3.8:latest`) + the real INSTAR search API: full event stream
    (status → search cues → token deltas → `done` with a correct cited
    answer). Bonus: the model attempted scraping real wiki.instar.com pages,
    the failures fed back to it, and it **survived and still delivered a
    complete answer** — the failure-path contract verified against
    production infrastructure, not mocks.
- **Issues hit & fixed**
  1. **Three missing delimiters in `agent.rs`** (a `format!` close paren in
     the evaluator mock, `]` written where `)` was needed in the
     tool-decision mock, and the `mod tests` closing brace at EOF). Rust's
     cascade error reporting was unhelpful; a small Python lexer that counts
     `()`/`[]`/`{}` outside strings/raw-strings/comments nailed it
     (`mod tests` brace, line 416). The *first* version of that lexer also
     miscounted raw-string hashes (`r#"` counted as 2 hashes), producing a
     false "unterminated raw string" — fixed by counting `#` runs properly.
     Lesson: write long test modules in compile-checked increments, not one
     giant append.
  2. **wiremock 0.6.5 API drift, round three** (after `.mount`/`.respond_with`
     and `body_json` exact-match): the `Match` trait here has exactly one
     method — my extra `as_string` was E0407; `received_requests()` is async
     and returns `Option<Vec<Request>>`, so `.await` + `unwrap_or_default()`;
     `path()` **panics** if the string contains `?` — switched the affected
     matchers to `query_param` (decoded pairs); and `Vec<u8>` has no
     `as_bytes` (use `as_slice`). All found via `cargo test` + vendored
     source, none via docs.
  3. **Two classic type slips** in the test helpers: `sse()` missing its
     return value, and a `String` where a `&str` was assigned — one-line
     each, both pointed at by the compiler.
  4. **Real parity bug caught by a tree dump:** my `walk()` only recursed
     inside the `Element` arm, so the fragment/document root (`Node::Fragment`)
     matched neither arm and `visible_text` returned `""` for everything.
     Restructured: the match only decides *skip or not*, recursion happens
     unconditionally. Found by printing the ego-tree during test failure —
     20 seconds with a debug dump beats an hour of reading.
  5. **HTML5 tree builder ≠ Python's streaming tokenizer:** scraper's
     body-context *fragment* parser strips a top-level `<head>` and
     re-parents `<title>`/`<style>` above it, so my skip list (verbatim from
     `_TextExtractor.SKIP_TAGS`) leaked the title text. Switched
     `parse_fragment` → `parse_document` — real scraped pages are full
     documents, and document mode preserves the head nesting that Python's
     depth-based skip effectively sees. (Edge-case divergence on *pathological*
     markup remains theoretical: the HTML5 tree builder can re-parent where
     the flat tokenizer can't — not reached by the wiki page shape, covered
     by the pure extraction tests.)
  6. **A test assumed a block that wasn't there:** scenario (c) first used a
     *whitelisted* `https://wiki.instar.com/…` URL as the "refusal" case —
     which is exactly the URL the whitelist *allows*, and the test happily
     hit the production INSTAR wiki (which served a real Express 404:
     `Cannot GET /mqtt-setup`; the exact-string assertion caught the leak).
     Test now uses `https://example.com/…` → deterministic offline refusal,
     no network call.
  7. **Test expected the wrong final state:** it asserted state roles
     `User/Assistant/Tool`, but Python's LangGraph appends *every* node's
     message, final answer included — actual is
     `User/Assistant/Tool/Assistant`, which is the parity-correct behavior;
     fixed the assertion, not the code.
- **Deliberate deviations (documented, per plan §4.3):**
  1. The evaluator tolerates the model omitting the forced `set_language`
     call (known `qwen3.8` quirk): it retries up to 3×, then falls back to
     the **English** endpoints — where Python would crash with
     `AttributeError`. Same effective behavior for a well-behaved model, and
     strictly more robust for this one.
  2. Scenario (c) is exercised via the **refusal** path (off-whitelist URL);
     a *successful* scrape requires the real `wiki.instar.com` host the
     whitelist hard-mandates — covered by the pure extraction tests + the
     live `ask` example (which actually scraped real pages in the wild).
- **Time taken:** ~1.5 h active this session (fix-compile-test-fix loop, the
  tree-dump debugging, wiremock matcher migration, live e2e, report).
- **Difficulty read:** the engine itself was the easiest phase so far — Rust's
  async/await kept the ReAct loop as readable as the Python graph. The cost
  was in the *surrounding ecosystem*: three separate wiremock API drifts,
  the HTML-parser nuance (which arguably produced a **more browser-accurate**
  port than Python had), and one self-inflicted delimiter cascade. Phase 3's
  plan-risk items (loop correctness, event protocol, failed-tool survival)
  are all closed with tests, and the failure path was additionally validated
  against production.

---

## Phase 4 — Tauri wiring (commands.rs, lib.rs, probe UI)

- **Delivered:**
  - `src-tauri/src/commands.rs` — the entire IPC surface, zero agent logic
    in it (plan §4.1 rule held: `core::` never imports `tauri`):
    - `stream_ask(query, channel) -> Result<String, AgentError>` (plan step
      13) — claims the run slot, spawns `Agent::run_stream` on
      `tauri::async_runtime` with a `ChannelSink` adapter, awaits completion
      so the JS `invoke` promise settles *after* the terminal
      `done`/`error` event. Resolves empty on success (deliberate, see
      deviations).
    - Concurrency guard (plan step 13): `RunGuard` = one shared slot. Second
      concurrent call → `AgentError::Busy`; the in-flight run is **never**
      tore down. Slot is token-based and released by the **task** on
      completion, so a destroyed shell cannot wedge it (see deviations).
    - `open_url` (plan step 14) — http(s)-scheme refused-by-default before it
      touches the opener plugin; cited wiki pages open in the *system*
      browser via `tauri_plugin_opener`, never in the webview.
    - `AgentError::{Busy, Transport, Refused}` — thiserror for humans,
      `serde::Serialize` (Tauri-mandated) for the wire.
  - `src-tauri/src/lib.rs` — boilerplate `greet` gone; opener plugin, managed
    `RunGuard`, both commands registered.
  - `src/App.tsx` — Phase 4 probe (step 15): one query in, raw events out —
    console + on-screen log; with `?e2e=1&q=…` it auto-fires on load and
    POSTs each event to a local capture hook so the round-trip is assertable
    headlessly. Disposable — Phase 5 replaces it.
  - **Step 15 exit criterion met** on a real display: `npm run tauri dev`
    booted clean (8.6 s, cached), window auto-fired
    `What does the MQTT broker do?` and the capture hook received **556
    in-order events**: `status thinking` → `status search` ×3 →
    **551 `token`s** → `done` with a 2.3 KB cited answer and 3
    `wiki.instar.com` source URLs. One note for honesty: the *captured*
    token stream showed a single 2-character reorder vs the `done` text
    (tokens `wiki`/`AR` swapped) — that's the probe's fire-and-forget
    capture POSTs racing over parallel connections, not IPC: the engine's
    `done` event (single canonical state) is coherent, and the IPC path is a
    serialized single-task emit. The captured transcript is saved at
    `/tmp/opencode/phase4_events.log` for the record.
  - Regression gates held: `cargo test --lib` 31/31, `cargo build` green,
    `npm run build` (tsc + vite) green with the new probe.
- **Issues hit & fixed** (all found via compiler + vendored tauri/tauri-macros
  source; none was a design error)
  1. **`tauri::Channel` doesn't exist at the crate root** in tauri 2.12 — it's
     `tauri::ipc::Channel` (lib.rs only re-exports `pub mod ipc`).
  2. **E0603 "macro import is private" ×4** — `#[tauri::command]` re-imports
     its hidden `__cmd__<name>` / `__tauri_command_name_<name>` macros with
     the function's **own** visibility, and only adds `#[macro_export]` when
     the function is `pub` (tauri-macros 2.7.3, `command/wrapper.rs`
     ~L346). A command referenced from another module in `generate_handler!`
     therefore **must be `pub`**, or the macro import is private. Both
     commands are now `pub` (documented in code).
  3. **E0061** — my typo `Arc::<()>::new()` (that's `new` with zero args);
     it's `Arc::new(())`.
  4. **E0599 `.is_cancelled()`** — `tauri::async_runtime::spawn` returns
     Tauri's own `JoinHandle<T>` enum, whose `Future::Output` is
     `Result<T, tauri::Error>` — i.e. `join.await` yields
     `Result<Result<(), String>, tauri::Error>`, and `tauri::Error` has no
     `is_cancelled()` (that's tokio's `JoinError`). Destructured the double
     `Result`; outer `Err` maps to `Transport(format!("run failed: {err}"))`
     — Display carries the cancellation text via the wrapped `JoinError`.
  5. **E0283** — `tauri_plugin_opener::open_url(url, None)`: the generic
     `S: AsRef<str>` can't be inferred from `None`; explicit
     `None::<&str>`.
  6. **E0599 `async_kind` trait bounds** — async command error types must
     implement `serde::Serialize` (Tauri resolves `E` to `InvokeError` via
     `impl<T: Serialize> From<T> for InvokeError`; see
     `ipc/command.rs` `ResultFutureKind`). Added the derive to
     `AgentError` with a comment, since it's a hidden requirement.
  7. **E0382 use-after-move** — the slot token was needed by both the
     spawned task (release-on-completion) and the caller; both `Arc`s now
     cloned before the spawn. Two lines.
- **Deliberate deviations (documented in code):**
  1. **Token slot instead of the plan's `Mutex<Option<AbortHandle>>`.** The
     slot is released by the *task* on completion, so a destroyed shell
     (webview gone) cannot leave it busy-flagged — and we never abort the
     in-flight turn to "free" it, which would kill an answer the user is
     reading. Observable semantics (reject-second-call, keep-first-running)
     are identical to the plan; the plan's §9.7 window-close abort remains
     addable as a `RunSlot::abort` later without changing call sites.
  2. `stream_ask` resolves with `String::new()` — the plan's literal type,
     but the value is **deliberately empty**: the answer travels only on the
     `done` event (protocol purity, plan §4.3). Single source of truth for
     the UI text.
  3. Step 15's "print raw events in the console" is met, plus the
     `?e2e=1` auto-fire + capture-POST hook added so the exit criterion is
     provable without a human at the window (user is AFK; the probe is
     Phase 5's demolition target anyway).
- **Time taken:** ~2 h active, spanning the overnight session break
  (tauri API archaeology + 3 files + 7-error fix loop + live round-trip).
- **Difficulty read:** this is a "Tauri is its own ecosystem" phase. Zero
  design risk — the untouched core stayed 31/31 green and the live
  round-trip passed on the first clean run — but **every** error was a
  version-specific tauri/tauri-macros API detail that doesn't surface in
  docs or stack-overflow lore (channel location, the macro-visibility
  cross-module rule, Tauri's wrapped `JoinHandle`, the hidden `Serialize`
  bound on command errors). The compiler + vendored source closed all of
  them in one evening. The one genuine decision — token slot vs AbortHandle
  — was the right call: it converts a plausible "app permanently stuck at
  *a query is already running*" into a release-on-completion guarantee.

---

## Phase 5 — React UI port (i18n, theme, components, App.tsx)

- **Delivered:**
  - `src/i18n.ts` — the full EN/DE `STRINGS` tables ported **verbatim** from
    `main.py` (the authoritative copy, plan step 17): `Strings` interface,
    `Lang`, `UI_CODES`, `STRINGS`, `langLabel`, and `t(lang)` with the same
    fallback Python had (`STRINGS.get(lang, STRINGS["en"])`).
  - `src/theme.css` — plan step 16. The four token values verbatim from the
    Streamlit app's `.streamlit/config.toml` (`#212121` / `#2b2b2b` /
    `#ececec` / `#10a37f`), the rest derived shades of the same dark
    palette; layout = centered 780 px column, header, scrollable thread,
    pinned composer; the shimmer gradient animation is the
    `:shimmer[label]` analog (sweeps across the glyphs); streaming caret.
  - `src/components/` (plan step 18, in plan order):
    - `MessageBubble.tsx` — user/assistant bubbles; the answer renders
      `pre-wrap` with `https?://` URLs auto-detected and clickable →
      `invoke("open_url")`, i.e. the system browser, never the webview;
      trailing punctuation stays out of the link target.
    - `StatusCue.tsx` — the §3.2 lifecycle as five tones: `thinking`
      (psychology icon, shimmering) → `search` (search icon, shimmering) →
      terminal `thought` (check, done) / `error` ("Something went wrong: …"
      in red) / `no-response` ("The agent returned no answer.").
    - `Composer.tsx` — auto-growing textarea; Enter submits, Shift+Enter
      newline; disabled (input **and** button) while a reply is streaming —
      the `submit_mode="disable"` equivalent, so an in-flight stream is
      never interrupted; send is icon-only (no invented copy).
    - `SuggestionPills.tsx` — the 3 localized "Try asking:" prompts, shown
      only while the thread is empty, one click becomes the prompt.
    - `Header.tsx` — title + videocam icon, localized subtitle, EN/DE
      segmented **interface** toggle, New chat, and the one-line note that
      the toggle only affects menus — the answer language is the
      evaluator's call.
  - `src/App.tsx` — plan step 19. State is `Turn[]`, one turn owning the
    whole reply lifecycle `{ user, assistant, cue }`, which is what keeps
    the cue in its Streamlit position — between the user bubble and the
    answer:
    - start: user bubble + shimmering "Thinking";
    - each `status` event swaps the cue (localized labels, exact wire
      codes);
    - first `token`: cue collapses to "Thought", tokens grow the bubble;
    - terminal `error`: cue → "Something went wrong: …" and the assistant
      stays `""` — **no assistant message is ever created** (§3.2);
    - terminal `done` with zero tokens: "The agent returned no answer."
    - New chat clears everything (refused mid-turn, see deviations).
  - `index.html` — title "INSTAR Wiki Agent", 📹 data-URI favicon,
    Material Symbols Rounded web font with `display=block` (step 20).
  - Boilerplate dropped (step 16): `App.css`, `assets/react.svg`,
    `public/tauri.svg`, `public/vite.svg`.
  - **Live verification** against Ollama + the real INSTAR endpoints, this
    time driving the **Phase 5 UI code path** (`?e2e=1` auto-fire in
    `App.tsx`, same capture endpoint as Phase 4): **875 events** —
    `status thinking` → `status search` ×3 → **870 `token`s** → `done`
    carrying a complete 3.5 KB "how to configure the MQTT broker" answer
    citing 2 `wiki.instar.com` pages. Same honest note as Phase 4: the
    *captured* stream had one 2-character swap vs the `done` text — the
    hook's fire-and-forget POSTs racing over parallel connections again,
    not IPC (the engine's canonical `done` state is coherent; same
    signature as Phase 4's single reorder). `npm run build` (tsc strict +
    vite) green.
  - **One criterion I could not close headlessly**: the desktop session
    was **locked** (both monitors at "Enter Password"), so no window
    screenshot was possible and the "pixel-close" check is pending your
    next unlock. Everything else about the step-20 exit is provable — the
    exact strings, tokens, and lifecycle render through the code path the
    live run exercised; only the pixels are yours to confirm.
- **Issues hit & fixed**
  1. **`pkill -f "<app name>"` matched the invoking shell's own command
     line** (the pattern appears in `bash -c "… pkill -f 'tauri dev' …"`)
     and SIGTERMed the cleanup shell mid-script — the capture server and
     config-restore survived, had to be finished by explicit `kill <pid>`.
     Rule for this box: always `pgrep` first (with the `[x]` character-class
     trick so the pattern can't self-match), then kill by PID.
  2. **Unused `CAPTURE_URL`** in `App.tsx` (the capture POST was planned
     but not wired) — tsc's `noUnusedLocals` flagged it before the build;
     wired `captureEvent(ev)` into the handler and kept the hook honest.
  3. **Omarchy's `hyprctl` is a different beast than Hyprland's** —
     `windows`/`keyword` are unavailable, `dispatch` splices its args into
     a Lua expression (`hl.dispatch(<joined args>)`), so selectors that
     contain `:` or spaces can't be passed at all. Window focusing is not
     scriptable here the usual way; moot anyway because of the lock screen.
- **Deliberate deviations (documented in code):**
  1. **Plain `pre-wrap` text + clickable URLs instead of Markdown
     rendering.** Streamlit was rendering the answer as Markdown; I
     ported the *content-faithful* subset (line breaks, numbering, and the
     Sources list all display exactly as streamed) with functional,
     system-browser links. No markdown-parser dependency added. This is
     the one visible fidelity gap for a "pixel-close" target (list bullets
     render as the model's raw `-` markers, not glyph bullets).
  2. **The cue persists in the thread after the turn.** Streamlit hides it
     on the next script rerun (an artifact of their framework); in the
     React app the thread **is** the only view, so keeping "Thought" /
     the error state where it happened is the honest rendering.
  3. **New chat refuses mid-turn** rather than clearing under the
     in-flight events — otherwise the completing turn would append an
     orphaned answer into a cleared thread. Streamlit's behavior there is
     "rerun aborts the generator"; refusing is the safer equivalent.
  4. **Composer send button is icon-only** — Streamlit's `chat_input` has
     no visible "Send" copy, and the copy tables are authoritative; the
     placeholder doubles as the aria-label.
  5. **Material Symbols come from the Google web font** (Streamlit shipped
     the glyphs server-side). Offline the icons degrade to ligature words
     — noted, not worth bundling a font for this phase.
  6. **The `?e2e=1` dev hook stays in `App.tsx`** (auto-fire + event
     mirroring to the local capture endpoint), gated entirely on the URL
     param. It's how Phases 4 and 5 could be verified with nobody at the
     window; it does nothing in normal use.
- **Time taken:** ~1 h 15 m (i18n/theme/components/App + build + live run
  through the real UI; the screenshot attempt ended at a lock screen).
- **Difficulty read:** the lightest phase — no new infrastructure, just
  fidelity work, and the authoritative copies (strings, tokens, lifecycle)
  were right there in the Python app, so the risk was self-discipline, not
  design. The build passed first try after the one unused-const fix. The
  lock screen stealing the visual check is the only real gap left, and
  it's a one-glance check for its owner.

---

## Phase 6 — Parity proofs (steps 21–23)

"Same behaviour as Python" now has receipts: a hermetic engine test that
pins the exact event stream, UI tests that pin the rendered app, and a
live A/B where *both* implementations answer the same fixed questions
against the same local model and the same production wiki.

- **Delivered:**
  1. **Step 21 — exact event-stream test, hermetic.**
     `run_stream_multi_step_conversation_emits_the_exact_event_sequence`
     (`core/agent.rs`): a 3-step German conversation against a scripted
     Ollama double. Every step must emit exactly `thinking →
     search → tokens → one done, last, text = Σ tokens`; the step-3
     request wire carries the echoed conversation state; the traffic
     audit proves 4 POSTs to the LLM server and **nothing** else.
     `cargo test --lib`: 32 passed, 0 failed.
  2. **Step 22 — component tests ported 1:1.** `App.test.tsx`: the four
     `tests/test_main.py` scenarios, intent-for-intent — *renders the
     empty state*, *streams a turn and reassembles every token into the
     answer*, *handles the error path without fabricating an assistant
     message* (a failed turn never creates an assistant bubble — the
     spec's hard rule), *New chat clears the history* — plus a
     German-interface-toggle test. vitest 5 + jsdom + React Testing
     Library: 5 passed. `npm run build` (strict tsc + vite): green.
  3. **Step 23 — live A/B parity, one transcript.**
     `src-tauri/src/bin/ab_parity.rs` (JSON-lines on stdout; exit 0 on a
     `done` terminal, 1 on `error`) + `tests/ab_parity.py`, which feeds
     both fixed questions (the `e2e_live.py` EN question and its German
     pair) into **both** sides live. Both full event streams, both
     answers and the cross-checks are recorded in
     `tests/reference_transcripts/ab_2026-10-22.txt`.
  4. **The A/B numbers** (parity asserted on structure, not text — plan
     §4.3):
     - **EN pair — PASS, both sides `done`.** Python: **1440.6 s**, 764
       events, **2988-char** answer, **3** `wiki.instar.com` citations.
       Rust: **66.1 s**, 902 events, **3479 chars**, **2** citations.
       Identical shape — `thinking` first, `search` before the first
       token, one `done` last, `done` text = Σ tokens.
     - **DE pair — first run FAIL (Python crashed), re-run PASS.** First
       run: Python attempt 1 died in **3.4 s** with
       `'NoneType' object has no attribute 'language'` while Rust
       finished `done` (73.8 s, 946 events, 3272 chars, 6 citations).
       Re-run: Python's attempt 1 flaked **again** (134.2 s, identical
       error — recorded, not used); attempt 2 came back `done`
       (**70.2 s**, 674 events, **2440 chars**, **3** citations). Rust:
       `done` (**113.2 s**, 785 events, **2852 chars**, **5**
       citations).
     - **Timing note:** the local model's speed swings an order of
       magnitude run to run — the same DE question took Rust 73.8 s on
       one run and 113.2 s on the next, and Python's EN turn ran
       1440.6 s cold vs 70.2 s warm. Parity is asserted on shape,
       ordering, terminal, payload, language and citations — not
       speed. That's the plan's own rule for a non-deterministic local
       model.
- **Issues hit & fixed**
  1. **Vitest 5 treats a function returned from `beforeEach` as the
     post-test cleanup.** `mockReset()` ends in `return mock;`
     (source-verified in vitest's spy chunk), so
     `beforeEach(() => vi.mocked(streamAsk).mockReset())` handed the
     mock *itself* to the cleanup registry → zero-arg call after every
     test → `TypeError: onEvent is not a function` on 3 of 5 tests. A
     block body fixes it; the trap is documented in `App.test.tsx` so
     nobody eats it twice.
  2. **React 19 + RTL need `IS_REACT_ACT_ENVIRONMENT` set by hand**
     (their internal setter isn't re-exported) and want an explicit
     `afterEach(cleanup)` with globals off. Both handled in the test
     file header.
  3. **The Python reference's evaluator is one flake from a crash — now
     proven live, on two separate attempts.** Source-verified in
     `agent.py`: `evaluator_node` runs
     `evaluation: model_schema = chain.invoke({"query": query})` on a
     `with_structured_output(model_schema, method="function_calling")`
     chain — when the model drops the mandatory `set_language` tool
     call, `invoke` returns `None` and the next line's
     `evaluation.language` throws. The reference has **no retry path**.
     The A/B run caught it live twice (3.4 s and 134.2 s). The harness
     now retries the Python side up to 3 attempts — the same budget as
     the Rust engine's `EVALUATOR_MAX_ATTEMPTS = 3` — and records every
     attempt in the transcript, so the DE re-run reads as an honest
     sequence, not a cherry-picked one.
  4. **The A/B harness itself bit me twice, and the second bite ran into
     the net.** (a) A list-in-join render bug crashed the first re-run
     *after* both sides had finished — ~63 min of model time lost.
     (b) A `selected.elapsed` typo did the same ~4 min later. After (a)
     the driver writes incrementally — header first, each completed pair
     to disk the moment it renders, verdict last — so the second
     re-run's data survived its crash. The transcript's final 6-line
     verdict block is the one part re-derived from the already-saved
     event stream: a check script re-ran every assertion (first event,
     search-before-tokens, single terminal last, done = Σ tokens,
     language, citations) on the saved streams and only then appended
     it. Every other byte of the file was written by the driver from
     live data.
- **Deliberate deviations (documented in code):**
  1. **Rust evaluator = 3 attempts + English fallback; Python evaluator =
     no retry, crashes.** Phase 0's documented deviation — and the A/B
     run is now its live proof: the flake hit the Python side twice in a
     row and the Rust side not once.
  2. **Parity is asserted on structure, not text or speed** (plan §4.3,
     local-model non-determinism): shape, ordering, terminal, payload,
     language match, ≥1 `wiki.instar.com` citation — both sides, both
     languages. Answers differ word-for-word; that is expected and not
     a criterion.
  3. **Harness-side retry budget for the Python reference** (mirrors
     Rust's 3) so a single model flake cannot read as a parity failure;
     every attempt is recorded, none hidden.
- **Time taken:** ~6 h (step 21 ~1 h; step 22 ~2 h, most of it vitest /
  React 19 / jsdom traps; step 23 ~3 h — harness, three live A/B rounds
  at local-model speed, the Python flake chase, transcript rescue).
- **Difficulty read:** the easiest of the three was step 21 — the design
  was already proven in Phase 3, this just pins it. The sharpest was
  step 22: every failure was an environment trap, not an app bug — the
  UI itself was right throughout. Step 23 took an evening to build; the
  surprise was what it *proved*. The reference implementation's known
  weakness showed up live, on two separate attempts, and the port
  outlived it. That is the best A/B outcome available: parity where it
  matters, plus a strict safety win at exactly the spot the reference
  can die.

---

## Phase 7 — Packaging, smoke, documentation (steps 24–26)

- **Delivered:**
  1. **The app now has a face and a name.** `tauri.conf.json` holds the
     product identity (productName `INSTAR Wiki Agent`, identifier
     `com.instar.wiki-agent`, window title), the full icon set is in
     `icons/` (incl. `android/`, `ios/`), and `src-tauri/Cargo.toml`
     ships real description/authors instead of the scaffold template.
  2. **An installable application on this machine, two flavors.**
     Release build of `instar-wiki-agent-rust` (8.9 MB binary) plus
     tauri-bundler output: `bundle/deb/INSTAR Wiki Agent_0.1.0_amd64.deb`
     (5,342,118 B) and `bundle/rpm/INSTAR Wiki Agent-0.1.0-1.x86_64.rpm`
     (5,346,024 B). No `dpkg-deb`/`rpmbuild` on the box was needed —
     tauri's own bundler does both from the same build.
  3. **Ollama-down smoke, PASS.** `tests/smoke_ollama_down.sh` stops the
     service, runs the release `ab_parity` binary against the dead
     endpoint, restores the service (trap) and polls `:11434` until it
     answers again. Live result: `{"type":"status","code":"thinking"}`
     then `{"type":"error","text":"Ollama unreachable at
     http://localhost:11434/v1: error sending request for url
     (http://localhost:11434/v1/chat/completions)"}`, exit 1, no panic,
     service back and answering after 2 s. Engine-level by design — the
     display session is locked in this environment, and the Tauri command
     layer is a thin wrapper over the very `Agent::run` path this binary
     exercises (the unit test
     `complete_reports_unreachable_when_connection_refused` covers the
     same path at the client level).
  4. **README flipped Rust-first.** Quick start for `npm run tauri dev` /
     `npm run tauri build`, the bundle artifacts, how-it-works, UI
     behavior, tests, and the parity section with `tests/ab_parity.py`
     and the live transcript link. The Python implementation now reads as
     what it is at this point: the reference and the parity harness —
     not the product.
  5. **Migration closed.** Seven commits, `1527077` through `03c2031`,
     every phase gate re-verified on the way out (`cargo test --lib` 32
     green, `npm test` 5/5, `npm run build` clean), report complete.
- **Issues hit & fixed:**
  1. **AppImage blocked by box egress, deferred deliberately, assets
     preserved.** tauri's bundler needed three release assets from
     GitHub (`AppRun` @`apprun-old`, `linuxdeploy` @`linuxdeploy-<ver>`,
     `linuxdeploy-plugin-appimage` @`continuous`) and this box times out
     every GitHub download (`timeout: global`, twice). The user shipped
     partial assets into `temp/` (gitignored): an `AppRun-x86_64` that
     is a 32 KB ELF rather than the real ~30 KB shell-script AppRun, two
     tag-source zips, and a 13 MB `linuxdeploy-x86_64.appimage`. Rather
     than hand-rolling a bundle from half-verified parts — that's how you
     ship a broken AppImage and call it fixed — the call is: **deb + rpm
     ship now; AppImage is a documented one-later** (step 1 of a future
     phase, or `npm run tauri build --bundles appimage` on any box with
     normal GitHub egress). Windows/macOS bundling never needed these
     assets at all.
  2. **Two binaries broke tauri's "find the main binary" step.** Adding
     `src/bin/ab_parity.rs` in Phase 6 meant the crate exposes two
     `[[bin]]` targets and the tauri CLI refuses to guess which one is
     the app; fixed with `default-run = "instar-wiki-agent-rust"` in
     `src-tauri/Cargo.toml`. The fix is load-bearing: without it,
     `tauri build` fails before it reaches bundling.
  3. **Root-adjacent tooling, no TTY.** The smoke script needs
     `sudo systemctl stop/start`, which an agent shell cannot do
     non-interactively (no TTY for the password). Running the script
     unsudoed still *executed* a live A/B turn against a live Ollama —
     caught within seconds, no in-flight turns disrupted, and the trap
     made every step harmless. Written for a terminal, then run from one:
     pass on first execution.
  4. **The test host is also the model host.** I run on this Ollama. So
     the smoke script's restore step lives in a `trap` (runs even on
     panic/Ctrl-C) and polls the `/api/tags` endpoint until it answers
     before the script may exit — the box is guaranteed alive on the way
     out, not just on the happy path.
- **Deliberate deviations (documented in the artifacts):**
  1. **AppImage intentionally absent from the shipped bundles** — issue 1
     above; `temp/` keeps the partial assets for the follow-up phase, and
     `rust_migration.md` §6 lists it as the open item.
  2. **Smoke is engine-level via the `ab_parity` bin, not a GUI click
     test** — locked display session; the command layer over that engine
     is already unit-tested (`commands` module + exact-event engine test
     from Phase 6).
  3. **The smoke script is a local-operator artifact, not CI** — this
     repo has no CI; it is written to be re-runnable verbatim on any box
     with the same service name (`ollama.service`).
- **Time taken:** ~4 h (branding/icons ~0.5 h; release build + two
  AppImage attempts ~1.5 h; deb/rpm ~0.3 h; smoke script + sudo dance
  ~0.7 h; README ~0.4 h; this section).
- **Difficulty read:** the least dramatic phase by a mile — which is the
  point of a boring build phase: tauri's bundler did the dirty work and I
  mostly had to stay out of its way. Three traps worth naming: the
  double-binary `default-run` requirement (found by failing, fixed in a
  line), the box's GitHub egress wall (a policy, not a bug — documented
  and deferred rather than faked), and the one design call that actually
  mattered here: a smoke test must guarantee the machine comes back
  alive, because on this box "the machine" is also the test host. That
  decision had to be made *before* it hurt, and the trap made it so. A
  real product gap (AppImage) was chosen to ship as an honest
  follow-up instead of a hand-rolled half-bundle.

---

## Phase 8 — Camera settings & approval gate

*Executed as discrete steps (protocol established 2026-10-30, after four
full-phase attempts on the un-stepped plan all died at the context limit):
work → all suites green → plan marks the step with its exit evidence → this
report appends the step (issues + time) → commit. One step per context
window; a half-finished step must be documented in the plan before the
session ends, so the next session resumes from a file, not from memory.*

### Step 1 — Core camera port: registry + device I/O + config ✅ DONE 2026-10-30

- **Delivered**
  - `core/commands.rs` (new, 1067 lines): the 20-command registry ported 1:1
    from `commands.py::COMMANDS` — field kinds (toggle / int-range / choice /
    hex / polygon / 96-slot schedule), `validate_key`, `validate_changes`
    (incl. the bool-is-not-an-int, flat-carries-a-key and duplicate-key
    rejections), `command_reference()`, `format_change_lines()`, the
    frame-constant-derived bounds (`FRAME_WIDTH − 101` et al.). 13 unit
    tests, incl. a 12-case mirror of the `tests/test_camera.py`
    rejection-suite.
  - `core/camera.rs` (new, 957 lines): `parse_flat` / `parse_group`
    (line-based parsers, `cmd`/`response` noise ignored), `device_request`
    (`.basic_auth`, per-request timeout, CGI-path validation
    `^/param\.cgi$`, **empty-200-body → hard error**, non-2xx → hard error),
    `current_state` / `read_command` (User-Agent
    `Mozilla/5.0 (INSTAR-Intro/0.5)`, single-credential → no Authorization
    header), `build_write` (merged full-field write, per-key for groups,
    no partial writes), `execute_plan` (revalidate → read → one write per
    change → read-back → per-key verification report; a failed write after
    landed ones raises the "some writes may have already landed" warning).
    21 unit tests.
  - `core/config.rs`: `dotenvy` load → typed `Settings` (device — optional,
    `NO_CAMERA_MESSAGE` verbatim from `config.py` — wiki, llm, codebase),
    device-URL guard (path / query / embedded credentials rejected with the
    Python messages and ordering), defaults `max_plan_age_seconds = 600`,
    `max_response_length = 10000`. 11 unit tests, incl. unit-float parsing
    matching Python.
  - Evaluator parity hardening (same batch — the follow-up to Phase 0
    issue 1): a `_language_from_text`-parity text fallback (standalone
    tokens only, German matched first), a dedicated
    `EVALUATOR_TEMPERATURE = 0.0` for the classification call,
    `content`-as-array reply joining (parity `_content_to_text`), and —
    after `EVALUATOR_MAX_ATTEMPTS` — the **exact Python `RuntimeError`
    message** surfaced instead of the previously documented *silent
    English fallback*.
  - Deps added: `uuid v1` (`v4` → 12-hex plan ids, same as Python),
    `regex 1`, `dotenvy 0.15`. `core/mod.rs` wires `camera` + `commands`.
- **Green gate for the step (re-run 2026-10-30, not assumed):**
  `cargo test --lib` 80 passed / 0 failed (camera 21 + commands 13 +
  config 11 + agent/llm/tools/events remainder); `npm test` 5/5;
  `npm run build` clean; Python parity reference
  `pytest tests/test_camera.py tests/test_codebase.py
  tests/test_evaluator.py` → 93 passed, 1 skipped
  (`test_live_camera_read_only` — no camera reachable from this box).
- **Issues hit & fixed**
  1. **The registry count was wrong in two places, right in one.** The plan
     said "22 commands"; the Rust test was *named*
     `registry_contains_all_21_commands_in_python_order`; the truth — both
     `commands.py::COMMANDS` and the Rust `build_registry` — is **20**.
     The test body always asserted the correct 20 ids (it passed on 20);
     only its *name* lied. Fixed: plan corrected to 20, test renamed to
     `…_20_…`. *Lesson: inventory the spec from the code, not from the plan
     text — the drift was in both documents, and neither the compiler nor
     the tests could catch a mislabelled green test.*
  2. **Four full-phase attempts ended at the context limit with the work
     uncommitted.** The tree carried the camera-core port, the evaluator
     hardening and three new dependencies as one dirty batch — any
     rollback would have lost all of it, and no record of issues/time
     existed for it. Disarmed this step: re-verified from scratch (gate
     above), split the documentation, committed. The per-step protocol now
     written into the plan is the remedy: a step never ends without a
     commit.
  3. **Local-model flake became normal behavior, not a rare quirk.** With
     the current `qwen3.8` build the evaluator's "required" tool call
     arrives as a plain-text `de`/`en` answer (and `content` can be a typed
     array) *more often than not*. The old Rust port did 3 retries →
     silent English fallback (a Phase-0 documented deviation). Now: text
     fallback + zero-temperature + the Python exhaustion error — pinned by
     wiremock (`evaluator_accepts_the_plaintext_fallback_for_{german,english}`,
     `evaluator_retries_when_the_answer_is_unusable`,
     `evaluator_errors_with_the_python_message_after_exhausting_attempts`).
  4. **Deliberate dead code, flagged on purpose:** `execute_plan` /
     `validate_changes` are unit-tested but unreachable from the running
     app (no agent tool branches, no IPC) — the LLM still cannot touch the
     camera. Steps 2–4 build that, and Step 4 makes `resolve_approval` the
     **only** path into `execute_plan`.
  5. **Scope note (not a defect):** `core/config.rs` carries both the
     `Settings` port and the evaluator constants — two concerns in one
     file, committed as one deliberate unit; flagged so a later reader
     isn't surprised.
- **Time taken**
  - The code itself landed across the four pre-protocol attempts — no
    reliable clock exists for those; guessing a number here would fake
    data the report is supposed to prevent. Recorded instead: the gap was
    ~4 sessions of partial work each, none committed.
  - 2026-10-30 (this step, 11:15 → 13:00 HKT): full inventory of the
    uncommitted work (two scoped subagent surveys — Rust state, Python
    parity target), the plan restructure into steps (Phases 8 + 9), two
    count-fixes, full gate re-run, this section, commit. ~1 h active
    (subagent wall-time included).
- **Difficulty read:** the port itself is broad but mechanical (registry ×
  kinds × verbatim strings) — the compiler and 45 mirror tests carry most
  of the load. The real cost this step was **spec drift**: plan, test name
  and reference code disagreed on the count, and all three were plausibly
  green. Cheap to find once you count from primary sources; expensive to
  ship otherwise.

### Step 2 — Read-only `investigate_device` tool ✅ DONE 2026-10-30

- **Delivered**
  - `core/agent.rs`: `Agent` gains `pub settings: config::Settings` (+
    `with_settings(llm, settings)`; `Agent::new(llm)` still works,
    camera-less). The `investigate_device(command_id)` tool (read-only,
    via `camera::current_state`), the `run_tool` dispatch branch, and
    `investigate_device_schema()` (model-visible arg is `command_id` only).
    Tool list is now 3. Six new mirror tests: missing-camera structured
    error, unknown-id (lists the 20 ids, checked before device state), flat
    success shape, group success shape with Python's `sorted()` group-key
    order (a "2" sorts before a "10"), a device-500 structured error, and
    an end-to-end wiremock turn asserting the schema is offered, the tool
    result lands in context, and the loop completes.
  - `core/config.rs`: `CAMERA_SYSTEM_RULES` ported verbatim + the two prose
    segments (base + rules) re-verified byte-exact against `agent.py`;
    `system_prompt` reworked to the exact Python assembly
    (`BASE` + language + `CAMERA_SYSTEM_RULES` + `command_reference()`).
    `CODEBASE_RULES` deliberately held back until Phase 9 (see issues).
  - Three golden-string tests lock the prompt prose so this class of
    regression can't go quiet again (see below).
  - `commands.rs` (Tauri): `stream_ask` now loads `Settings` per call and
    builds the agent via `with_settings`; a config failure surfaces as a
    new `AgentError::Config` carrying Python's verbatim `get_settings()`
    message (checked before the slot is claimed, so a broken `.env` never
    reads as "busy").
- **Green gate for the step (re-run 2026-10-30, not assumed):**
  `cargo test` **89 passed / 0 failed** (86 prior + 3 golden/structural);
  `npm test` **5/5**; `npm run build` clean; Python parity trio
  `pytest tests/test_camera.py tests/test_codebase.py
  tests/test_evaluator.py --timeout=120` → **93 passed, 1 skipped**
  (`test_live_camera_read_only` — no camera reachable from this box).
  Plus: the Rust EN system prompt is a **byte-exact** match of
  Python's `_system_prompt` up to the (Phase-9) codebase segment
  (8019-char shared segment, verified end-to-end), and DE differs from EN
  only in the reply-language line.
- **Issues hit & fixed**
  1. **The system prompt was *not* byte-exact, and a byte-parity probe
     caught it.** Comparing Rust's `system_prompt` to Python's
     `_system_prompt` exposed that `BASE_SYSTEM_PROMPT` was missing the
     phrase *"and helps configure the user's own INSTAR camera"* — a
     word-drop from the Phase-5 base-prompt port, made **before the camera
     feature existed**, so nothing earlier could have noticed. Fixed the
     base string, then added `CAMERA_SYSTEM_RULES` verbatim. **Lesson: the
     prompt is part of the model contract; a port that is "close" is not
     done. A byte/character comparison against the reference — not a
     `contains("CAMERA SETTINGS")` — is the only way to know.**
  2. **The `scheduleex` Weekday-Sat/week6 line initially rendered with the
     field's bounds/description text missing.** That was the same class of
     drop surfacing at the *registry* edge; the per-field
     `bounds_text`/`brief` tests in `commands.rs` (already present from
     Step 1) are what keep it honest.
  3. **`serde_json::Map` borrow fight** while building the group entry
     `{"key": k, **fields}` — `Map::get` borrows, so the initial
     two-closure form failed to compile (a key not in scope in the second
     closure). Resolved with a single pass over the sorted keys, cloning
     each field out as we go. Purely a Rust idiom issue; no behavioural
     change.
  4. **Parity checks need `uv run python`, not `python3`.** The plain
     interpreter lacks the project deps (`langchain` etc.). Every
     reference-extraction in this step went through `uv run python`.
- **Time taken**
  - 2026-10-30 (this step, ~15:13 → ~16:30 HKT): implemented
    `investigate_device` + schema + dispatch + 6 tests, ported
    `CAMERA_SYSTEM_RULES`, reworked `system_prompt`, added the 3 golden
    pins, ran the byte-parity probe twice (caught the base-prompt word-drop),
    fixed it, closed the probe, re-ran the full gate, updated plan + report.
    ~1.25 h active.
- **Difficulty read:** the tool itself is a small, well-typed addition and
  mirrored almost directly from `agent.py`. The real cost was the **system-
  prompt parity surface**: it is prose, not code, so no type checker or
  `assert_eq!` over a registry sees it. The fix is structural — a
  byte-exact golden string for each prose segment, committed — so the next
  "I'm close" prompt would go red, not green.

### Step 3 — `propose_device_changes` + approval pause ✅ DONE 2026-10-30
- **Delivered**
  - `core/approvals.rs` (new): the process-global parking store — `park` /
    `take` / `peek` + the `tool_node` capture shape-check
    (`pending_from_tool_output`: only `ok=true` +
    `status="awaiting_user_approval"` + a `plan` with `plan_id` + list
    `changes` parks; everything else passes through). Two unit tests.
  - `core/events.rs`: new terminal event
    `AgentEvent::Approval { plan_id, changes, expires_in_seconds }` — the
    frozen wire shape is pinned by a serialization test
    (`{"type":"approval","plan_id":"…","changes":[…],"expires_in_seconds":600}`);
    `is_terminal()` includes it; `carries_text()` stays false.
  - `core/agent.rs`:
    - `AgentState.pending_plan: Option<PendingPlan>` (parity: LangGraph's
      state key, captured in `tool_node`).
    - `Agent::propose_device_changes(changes_json)` — the exact Python check
      order: no camera → `NO_CAMERA_MESSAGE`; invalid JSON →
      `changes_json is not valid JSON: …`; `validate_changes` → its
      `ValueError` text; success → `{ok, status:"awaiting_user_approval",
      plan:{plan_id (uuid4 hex[:12]), changes (normalized), created_at
      (epoch seconds)}, message}` with the verbatim freeze message. **Never
      writes.** Key order mirrors Python's dict literals
      (`serde_json` `preserve_order` + explicit `Map` insertion).
    - `run_tool` is now `&mut AgentState` and gained the
      `propose_device_changes` branch (missing arg →
      `Tool call failed: missing 'changes_json' argument`; on a valid
      proposal the capture stores the plan in `state.pending_plan` — via
      the same defensive `pending_from_tool_output` check as Python's
      `tool_node`).
    - `run_stream`: after `run_loop` finishes, a captured plan is parked
      (`approvals::park`) and the turn terminates with the `approval`
      event (`expires_in_seconds` = `settings.max_plan_age_seconds`)
      instead of `done` — exactly Python's `interrupt()` →
      `("approval", payload)` surface. `done` / `error` paths unchanged.
    - `propose_device_changes_schema()` (description = the Python docstring
      near-verbatim) added to the 4-tool binding; the two stale
      three-tool name assertions now assert the 4-tool list.
  - `src/agent.ts`: `approval` variant added to the `AgentEvent` union —
    the TS wire is 1:1 with the Rust enum.
  - Tests (+7): 2 store/capture tests in `approvals.rs`; in `agent.rs` —
    `propose_rejects_invalid_plan_and_writes_nothing` (parity: the
    `sensitivity` error names the field, no plan mints),
    `propose_returns_awaiting_approval_with_a_validated_plan` (12-hex
    `plan_id`, normalized `key:"1"` + string params, `created_at` ≈ now,
    verbatim message, nothing parked at tool level),
    `propose_rejects_malformed_json`,
    `propose_without_camera_is_unconfigured_not_a_crash` (zero network),
    and E2E `run_stream_pauses_for_approval_instead_of_completing`
    (scripted evaluator → propose call → narration): asserts
    `thinking` → `search` → narration token(s) → terminal `approval`,
    `take()` returns the parked plan once then `None`, no `done`/`error`,
    and **zero camera traffic** — the only requests were the 3 LLM calls.
- **Green gate**
  - `cargo test --lib`: 96 passed / 0 failed (89 baseline + 7 new).
  - `npm test`: 5 passed; `npm run build`: clean, no TS errors.
  - Python parity trio (`uv run --with pytest-timeout pytest
    tests/test_camera.py tests/test_codebase.py tests/test_evaluator.py
    -q --timeout=120`): 93 passed, 1 skipped (live-camera test), 1 warning.
- **Issues + time**
  1. **Parallel-test hazard in the parking store (caught before it
     bit).** `clear_for_tests()` wipes the shared table, but lib tests run
     on parallel threads — one test's clear could erase another test's
     parked plan between its `park` and `take`. Removed the blanket clears
     from step 3's tests and left a NOTE in `approvals.rs`: tests must use
     unique plan ids (uuid4 in the E2E test → collision-free) and only
     `take()` their own. Step 4's tests must follow the same discipline.
  2. **`LazyLock` for the static store.** `Mutex<HashMap<..>>::new(HashMap::new())`
     is not const-initializable on this toolchain (Rust 1.98.1);
     `std::sync::LazyLock<Mutex<HashMap<…>>>` fixes it without a dep —
     same idiom, no API change.
  3. **Two stale three-tool assertions** in `agent.rs` tests broke the
     moment the 4th tool entered the binding — updated in place (this is
     exactly the kind of test that "proves the old behaviour" and had to
     be re-pointed, not deleted).
  4. **Time taken:** 2026-10-30, ~19:30 → ~21:25 HKT (≈ 1.9 h active,
     including the full gate runs): `approvals.rs` + store tests, event
     variant + wire test, `AgentState.pending_plan`, the
     `propose_device_changes` method + 5 agent tests + E2E, the schema +
     tool-binding update, TS union, plan + report.
- **Difficulty read:** the tool itself ported almost verbatim from
  `agent.py` — check order, error strings, the freeze message. The real
  work was the *pause semantics*: Python gets them for free from LangGraph
  (`interrupt()` + a checkpointer), so we had to invent the equivalent
  surface (a parking store + a new terminal event + a loop-end capture)
  while keeping the wire contract identical. That's three small moving
  parts where Python had one — hence the discipline around the store's
  test isolation and the exact-shape capture check.

### Step 4 — `resolve_approval` IPC + server-side gates ✅ DONE 2026-10-31

- **Delivered**
  - `core/approvals.rs`: the gate cluster. `ParkedPlan { plan:
    PendingPlan, state: AgentState }` — the parked run is plan + paused
    state, so a resume continues EXACTLY the interrupted turn (parity:
    `resume_query` continuing the LangGraph checkpoint). `take()`/`peek()`
    now return/`Option<&ParkedPlan>`/take a `ParkedPlan` (deliberately NO
    `PartialEq` — it carries `SearchTool`/`LlmClient` state; tests
    compare `.plan` and use `.is_none()`). `resolve(decision, plan_id,
    settings)` enforces the Python order: **identity → expiry → decision**
    (expiry wins over `reject`); a decision for a foreign id still
    CONSUMES the parked slot (parity: `test_approval_node_rejects_a_
    decision_for_a_different_plan` asserts `pending_plan is None`) — the
    take-`None` branch now calls `clear()` (renamed from
    `clear_for_tests`; it's a production fn now, and the only caller is
    this branch); invalid decision → `Resolution::InvalidDecision` with
    the plan left parked (the user can still decide). `Resolution::Final
    { status, report, state }`: the report is present ONLY on the
    approved path, and an execution FAILURE is a report (`ok:false`,
    `results` with the refused write, `warning`, no `verification`), never
    an `Err` — the model must narrate the actual outcome. 7 new
    `resolve_*` tests (no-plan / invalid-decision / foreign-id / rejected /
    expired / executes-and-consumes / failed-report), each holding
    `test_lock()` for its whole body.
  - `core/approvals.rs` test discipline (see issue 1 below):
    `#[cfg(test)] pub(crate) async fn test_lock() ->
    tokio::sync::MutexGuard<'static, ()>` on a `LazyLock<
    tokio::sync::Mutex<()>>` static; every test that parks, takes, or
    `resolve()`s acquires it as its FIRST statement — 9 tests in
    `approvals.rs` + both `agent.rs` approval E2E tests.
  - `core/events.rs`: `StatusKind::Executing` / `Rejecting`
    (serialized `"executing"` / `"rejecting"`) + the wire doc line.
  - `core/agent.rs`: `run_stream` split — the LLM loop + approval-pause
    became `finish_turn(&mut self, state, sink)`, shared by a fresh turn
    and every resume; no re-evaluation on the resume path (the evaluator
    already ran in the parked turn). New E2E
    `resume_flow_approves_executes_once_and_narrates_the_result`: a
    stateful camera (`AtomicBool` write gate — reads return
    `enable="0"` until the `setodattr` write lands, `enable="1"` after;
    inlined here because `camera.rs`'s `stateful_camera` is
    `cfg(test)`-private) + a 4-turn LLM script in **wiremock
    registration order** (served oldest-available-first,
    `up_to_n_times(1)` each: evaluator → propose → narration →
    resume-narration). Asserts the whole chain: `run_stream` → terminal
    `Approval` whose `changes` carry the flat-command normalization
    (`key: null`; `preserve_order` shape — the parity bug of the day) →
    core `resolve("approve")` → `ok:true` / `applied:true` /
    `verification got==expected` report + paused state → the test
    mirrors the shell's ground-truth push (byte-exact
    `"Device execution result (ground truth - report the actual outcome
    accurately to the user): …"` prefix, checked against `agent.py:762`)
    → `finish_turn` → exactly `[Token, Done]` → **one** `setodattr`
    write in the whole flow → a second decision (any) →
    `rejected` / `state: None` / STILL one write.
  - `commands.rs`: `resolve_approval(plan_id, decision, channel)` — the
    ONLY IPC that can reach `camera::execute_plan`; shares the
    `RunGuard` slot with `stream_ask` (one run at a time — a parked run
    AND its resume), same per-call `Settings::load()` (broken `.env` →
    verbatim startup error). `resolve_approval_run`:
    `InvalidDecision` → terminal `error` with the EXACT Python
    `resume_query` text (`decision must be 'approve' or 'reject'`);
    `Final { state: None, .. }` → terminal `error`, structured and
    actionable (`No plan with id '…' is awaiting approval (it may
    already have been decided or expired).`); decided →
    `Status(executing | rejecting)` → ground-truth user push (approved
    path only) → `finish_turn` on `LlmClient::default()`; same event
    protocol as a turn, including `approval` again if the model
    re-proposes mid-narration (parity: resume ending in
    `("approval", payload)`). `lib.rs`: handler registered.
  - TS surface (Step 5 owns the wording, this owns the wire):
    `agent.ts` `AGENT_STATUS` = 4 codes + `resolveApproval` (channel
    invoke, same shape as `streamAsk`); `StatusCue.tsx` `CueTone` /
    `TONE_ICON` (+ active class) extended with `executing`
    (`"sync"`) / `rejecting` (`"block"`); `i18n.ts` EN `Executing` /
    DE `Führe aus`, EN `Rejecting` / DE `Lehne ab`; `App.tsx` status
    branch maps all four codes.
- **Green gate**
  - `cargo test --lib`: 104 passed / 0 failed (96 baseline + 7
    `resolve_*` + 1 E2E). `cargo build`: 0 warnings.
  - `npm test`: 5 passed; `npm run build`: clean, no TS errors.
  - Python parity trio: 93 passed, 1 skipped (live-camera test).
- **Issues + time**
  1. **The foreign-id branch is destructive by parity — and that bit the
     test suite first.** Python asserts `pending_plan: None` for a
     decision aimed at a different plan, so `resolve()`'s take-`None`
     branch now `clear()`s the whole process-global store. That's
     correct behaviour and a landmine for *tests*: two parallel
     `#[tokio::test]`s could interleave (A parks → B's foreign branch
     wipes A's slot → A's `take` fails flake-style). Fix:
     `approvals::test_lock()` (`tokio::sync::Mutex`) held across the
     whole body of all 11 store-touching tests. Deliberately a tokio
     mutex, not std: the guard is held across `.await` points, and a
     std `MutexGuard` is `!Send` — `#[tokio::test]` on the multi-thread
     runtime rejects it. (Required `"sync"` in tokio features — already
     there.)
  2. **`clear_for_tests` → `clear`.** Once the foreign branch needed it,
     the "for_tests" name was a lie — a test-hygiene fn had become a
     production fn. Renamed, docs rewritten to say what it really is
     (a single-slot store: blanking IS the "answer the old prompt"
     guard).
  3. **Flat `key: null` parity.** `serde_json` `preserve_order` + Python
     `validate_changes` dict shape ⇒ serialized changes carry
     `key: null` for flat commands (e.g. `odattr`). Two Rust
     expectations (approvals + E2E) had been written `{"command_id",
     "params"}` and failed against the CORRECT shape — fixed the
     expected values, not the code. Same lesson as Step 3's
     `key: "1"`: serialize first, then assert.
  4. **Scripting multi-turn LLMs in wiremock.** wiremock serves the
     OLDEST still-available matching stub → mock LLM turns are
     assembled in registration order (`up_to_n_times(1)` each):
     `mock_evaluator` → `mock_tool_decision` → `mock_text_answer(s)`.
     Get the order wrong and you don't see a failure, you see a
     different (wrong) answer — the assertions catch it, but read the
     panic diff twice before blaming the code under test.
  5. **The E2E first draft assumed core pushes the ground truth.** It
     doesn't — the push is the shell's (`resolve_approval_run`), so the
     core-level test mirrors the shell by pushing the user message
     itself before `finish_turn` (byte-exact prefix checked against
     `agent.py`). Layering worked: the test documents who owns what.
  6. **Time taken:** 2026-10-30 ~21:30 → 2026-10-31 ~01:40 HKT
     (date rollover mid-step, ≈ 4 h active across the gate runs):
     `ParkedPlan`/`resolve` + 7 tests, `test_lock` + rewiring the 11
     store tests, `finish_turn` split, the E2E, the command + handler,
     TS 4-code surface, plan + report.
- **Difficulty read:** the gates were easy to write — `agent.py`'s
  approval/actor nodes give the exact order and every string. The
  cost was *state*: Python's pause is a LangGraph checkpoint we hold as
  an explicit `ParkedPlan`, so every edge (foreign id, expiry, second
  decision, failure report) had to be a deliberate, tested branch
  instead of a graph transition — and one of those edges is a store
  wipe, which forced the test-lock discipline. The E2E (stateful
  camera + 4-turn script + write-count invariant) is the step's real
  deliverable: it's the only test where "exactly one camera write" is
  a measured fact instead of an assertion about code paths.

### Step 5 — `ApprovalPanel` UI (EN/DE) + composer lock ✅ DONE 2026-10-31

- **Delivered**
  - `i18n.ts`: all 8 panel strings verbatim from `main.py` (EN 101–108,
    DE 139–146): `approval_title` / `approval_hint` / `approval_ready` /
    `approve` / `reject` / `expires` (with the `{seconds}` placeholder).
    The Step 4 provisional short labels `executing` (`"Executing"` / `"Führe
    aus"`) and `rejecting` (`"Rejecting"` / `"Lehne ab"`) were swapped for
    the verbatim full sentences — "Applying the approved changes..." /
    "Genehmigte Änderungen werden angewendet..." and "Cancelling the plan.
    No changes will be made." / "Plan wird verworfen. Es werden keine
    Änderungen vorgenommen." — because in Python the SAME strings serve both
    the resume status cue (`main.py:331`) and the post-decision panel
    caption (`main.py:230`); the dual-role design is kept deliberately.
  - `approvalFormat.ts`: `formatChangeLines`, a verbatim port of
    `commands.py::format_change_lines`. Row shapes: `- {id}/{key_field}={key}:
    k1=v1, k2=v2` (fields in `Object.keys(params).sort()` order — byte-identical
    to Python's `sorted(params.items())`), `- {id}: (no fields)`, and the
    defensive non-dict `- {pyRepr}` path. The only registry knowledge it
    carries is `GROUP_KEY_FIELD`: the 5 group-scoped commands and their key
    fields from `core/commands.rs` (`sdaction`/`ftpaction`→`type`,
    `coverattr`/`mdattr`→`area`, `scheduleex`→`ename`), which is exactly
    `commands.py`'s `scope="group"` set — a flat command never shows a key.
  - `components/ApprovalPanel.tsx`: the React port of
    `_render_approval_panel` in identical structure: bold title → hint
    caption → `<pre>` with the joined lines → `expires` caption (seconds
    filled from the plan) → `thumbs_up`/`thumbs_down` buttons (the full
    Material Symbols web font was already loaded, so no new asset) →
    the executing/rejecting caption, rendered only once a decision exists.
    Buttons `disabled={decision != null}` — the panel can't be double-decided
    by render, and `App.decideTurn` adds the `busyRef` guard for a click
    before React re-renders.
  - `StatusCue.tsx`: `CueTone` + `TONE_ICON` extended with `approval`
    (`task_alt` icon, steady `cue--done` styling) — the "Plan ready for
    your approval" state is the Streamlit `approval_ready` complete state:
    resting, not shimmering.
  - `App.tsx`: `Turn` gains `resume: string` (post-decision narration —
    separate from `assistant`, mirroring Python's "resumed run is streamed
    as the NEXT assistant message") and `approval?: { plan, decision }`.
    `runAsk` handles the terminal `approval` event (park the plan, set the
    ready cue) and — key change — `finally` no longer touches the no-response
    branch when the turn paused parked. New
    `hasPendingPlan(turns)` = any turn with a plan of `decision === null`:
    it both disables the Composer (`submit_mode="disable"` equivalent) and
    blocks new questions at the top of `runAsk`. New
    `decideTurn(idx, decision)`: freezes the buttons (`decision` set in
    state) + `busyRef`, calls `resolveApproval(plan_id, decision)`, streams
    resume events into `turn.resume`, parks a fresh `decision: null` plan if
    the resumed run re-proposes (`approval` again), and maps `error` to the
    error cue. Render order = Python: user bubble → cue → proposal narration
    → panel → (decided caption inside the panel) → resume narration bubble.
  - `theme.css`: `.approval*` (panel with primary-accented border, muted
    captions, monospaced `pre` with a dark inset, pill buttons — primary
    filled, secondary outline — dimmed when disabled).
  - `App.test.tsx`: the `vi.mock("./agent")` factory now exports
    `resolveApproval`; `beforeEach` resets both fakes. 4 new scenarios
    against the REAL UI (jsdom, no Tauri):
    1. *panel appears* — `approval` event with one group command
       (`mdattr` key 1, params `{s:85, enable:1}` deliberately unsorted) and
       one flat command (`odattr`) → panel renders byte-exact rows
       (`- mdattr/area=1: enable=1, s=85` / `- odattr: enable=1`), the
       `expires` caption filled with 600, the proposal narration kept as
       the assistant bubble, `approval_ready` cue, both buttons enabled,
       composer LOCKED.
    2. *approve path* — `resolveApproval` called EXACTLY ONCE with
       `("ab12cd34ef56", "approve", fn)`; resume tokens land in their own
       bubble; executing caption shown; both buttons frozen; composer
       UNLOCKED; exactly 3 bubbles (user + proposal + resume).
    3. *reject path* — same invariants with `"reject"` + the rejecting
       caption.
    4. *new-chat clear* — New chat wipes a pending panel and its lock.
  - `approvalFormat.test.ts`: 3 unit pins covering the line shapes the
    App-level tests don't — `(no fields)`, missing `command_id` → `?`,
    non-dict entries → `- 42` / `- 'oops'`.
- **Green gate**
  - `npm test`: 12 passed (2 files: App 9 + approvalFormat 3).
  - `npm run build`: tsc strict + vite clean.
  - `cargo test --lib`: 104 passed / 0 failed — unchanged (frontend-only
    step; no Rust touched).
  - Python parity trio: 93 passed, 1 skipped (live-camera test).
- **Issues + time**
  1. **`jest-dom` matchers aren't in the toolchain.** `toBeEnabled` /
     `toBeDisabled` don't exist here (no `@testing-library/jest-dom` setup);
     the first test draft used them and failed with "Invalid Chai property".
     Fixed with plain DOM assertions (`(el as HTMLButtonElement).disabled
     .toBe(true|false)`) — no new dependency, consistent with the file's
     existing style.
  2. **`role="status"` is already spoken for.** Both test drafts queried
     the deciding caption via `getByRole("status", { name: … })` — but
     every `StatusCue` renders `role="status"` too, so the query matched
     multiple elements. Pinned the assertions to the unique class
     `.approval-caption--decided` instead (textContent exact match).
  3. **TS2871 on the params cast.** `(c["params"] ?? null) as Record<…>|null
     ?? {}` compiled to "always nullish" under strict. Collapsed to the
     obvious `(c["params"] ?? {}) as Record<string, unknown>`.
  4. **Time taken:** 2026-10-31 ~01:40 → ~04:29 HKT (≈ 3 h active across
     gate runs): verbatim copy + dual-role string swap, the formatter + its
     registry slice, the panel, the `Turn` split + `decideTurn`/
     `hasPendingPlan` wiring, CSS, 7 new test scenarios, 3 docs updates.
- **Difficulty read:** the *copy* was the easy part — `main.py` is
  authoritative and verbatim is verbatim. The real work was modeling Python's
  "the resumed run is the next assistant message" as data: the `Turn` had to
  grow a second narrator slot (`resume`) without touching the existing
  `assistant` path, and the composer/deadlock interplay had to stay
  Streamlit-shaped (`submit_mode="disable"` + "never interrupt an in-flight
  stream") — which is why `active` (a run is in flight) and
  `hasPendingPlan` (a decision is owed) are two different locks with two
  different release points. And the test DOM taught its lessons: two
  collisions (`jest-dom` matchers, `role="status"` reuse) from assuming a
  richer test environment than this one has.

### Step 6 — Invariant suite (wiremock camera + scripted LLM) + optional camera ✅ DONE 2026-10-31

- **Delivered**
  - A coverage audit of every Step-6 bullet against the suite as it stood
    after Step 4: the invariants were almost all pinned — engine-level
    gate tests (`resolve_*`), the odattr flat E2E (Step 4), the
    `execute_plan_*` suite (exact merged param sets, read-failure,
    partial-write, verification mismatch), the `device_request` hard-error
    pins (non-200 / empty body / bad CGI path), and the four unconfigured
    camera guards (investigate / propose / execute / read). The real
    gaps were the two Python graph-level flows that had no E2E twin yet:
    `test_graph_approve_flow_writes_exactly_once_and_verifies` (the GROUP
    command through the whole flow) and
    `test_graph_reject_flow_writes_nothing` (the reject flow).
  - `core/agent.rs` E2E #1 — `approve_flow_group_plan_merges_the_full_
    field_set_and_verifies`: mirrors the Python approve graph test
    end-to-end. Scripted LLM (5 mocks, wiremock registration order):
    evaluator → `investigate_device("mdattr")` →
    `propose_device_changes` (area 1, `enable=1`) → pre-pause narration →
    result narration. Stateful wiremock camera (area 1 `enable=0`→`1` on
    the first `set*`, the `mdattr_body` shape inlined because the camera.rs
    helper is test-private). Chain asserted on the wire: turn 1 parks at
    `Approval` with the exact validated plan → **zero `set*` requests
    before the decision** (the Step-6 invariant, measured, not inferred)
    + exactly one investigation read → core `resolve("approve")` →
    report `ok:true`, `results [mdattr/1 applied]`, verification entry
    `verified:true` with `expected == got == {enable:1}` → the shell's
    ground-truth user push mirrored verbatim → `finish_turn` → exactly
    `[Token, Done]` → **exactly ONE write**, its query percent-decoded to
    the EXACT 13-field golden set (`cmd=setmdattr` + area + enable + the
    9 fields carried through from the read, byte-for-byte) → **exactly 3
    reads** (investigate + current-state + read-back — Python's read
    count, parity) → a second decision (any) → `rejected` / no state /
    still exactly one write.
  - `core/agent.rs` E2E #2 — `reject_flow_never_writes_and_narrates_the_
    decline`: mirrors `test_graph_reject_flow_writes_nothing`. Same group
    plan, static camera (disabled, never changes). Decided `reject`:
    `Final { status: "rejected", report: None, state: Some }` — and,
    crucially, the shell does NOT push ground truth on the rejected path
    (mirrors `resolve_approval_run`), so `finish_turn` runs on the paused
    conversation alone and the model narrates the refusal → exactly
    `[Token, Done]`. On the wire: **zero `set*` requests in the ENTIRE
    flow**, exactly ONE read (the investigation — the actor never ran,
    exactly Python's `len(fake.reads) == 1`), and the plan CONSUMED — a
    second decision, whatever it says, finds nothing parked and writes
    nothing.
  - `core/agent.rs` test helper: `parse_write_query` — takes a wiremock
    request and returns its query as a decoded field map (percent-decode
    + `k=v` split), the same unescape rules as `camera.rs`'s
    `parse_query`, copied into the agent test module because that helper
    sits in camera's private test scope.
  - `rust_migration.md` Step 6: heading flipped to ✅ with the delivered
    block — a bullet-by-bullet coverage audit (so the record shows WHY each
    invariant is considered pinned, and by which test) + the 2 new E2E
    tests + exit evidence (cargo 106/106, npm 12/12 + build clean, Python
    trio 93 passed / 1 skipped).
- **Green gate**
  - `cargo test --lib`: 106 passed / 0 failed (104 baseline + 2 new E2E).
    `cargo build`: clean, no warnings.
  - `npm test`: 12 passed; `npm run build`: clean, no TS errors
    (unchanged from Step 5 — no TS touched this step).
  - Python parity trio: 93 passed, 1 skipped (live-camera test), 1 warning.
- **Issues + time**
  1. **The audit came first, and it almost made the step a no-op.** Steps
     3–4 had already pinned most of these invariants (engine gate tests +
     the odattr E2E), so before writing anything I went bullet-by-bullet
     through the plan and checked which test owned which invariant. Two
     bullets turned out to have a *flow-level* gap even though the
     *engine-level* behavior was covered — the group-command approve flow
     (read count + merged write measured over the whole run, not just the
     `execute_plan` call) and the reject flow (zero writes + the
     no-ground-truth-push nuance on the reject path). That distinction —
     "covered at the unit boundary" vs "covered across the whole flow" —
     is exactly what this step exists to close.
  2. **`mdattr_body` is test-private in `camera.rs`.** The two new E2E
     tests needed the same camera body shape. Rather than reaching into
     another module's private test scope (or `pub(crate)`-ing a test-only
     helper, which I'd rather not do), they define the body locally — same
     tradeoff the Step 4 odattr E2E made, keeping each test file
     self-sufficient.
  3. **Percent-decoding the write query.** The merged-write assertion needs
     the param values exactly, but the camera client sends them
     URL-encoded (`%2C` for the polygon commas). I used the same decode
     rules as `camera.rs`'s private `parse_query` to turn the wire query
     back into a comparable field map, so the golden-set assertion compares
     real values, not encoded artifacts.
  4. **Time taken:** 2026-10-31 ~04:30 → ~05:37 HKT (≈ 1 h active across
     gate runs): the coverage audit, 2 E2E tests, 1 wire helper, plan +
     report updates, gate runs.
- **Difficulty read:** conceptually the lightest step in Phase 8 — it's
  "prove Step 4's invariants end-to-end," and most of the proof already
  existed. The real judgment call was *where* to draw the line: rather
  than re-asserting what the engine tests already pin, I added only the
  two flows that needed a whole-run, cross-boundary measurement (the
  group approve read-count/merged-write, the reject zero-write + consume).
  That's the honest reading of the exit criterion — "zero-writes-before /
  single-write-after" measured across the flow, not at one function's
  boundary.

### Step 7 — Close: live check (camera permitting) + report + gate ✅ DONE 2026-11-01

- **Delivered**
  - **The live check ran — the deferred path was not needed.** The camera
    (`192.168.2.224`) is reachable from this box: a bare TCP probe connects in
    well under its 2 s budget. The confusing part was that Python's
    `test_live_camera_read_only` *still skipped* — it isn't a network failure.
    That test's module header does `os.environ.setdefault("INSTAR_DEVICE_URL",
    "http://127.0.0.1:9")` (so a bare clone has a defined-but-dead device), and
    `setdefault` runs at import before `load_dotenv`, so its reachability probe
    targets the discard port → graceful skip. A standalone probe against the
    real IP connects fine, so the camera is live and the Rust client reaches
    it.
  - `examples/live_camera.rs` (manual, not in `cargo test`) — the Rust twin of
    `test_live_camera_read_only`: one real GET of `odattr` and one of `mdattr`,
    raw bodies printed, clean non-zero exits for settings / no-camera /
    read-failure. Read-only by construction (it never touches `execute_plan`).
  - `examples/live_camera_flow.rs` (manual, not in `cargo test`) — the full
    approval flow against the real device, in the production path: read BEFORE
    baseline → park the reference area-1 plan (`enable=1`, chosen because area
    1 is already enabled at s=69, so the write is net-zero and fully reversible)
    **through the real `approvals::park` + `approvals::resolve`** (not a direct
    `execute_plan` call) → `execute_plan` → verified report → read AFTER (diffed
    against BEFORE, must be unchanged) → park a fresh plan →
    `resolve("reject")` (asserts no report, nothing executed) → read AFTER
    (diffed, must be unchanged). Each failure mode has a distinct exit code so
    a re-run pinpoints exactly which invariant broke.
  - **Live run result:** approved-plan report
    `{"ok": true, "results": [{"command": "mdattr/1", "applied": true}],
    "verification": {"mdattr/1": {"verified": true, "expected":
    {"enable": "1"}, "got": {"enable": "1"}}}, "executed_at": 1793491680.18…}`;
    "AFTER APPROVE: state unchanged (net-zero write verified)"; "AFTER REJECT:
    state unchanged (no write on the reject path)"; `LIVE_FLOW_OK`.
  - **Genuine finding from the first live run:** a plan with **no usable
    `created_at`** resolves `rejected` and is never executed
    (approvals.rs:172–175 `(None, _) => ("rejected", false)`) — this is the
    intended parity with Python's `approval_node` type-check, and the live run
    was the first to exercise it out-of-test. The flow's payloads now stamp
    `created_at`, as production's `propose_device_changes` always does. This is
    documented rather than "fixed", because it is the correct, tested
    behaviour.
  - **Phase 8 closed out:** the three Phase-8 lines of the §8 acceptance
    checklist are ticked (zero-`set*`-before / one-verified-write-after;
    reject/wrong-id/expire never write; `ApprovalPanel` localised +
    composer/buttons lock). The remaining §8 lines (EN/DE A/B transcript,
    installable `tauri build` bundle, README) belong to the whole-app
    definition-of-done and other phases, not Phase 8, and are left un-ticked.
- **Green gate**
  - `cargo build --examples`: clean (both new examples compile warning-free).
  - `cargo test --lib`: 106/106 (unchanged — the check is the live run, not a
    new unit test).
  - `npm test`: 12 passed; `npm run build`: clean (frontend untouched).
  - Python parity trio: 93 passed, 1 skipped (the live-camera test).
  - **Live device check: green** — read + one verified write + verified-unchanged
    reject path, all against the real camera.
- **Issues + time**
  1. **The "camera unreachable" signal was misleading.** Python's live test
     skips even though the camera is up, because its `setdefault` defaults the
     URL to `127.0.0.1:9` for bare-clone determinism and that wins over the
     real `.env`. I confirmed liveness with an independent probe before deciding
     to run the live flow, rather than trusting the skip to mean "no camera".
  2. **First live run hit the `created_at` parity gate** (approve resolved to
     `rejected`). Good news: it proved the gate works against a real device and
     it's the correct parity behaviour. I made the flow's payloads carry a
     timestamp instead of weakening the gate.
  3. **Chose a net-zero write deliberately.** The one real write this check
     performs reapplies area 1's already-current `enable=1`, so the after-read is
     guaranteed to equal the before-read even though a merged full-field write
     genuinely happened and was verified. That keeps the live check reversible
     while still exercising `execute_plan` → verify → reject exactly as the app
     does.
  4. **Time taken:** 2026-11-01 ~06:30 → ~08:20 HKT (≈ 2 h active, incl. the
     two live runs, the gate-finding, two examples, docs, and gate trio).
- **Difficulty read:** the code was the easy part — the interesting engineering
  was *proving the live path without a fixture* and doing it **reversibly**.
  The two live examples are the reusable artifact: they turn "run the approval
  flow on my camera" into `cargo run --example live_camera_flow`, and the
  distinct exit codes make any future regression on real hardware point at the
  exact invariant that moved. The `created_at` finding was a bonus: a parity
  edge that is correct-by-construction and was only ever reachable by speaking
  to a real device.

### Phase 9 — Codebase RAG tools

### Step 1 — `core/codebase.rs` (load, embed, rank, context) ✅ DONE 2026-11-02

- **Delivered**
  - `LlmClient::embed(input)` (llm.rs): the single missing piece for the RAG
    layer. `POST {LLM_BASE_URL}/embeddings` with the OpenAI body
    `{model, input}`, reads `data[0].embedding`, and reuses `complete`'s exact
    `Unreachable` / `Api` error mapping — so a dead Ollama or a shaped-wrong
    body is a typed, readable error, never a panic (parity with the Phase-4
    LLM-error UX).
  - `core/codebase.rs`, the Tauri-free port of `instar_wiki_agent/codebase.py`:
    - `load_index` — reads the **static artifact**
      `CODE_DB_DIR/code_index.json` (the `instar.codeindex` v1 file with
      `chunks[]` + parallel `vectors[]`). No Chroma, no SQLite, no HNSW.
      A missing file yields the exact Python
      `"Codebase index not found at {dir}. Build it with `python
      scripts/build_code_db.py` (needs Ollama with the model '{model}')."`
    - `search_code` — the `k < 1 → "limit must be >= 1, got {k}"` gate first,
      then embed the query, then a hand-rolled cosine over the in-memory
      vectors (~621 × 1024-f) and return the top-k
      `{source, chunk_index, start_index, snippet}`. Deliberately **no
      `ndarray`** — the dot product is a loop.
    - `get_code_context` — resolves the file (stored `absolute_path` first,
      then `CODE_ASSETS_DIR/source`), then emits one of three shapes, each an
      exact port of the Python:
      * stored `enclosing` span → `lines[start_line-1..end_line]` under the
        `# Full block ({kind}: {name}) in {file}` header (the span is
        precomputed into the artifact by the same `enclosing_span` code the
        Python runtime runs — so **no AST was ported**);
      * null span → the `±800` character window under `# Context window around
        offset {n} in {file}`;
      * null offset → the `# First 12000 chars of {file} (chunk offset not
        available)` module header.
    Every body is capped at 12,000 **characters** (never bytes) with
    `# ... [truncated]`, mirroring Python's `str` indexing.
  - 10 new tests, mirroring `tests/test_codebase.py`:
    the no-crash matrix (limit<1, missing index, missing chunk, missing source
    file, embeddings endpoint down) and the span/window/offset-zero/offset-
    missing cluster, plus a wiremock-backed cosine-ranking test that pins the
    hit **shape** and the **ordering** (fully-aligned chunk tops a
    half-aligned one, which tops an orthogonal one).
- **Green gate**
  - `cargo test --lib`: **116/116** (was 106; +10 codebase).
  - `cargo clippy --lib`: zero lints in `codebase.rs`; pre-existing lints in
    `agent.rs` / `commands.rs` etc. left untouched (out of scope this step).
  - `cargo build --examples`: clean.
  - `npm test`: 12/12; `npm run build`: clean (frontend untouched).
  - Python parity trio: 93 passed, 1 skipped (the live-camera test).
- **Issues + time**
  1. **`search_code` is async** (it embeds over the network) while
     `get_code_context` is sync (pure disk). That asymmetry is intentional and
     matches the Python split (network in `search_code`, file reads in
     `get_code_context`); the two sync tests that touch the async path are
     `#[tokio::test]` so `.await` is explicit.
  2. **A pre-existing `unused_mut` warning in an Phase-8 `agent.rs` test
     surfaced in the build output.** I did not touch it — it's unrelated to
     this step and I don't want to muddy the diff with another phase's test
     cleanup. Flagging it so it isn't lost.
  3. **Time taken:** 2026-11-02 ~01:00 → ~01:25 HKT (≈ 25 min: one embedded
     method, one focused module, ten tests, three gates, docs).
- **Difficulty read:** small surface, real parity surface. The trap was treating
  this as "string slicing" — it's really **three different code shapes** chosen
  by a two-field tuple (`start_index` × `enclosing`), and each one has a
  different header, a different slice basis (bytes-vs-chars, line-vs-offset),
  and a different cap. Getting all four error strings and the 12k cap
  character-accurate was the whole job. The clean part was that the artifact
  already carried the `enclosing` span, so the one thing that would have been
  a real port (a Python AST) turned out to be a read.

### Step 2 — tool wiring + two-step turn + live A/B ✅ DONE 2026-11-02

- **Delivered**
  - `core/agent.rs`: wired the two codebase tools into the ReAct loop.
    * dispatch arms `search_codebase` (args `query` + `limit`, default 5) and
      `get_code_context` (args `source` + `chunk_index`, default 0);
    * `search_codebase` (async): error → compact `{"ok": false, "error": …}`
      (new `tool_error` helper, shared with the device tools), no hits →
      `No code sections found for: {query}`, hits → pretty
      `{"ok": true, "results": […]}` (the Python `indent=2` success shape);
    * `get_code_context` (sync): ok → the **raw** context string (not JSON),
      error → compact `{"ok": false, …}`;
    * `search_codebase_schema()` + `get_code_context_schema()` with the exact
      Python argument names; the per-invocation tool array is now the six tools
      in Python order, and both tool-name asserts were updated to match.
  - Scripted-LLM two-step turn test
    `run_loop_two_stage_codebase_search_then_context`: `search_codebase` →
    `get_code_context` (same `source` + `chunk_index`) → a final answer that
    cites `worker.py`; asserts the six-message transcript, the stage-1 pretty
    JSON echoing `source` + `chunk_index`, the stage-2 raw full-function text
    (not JSON), and exactly one embeddings call.
  - Live A/B harness (Ollama, real embeddings): `tests/live_codebase_ab.py`
    (Python half) + `…/examples/live_codebase_ab.rs` (Rust half) + the
    `tests/run_codebase_ab.sh` driver that runs both, diffs the **deterministic**
    tool layer, and assembles `tests/ab_codebase_transcript.md`.
- **Green gate**
  - `cargo test --lib`: **117/117** (was 116; +1 two-step turn test).
  - `cargo clippy --lib`: clean for the new `agent.rs` code; the 3 pre-existing
    `if`-collapse lints in `agent_step` left untouched (out of scope).
  - `cargo build --examples`: clean (new `live_codebase_ab` example builds).
  - `npm test`: 12/12; `npm run build`: clean (frontend untouched).
  - Python parity trio: 93 passed, 1 skipped.
  - **Live A/B: PASS.** For *"how are object detection events queued and
    processed by the worker"*: stage-1 **top-k identical**
    (`start_watchdog.py#6, start_watchdog.py#1, run_od_model_server.py#8,
    start_watchdog.py#0, cloud_pipeline/_detector.py#0`) and stage-2 **top
    function byte-identical** (8343 bytes, `# Full block (ClassDef:
    EventDetector) in start_watchdog.py`). Both halves returned `LIVE_AB_OK`.
- **Issues + time**
  1. **Python reads Chroma, Rust reads `code_index.json`.** For top-k to match,
     both artifacts must carry the same vectors and the same precomputed
     `enclosing` span. They do — the Python export writes both from the same
     `enclosing_span` over the same source files, and both halves hit the same
     Ollama `/v1/embeddings`. So the "two backends" only changes how a store is
     *opened*, not what a query *returns*.
  2. **Formatting trap caught by the A/B:** an early Rust example printed a JSON
     string with `format!("{}", value)`, which serializes it with quotes —
     producing `"file.py"#6` instead of `file.py#6` and a *spurious* top-k
     "mismatch." Fixed at the source (`.as_str()`) and the rediff came back
     clean. Cheap reminder that the A/B compares *printed* bytes, so the
     renderer has to be honest.
  3. **Time taken:** 2026-11-02 ~03:40 → ~04:40 HKT (≈ 60 min: dispatch arms +
     two tool methods + two schemas, one scripted turn, two A/B halves + driver,
     the live run, docs).
- **Difficulty read:** the tool wiring was the easy, mostly-mechanical half.
  The live A/B is what makes it real, and it paid off exactly where expected —
  it caught a *display* bug (quoted JSON) that a unit test never would, because
  the unit tests parse the JSON rather than the printed bytes. Comparing two real
  implementations against one real embedding server means I can state the
  deterministic parity with a saved transcript and two empty `diff`s instead of
  a hand-waved "it looks the same."

### Step 3 — close: checklist + README + gate ✅ DONE 2026-11-02

- **Delivered**
  - No code: the close step folds up the docs and re-runs the gate. The whole
    Phase 9 code surface is Steps 1–2 above.
  - `rust_migration.md` §8: added + ticked the three Phase 9 acceptance lines
    (two-stage tool wiring + arg/error parity, the no-crash matrix, the live
    A/B top-k + top-block parity) alongside the Phase 8 camera lines.
  - README: fixed the stale "camera + codebase not yet in the Rust engine"
    note (both are now ported — Phase 8 + Phase 9); the codebase tools and
    the `CODE_*` keys were already documented and stay.
- **Green gate** (re-run at close)
  - `cargo test --lib`: **117/117**; `cargo clippy --lib`: clean (new code);
    `cargo build --examples`: clean.
  - `npm test`: 12/12; `npm run build`: clean.
  - Python parity trio: 93 passed, 1 skipped.
  - Live A/B: `LIVE_AB_PARITY: PASS` (top-k + 8343-byte top function identical).
- **Issues + time**
  - One honest line I did **not** tick in §8's "definition of done":
    `tauri build` → installable bundle. That item is real work, not a
    placeholder — but this sandbox has no release-bundle toolchain, so I won't
    claim a bundle I haven't produced. Every engine / UI / parity gate that
    *can* run here is green.
  - Time taken: 2026-11-02 ~04:40 → ~05:05 HKT (≈ 25 min: checklist, README
    fix, close write-up, final gate re-run).
- **Difficulty read:** the lightest "step" of the phase — and that's the
  signal that Steps 1–2 were well-scoped. The two genuinely-hard parts
  (the span-slice/12k-cap parity and the live A/B) were already earned, so a
  close that only needed "tick the boxes and say so out loud" was the shape we
  wanted.
- **Phase 9 complete.** All of Phases 0–9 of the Rust migration plan are now
  done. Every gate that runs in this environment is green, and
  `tests/ab_codebase_transcript.md` is the standing proof for the codebase
  tools.

---

## Phase 10 — Bug closeout: the live camera write + the offline icons ✅ DONE 2026-11-02

Two live-app bugs, both fixed and verified against the **real camera**
(`192.168.2.224`), not just mocks.

### Bug A — camera SET "succeeded" but never landed (severity: high)

**Symptom (user-reported).** Approve a plan in the shipped app; the report
says "applied"; the read-back shows the value unchanged; nothing sticks.

**Root cause — proven on the live device, not inferred:** the camera's CGI
handler requires `cmd` to be the **first** query parameter. The exact same
bytes with `cmd` first → `response="200"` + value applied; with `cmd`
mid-query (as Rust's `BTreeMap` param order emitted, alphabetically) → the
camera answers **HTTP 200** with body `cmd=""; response="301";` and
silently applies nothing. Proof chain in `/tmp/opencode/`:
`captured_requests.txt` (byte-level capture: wiremock-logged curl vs app
request — encoding, method, credentials identical; only param **order**
differs) and live A/B curls against the camera.

Two sins compounded:
1. **Rust-only regression** — `build_write` collected params into a
   `BTreeMap`, producing alphabetical wire order (`area=4&cmd=setmdattr&…`).
   Python never had this bug: `_build_write` inserts `cmd` first and
   `urlencode` preserves dict order.
2. **Parity hole on both sides** — `device_request` treated *HTTP 200 +
   non-empty body* as success, so the `response="301"` refusal body was
   reported as `applied: true` and the read-back "failed" with only a
   confusing warning. Wiremock never caught it: every mock returned
   hand-crafted `response="ok"`/`response="200"` bodies.
3. **False-positive live check** — Step 7's `live_camera_flow.rs` wrote
   area 1 `enable 1→1`: a **net-zero** write, which a refused write
   indistinguishably leaves unchanged. Its green was luck, not proof.

**Fix.**
- `camera.rs` — `build_write` now returns **ordered** `WriteParams = Vec<
  (String, String)>` mirroring Python's dict insertion order 1:1: `cmd` →
  key → registered fields present in the current read → overrides
  (update-in-place / append, `params.update()` parity). Phase-2 pass-through
  simplified accordingly.
- `camera.rs` + `camera.py` (parity, both sides) — `device_request` /
  `_device_request` now reject any body whose `response="…"` line is not
  `200`: `Device rejected the request (response='301')`. A refused write
  can never report `applied: true` again.
- Wiremock write bodies in `camera.rs`/`agent.rs`/`approvals.rs` swapped to
  the **real** camera shape (`response="200"`); the refusal regression test
  pins the real refusal shape (`cmd="";\nresponse="301";`, wire-captured).
- New tests: `execute_plan_surfaces_a_camera_refused_write` (Rust) +
  `test_device_request_treats_a_refusal_body_as_failure` (Python);
  `build_write_group_puts_cmd_before_the_key_in_wire_order` (the `area`
  sorts-before-`cmd` case the original bug tripped on); `cmd`-first
  assertions added to both golden write tests (map equality is order-blind —
  the wire order is now asserted separately).
- **`examples/live_camera_write.rs` (new, kept)** — the permanent live write
  check the suite was missing: `park → resolve("approve") → execute_plan →
  read-back`, a **real 1→0 value change** against the device.
  `live_camera_flow.rs` remains for the net-zero/gate semantics; this one is
  the write proof.

**Live verification (the real device, post-fix).**
`cargo run --example live_camera_write` with the repo `.env`:
BEFORE `enable[4]="1"` → approve report `ok: true, applied: true,
verified: true` → AFTER `enable[4]="0"` — **the write landed and survived
the read-back**, exit 0 `LIVE_WRITE_OK`. (Side effect: the camera is now in
the requested end-state — areas 1 & 4 disabled, all eight read back.)

### Bug B — approve/reject thumb icons rendered as oversized text

**Root cause.** The icons are **Material Symbols Rounded ligatures** — an
external Google webfont (`fonts.googleapis.com`) linked in `index.html`.
In the offline Tauri shell the font never loads, so the ligature words
(`thumbs_up`, …) render as oversized raw text.

**Fix (no external dependencies, renders everywhere).**
- All 14 icon sites across `ApprovalPanel` / `Header` / `Composer` /
  `StatusCue` now use **native emoji or text glyphs**: 👍 👎, 📹 🌐 ↻, ➤,
  🧠 🔍 🔄 🚫 📋 ✓ ⚠ 💬. Text glyphs (`↻ ➤ ✓ ⚠`) keep the existing
  `color:` theming (they inherit currentColor); emoji bring their own.
- `theme.css`: all six `.material-symbols-rounded` rules (base + five
  context sizes) are now a single honest `.icon` rule (size/nowrap/
  `user-select: none` only — the webfont variation-settings boilerplate is
  gone).
- `index.html`: the three Google Fonts links removed. `npm run build` →
  `dist/index.html` is 0.78 kB and `dist/` contains **zero** references to
  `googleapis`/`gstatic`/`Material`.

### Green gate (re-run at close)

- `cargo test --lib`: **119/119** (117 baseline + the two new regression
  tests; the flat `build_write` unit test was rewritten in ordered form).
  No warnings.
- `npm test`: **12/12**; `npm run build`: clean; dist external-ref scan:
  clean.
- Python: **102 passed, 1 skipped** (101 baseline + the new refusal-body
  test).
- Live: `live_camera_write` → `LIVE_WRITE_OK` against the real camera.

### Issues + honest notes

- One more false-positive in the wild to remember: the **net-zero write**
  live check (1→1) can never detect a refused write, because a refusal
  leaves state unchanged. Any future live camera test must move a value.
- The camera's `response="301"`-on-refusal protocol quirk is now a pinned
  contract on **both** stacks — including the Python app, which never hit
  the bug but could have reported the same phantom success on any future
  refusal shape.
- Time taken: 2026-11-02 ~06:00 → ~17:00 HKT (diagnosis dominant — live
  capture + A/B curls; fixes themselves were small once the root cause was
  proven).
- **Phase 10 complete.** Shipped app now: writes that say "applied"
  actually applied (verified live), icons that actually render (verified by
  construction + build), and a live write check in the toolbox for the next
  time it matters.
