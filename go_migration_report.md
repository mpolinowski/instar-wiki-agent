# Go migration report — Python/Streamlit → Go/Wails

*Companion to `go_migration.md`. Each phase/step records: what was done,
issues hit and how they were fixed, wall-clock time taken, and a running
difficulty read-out. The goal is to measure the cost of migrating this app so
the same app can be compared against the Rust/Tauri track
(`rust_migration_report.md`) and a language can be chosen for production.*

Timing note: "time" = wall-clock time the migration work was active in that
phase (includes debugging and fix iteration, excludes waiting on user
decisions). Model calls to local Ollama count since they are part of the work.

Every phase closes with: green gate → plan ticked → report entry → commit.

---

## Phase 0 — Baseline & toolchain

- **Result:** all §2 baseline checks valid on the execution day:
  Go 1.27.3, Node 26.7.0, wails CLI 2.17.0 (bundled binary), GTK 3.24 +
  webkit2gtk-4.1 present, Ollama **v0.40.7** live at `localhost:11434` with
  both models the whole migration needs (`qwen3.8:latest`,
  `qwen3-embedding:0.6b` — the embeddings model matters for Phase 9).
- The optional step (capture reference transcripts) is closed by **reusing**
  the Python-side captures from 2026-10-20
  (`tests/reference_transcripts/python_en_2026-10-20.txt`,
  `python_de_2026-10-20.txt`). They are the ground truth for the Phase 6 A/B
  run; re-running them would add cost without new information, since the Go
  side is what changes, not the Python reference.
- **Issues:** none — the planning pass had already paid every baseline cost.
- **Time taken:** ~5 min (artifact + tool liveness checks; no build run —
  the §2 verification stands as-is).
- **Difficulty read:** trivial. The Go track starts strictly ahead of where
  the Rust track started, because the planning pass executed the entire
  toolchain + network + webkit verification matrix live before a line of
  application code existed.

## Phase 1 — Decisions & skeleton

- **Result:** both decision gates closed (framework = hand-rolled `core/`,
  dev loop = A: Vite HMR + `makeMockTransport`, full `wails build` as the
  integration check), and the IPC contract frozen end-to-end:
  `core/events.go` (event kinds/status codes/constructors),
  `app.go::StreamQuery(query string) error`, event name `wiki-agent/event`,
  `agent.ts` (`AgentEvent`, `Transport`, `makeMockTransport`, production vs
  mock selection via the Wails bridge probe). `core/` now holds config,
  events, messages, llm (client shell + error types), tools (both wiki
  schemas + tools), agent (state/assembly/stubs), http (shared fetcher).
  The `Greet` sample is gone from app.go, the UI, and the regenerated
  bindings.
- **Parity infrastructure landed early and already earned its keep:**
  `parity_test.go` runs the repo's `.venv/bin/python` and compares the Go
  constants against the **live Python package** on every `go test`: the
  three prompt constants, the evaluator prompt (extracted from
  `evaluator_node` source), both tool schemas against LangChain's actual
  `convert_to_openai_tool` output, the Python enum words, and the
  "phase-1 prompt is an exact prefix of Python's `_system_prompt`"
  invariant. `schema_test.go`/`events_test.go` byte-pin the same shapes
  offline. This is the tripwire the whole §4.4 "word-for-word" rule runs on.
- **Issues:**
  1. **The Rust track's tool schemas were NOT byte-exact with Python** —
     discovered by dumping the real wire bytes (`convert_to_openai_tool`):
     Rust flattened the description newlines, added per-property
     descriptions, and reworded "wiki page" → "wiki.instar.com page". The
     Go plan's rule points at Python, so Go matches **Python** (recorded as
     decision D4). Consequence: Go's tool schema deliberately differs from
     Rust's in exactly those spots — a documented, pinned divergence, not a
     bug.
  2. **Python's evaluator wire tool is different from both tracks'
     adaptations** (it sends the `model_schema` tool, 3 required fields, no
     `tool_choice`). Go takes the planned middle path: `set_language`
     mechanism (live-verified on `qwen3.8:latest` in Phase 0) + Python's
     exact enum words + Python's field description (D3).
  3. Mechanical Go pain, all cheap: a composite-literal-then-method-call
     needs parens; `json.CompactBytes` doesn't exist; and inside a Go
     backtick const the Python side's `"\n"` had to be written single-
     backslash (the parity test caught my `\\n` double-escape before it
     could ship — the tripwire working as designed).
- **Time taken:** ~2.5 h across two sessions (initial file writing in the
  previous window; today: schema ground-truthing against LangChain, fixing
  the tool/error types, tests, the two TS fixes, `wails build`, plan +
  report). `wails build` itself: 11.3 s.
- **Difficulty read:** easy-to-moderate. The real cost was NOT typing
  skeletons — it was the ~40 min of digging out what the Python app *actually
  sends* (docstring newlines matter! tool names matter! `model_schema`!)
  instead of trusting the Rust track's "verified" shapes. Verdict for the
  production comparison: Go's contract-surface cost is dominated by the same
  parity-archaeology the Rust track paid; Go's skeleton itself is the
  cheaper of the two to write (no serde derive boilerplate, but also no
  compile-time schema guarantees — which is why the test tripwire exists).

