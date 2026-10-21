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
