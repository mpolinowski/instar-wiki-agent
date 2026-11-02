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


## Phase 2 — LLM client (complete + stream)

- **Result:** `core/llm.go` is the full Phase 2 surface: `Complete`
  (non-streaming, evaluator shape; 600 s cap = LangChain default) and `Stream`
  (SSE, agent shape; no hard deadline — cancellation via the caller's context).
  Both use the Rust-track's exact error strings (`Ollama unreachable at
  {base}: …`, `LLM API error: HTTP {status}: {body}`, `invalid SSE data`,
  `invalid completion body`, `missing choices[0].message`), so the A/B
  comparison can diff error text across tracks. New decision **D9**: sampling
  knobs are per-call `*float64` (nil ⇒ omitted from the wire body) — the
  evaluator sends `temperature:0` and **no top_p**, the chat client sends
  `temperature:0.6` + `top_p:0.95`, exactly matching the two distinct Python
  clients. Go's wire is thus *more* faithful to Python than Rust's unconditional
  `top_p`.
- **Test layer:** `core/llm_test.go` — 16 httptest tests, all green: full
  evaluator wire-body pin (byte compare; top_p asserted ABSENT), chat
  temp+top_p, tools + `tool_choice:"required"` forwarding, content-as-array
  joining, tool-call parsing + `{}` args default, 400 body verbatim,
  connection-refused typing, malformed body ×3, stream reassembly + `[DONE]`
  + `finish_reason`, fragmented tool_call `arguments` pass-through (raw
  fragments, same index — reassembly is Phase 3's job), CRLF / comment lines /
  trailing line without newline, a `data:` payload split across two flushed
  writes, malformed-data typed error, mid-stream Ollama error object.
  `core/llm_live_test.go` adds a skip-safe smoke against the REAL
  `qwen3.8:latest` (this machine's Ollama): Complete `"pong"`, Stream 13
  text bytes, 3.85 s — the doubles and the real wire agree on what matters.
- **Issues:**
  1. **Method declared without `()`:** I wrote `func (w wrappedMessage)
     message Message` (field syntax, not method syntax) — gofmt's diagnostics
     were baffling ("expected '(', found Message") while the region *looked*
     legal and brace-balance was zero. Root cause: one missing `()`. Locked
     in: Go method declarations always carry the empty parameter list.
  2. **Hand-rolled JSON test payloads — three separate failures, all in MY
     payloads, not the client:** off-by-one braces in the content-as-array
     response; the same off-by-one in the tool-fragment stream (extra `]`
     before `finish_reason`); and a missing escape in a *split* payload (two
     halves that don't concatenate to valid JSON). Even my python-generated
     fixer script had the same structural error the first time — the nested
     `function:{}` shape inside a tool_call chunk genuinely fights
     eyeballing. Standard now: generate test JSON payloads with
     `python3 -c 'import json; print(json.dumps(…))'` and paste, never type
     nested payloads by hand.
  3. **`%q` escaping in test failure output misled the diagnosis:** the client
     correctly emitted `y": "mqtt"}`, but the failure text showed `"y\":
     \"mqtt\"}"`, which I read as "client double-escaped". It wasn't — my
     ASSERTION expected a 4-char string with a stray quote instead of the
     12-char fragment. Don't eyeball-compare %q output against raw literals;
     `cat -A` the file.
  4. Minor Go ergonomics: slices only compare to nil
     (`reflect.DeepEqual` for the rest); a helper that calls `t.Errorf`
     must take `*testing.T`; `Stream` returns a single value; a nil `emit`
     can't be passed through a call site expecting `func(StreamChunk)`.
- **Time taken:** ~2.5 h in-session (client ~40 min; tests + debugging
  ~1 h 30 min, the JSON-payload saga is most of it; live smoke <1 min;
  plan/report/commit ~20 min).
- **Difficulty read:** low-to-moderate, with one genuinely fiddly sub-part.
  The client is boring stdlib and the Rust reference made porting nearly
  mechanical (same shapes, same strings). Real cost: (a) the per-call
  wire-parity archaeology — Python has TWO clients with different knob sets
  (D9) — and (b) SSE test fixtures, the one place in this app where
  hand-written JSON is actively dangerous. For the production comparison:
  Go's SSE surface needed no second attempt once payloads stopped being
  typed by eye; the Rust equivalent (serde per-payload deserialization)
  scores about level here — the difficulty lives in the fixtures, not the
  language.
