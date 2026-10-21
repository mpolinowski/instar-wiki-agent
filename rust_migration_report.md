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
