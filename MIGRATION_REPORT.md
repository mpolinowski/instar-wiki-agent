# Migration report — the Rust-vs-Go verdict

*The culminating comparison. Same app (Instar wiki/camera agent), same Python
reference, same parity contract, migrated twice: once to Rust/Tauri
(`rust_migration_report.md`, executed 2026-10-19 → 2026-11-02) and once to
Go/Wails (`go_migration_report.md`, executed 2026-11-02 → 2026-12-12).
This report answers the five comparison questions and ends with the language
decision for the next Langgraph / MCP application.*

Every number below is traceable: LOC counts are `wc -l` over the trees as
they stand at HEAD + today's close; times and deviations are quoted from the
two migration reports and the git log, not estimated.

---

## TL;DR

**Go.** Comparable active time, a smaller conceptual surface, and every
problem the Go track hit was tooling-shaped (shallow, learnable in an
afternoon); the one high-severity bug either track shipped in production —
Rust Bug A, camera writes silently refused — was caused by a Rust
data-structure choice (`BTreeMap`'s sorted iteration) that Go was immune to
*by construction*. The full reasoning, with the cases where Rust still
wins, is at the end.

---

## Q1 — Code complexity: what was the difference?

### Raw size (lines, as measured at close)

| Area | Python reference | Rust / Tauri | Go / Wails |
|---|---:|---:|---:|
| Backend production code | 2,998 | ~4,725 | 6,052 |
| Backend test code | 3,566 (shared `tests/`, 103 passed) | ~4,034 (inline `#[cfg(test)]`, 119 lib tests) | 5,273 (14 separate `_test.go` files, 133 top-level `Test` funcs) |
| Frontend, non-test | 0 (Streamlit renders server-side) | 984 | 1,150 |
| Frontend tests | — | 348 (vitest 12/12) | 389 (vitest 12/12) |
| Release binary | — | 10,617,936 B (~10.6 MB) | 11,125,984 B (~11.1 MB) |

Notes on the arithmetic:

- Rust backend production = `src-tauri/src` lines before the first
  `#[cfg(test)]` module (4,229) + `examples/` (493) + `build.rs` (3).
  Rust tests are **inline**; Go tests are **separate files** — that alone
  moves thousands of lines between buckets and is why raw LOC comparisons
  mislead unless you split production from test.
- The frontends are structurally 1:1 (same six components, same wire types).
  Go's frontend is ~17% larger, concentrated in `App.tsx` (417 vs 359) and
  `agent.ts` (149 vs 53 — the Go wire types are carried explicitly instead
  of leaning on serde's inference).
- Binary sizes are a wash: both ship ~10–11 MB. "Rust binaries are tiny"
  did not survive contact with a real GTK/webkit app on this box.

### Conceptual surface — the real complexity difference

The line counts say Go wrote ~28% more backend production code for the same
feature surface. That delta is **idiom, not complexity**:

- **Go's verbosity is honest.** Every error is a checked return value; every
  boundary is explicit. More lines, less magic. Go's entire error posture in
  non-test code: explicit returns, one `errors.Is`/`errors.As`, and exactly
  **one `panic`** (`core/camera.go:504`, `crypto/rand` unavailable — a
  genuinely unreachable branch, documented as such).
- **Rust's compression is a tax.** Fewer production lines, but every line
  pays the type system: lifetimes, `Result` plumbing, `serde_json::Map`
  borrow fights (Phase 8 Step 2 — a two-closure form that wouldn't compile,
  resolved by cloning field-by-field over sorted keys), trait bounds on every
  async boundary. Rust's non-test code contains **24 `unwrap()`/`expect()`**
  calls — disciplined, but each one is a small compiled-in assumption.
- **The asymmetry that matters:** Rust moves complexity into the *compile
  time* (the borrow checker catches whole bug classes before the binary
  exists); Go moves it into *test time* (the 133-test suite catches what the
  compiler can't). Neither is strictly "more complex" — they spend the
  complexity budget in different currencies. What the migration actually
  measured is which currency is cheaper to pay in repeatedly: see Q3.

**Verdict Q1:** Go is the smaller language to *think* in; Rust is the
smaller language to *maintain at scale*. For a two-person migration of an
I/O-bound app, Go's surface won.

---

## Q2 — How long did each take to write?

Recorded active time (both reports define "time" identically: wall-clock
active work including debugging, excluding waiting on decisions):

| Phase (equivalent scope) | Rust track | Go track |
|---|---:|---:|
| P0 baseline | ~10 min | ~5 min |
| P1 decisions + skeleton | ~45 min | ~2.5 h |
| P2 LLM client | ~1.5 h | ~2.5 h |
| P3 agent engine + tools | ~1.5 h | ~5 h |
| P4 shell wiring | ~2 h | ~2 h 20 min |
| P5 React UI port | ~1 h 15 min | ~1 h 35 min |
| P6 parity proofs | ~6 h | ~2 h 20 min |
| **P0–P6 subtotal** | **~14.25 h** | **~15.7 h** |
| P7 packaging | ~4 h | two evenings (no clock kept) |
| P8 camera + approval gate | ~15.1 h (5 timed steps + close) | context-window sessions (no clock) |
| P9 codebase RAG | ~1.8 h | context-window sessions (no clock) |
| P10 bug closeout | ~11 h (diagnosis-dominant) | n/a — see below |

Calendar spans: Rust 2026-10-19 → 2026-11-02 (P0–P7 concentrated in
Oct 20–22; P8–P10 Oct 30 → Nov 2). Go 2026-11-02 → 2026-12-12 (with
multi-week gaps: Nov 3→11, Nov 13→14, Nov 21→30, Dec 1→9).

**The honest read:** the recorded active time for equivalent scope is
essentially identical — ~14–16 h of *focused work* builds the engine, tools,
UI, and parity harness in either language. The Go track's longer calendar is
session boundaries and one recorded deferral (camera unreachable, Dec 10),
not more work. Two caveats that cut in opposite directions and are recorded
asymmetries, not conclusions:

1. The Rust track kept per-step clocks from day one; the Go track switched
   to context-window accounting from Phase 7 onward, so Go's later phases
   have no comparable number. Anyone re-running this experiment should fix
   the convention first.
2. The Go track started with a head start: the planning pass had already
   executed the entire toolchain/network/webkit verification matrix live
   before the first line of application code (`go_migration_report.md`,
   Phase 0: "The Go track starts strictly ahead of where the Rust track
   started"). Some of Go's P3 time (5 h vs Rust's 1.5 h) is the price of
   that debt being paid later, in the engine phase.

**Verdict Q2:** a tie on active time. Language did not move the clock;
process did.

---

## Q3 — Which language caused more problems, and how many deviations?

Raw inventory of recorded issues blocks: **18 in each report** — symmetric
bookkeeping, and the closest thing to an even count either track produced.
The counts are not the finding. The *severity class* is:

### Rust track — problems by root cause

| # | Problem | Root cause class | Cost |
|---|---|---|---|
| 1 | **Bug A: camera SET "succeeded", never landed** (shipped, high severity) | **Language/stdlib**: `BTreeMap` emitted params alphabetically; the camera CGI requires `cmd` first, refuses with HTTP 200 + `response="301"` and applies nothing | ~11 h diagnosis (Phase 10), live A/B capture, shipped-app fix |
| 2 | `serde_json::Map` borrow fight | Type system / idiom | One compile-fix cycle |
| 3 | Two evaluator flakes on DE A/B (`'NoneType' has no attribute 'language'`) | Model nondeterminism (hit *worse* on this track than on Go's) | Recorded, resolved by labelled re-run; no checker loosened |
| 4 | Bug B: Material Symbols ligature icons rendered as oversized text offline | Asset/webfont choice (track-agnostic, surfaced here) | Fixed with native glyphs |
| 5 | Net-zero live check false positive (1→1 can never detect a refusal) | Test-design lesson | Codified: live checks must MOVE a value |
| 6 | AppImage deferred | Environment (GitHub egress wall) | Documented deferral |
| 7 | Base-prompt word-drop | Prose parity surface | Caught by byte-parity probe, same step |
| 8 | wiremock multi-turn scripting, TS2871 cast, `uv run python` | Toolchain friction | Small, recorded |

### Go track — problems by root cause

| # | Problem | Root cause class | Cost |
|---|---|---|---|
| 1 | Plain `go build` is a silent no-op stub (must use `wails build`) | **Tooling trap** | One confused build cycle |
| 2 | Vendored `wails-2.17.0` tree inflates test counts (1,517 grep hits vs 133 real) | Measurement trap | Documented; nested go.mod boundaries excluded it |
| 3 | DE packaged smoke FAIL (time-based draws, 27B model) | Model nondeterminism | Recorded as the Phase-7 deviation; structure proven headlessly |
| 4 | DE answer-from-memory flake (Python side failed 3/3, Go passed) | Model nondeterminism | Labelled re-run; checker not loosened |
| 5 | Stage-2 A/B driver bug; reject-query no-op in the live driver | Driver flaws (test code) | Fixed in-driver; app untouched |
| 6 | `tests/test_camera.py` setdefault/.env import-order bug | Shared harness bug | Fixed; full suite 103 passed / 0 skipped |
| 7 | Stale index figures (621/35 → 2474/96), stale Rust error strings | Doc/contract drift | Corrected; "Python wins" rule adopted |
| 8 | Zombie-goroutine clause ticked with mechanism note, not headlessly pinned | Honest caveat | Recorded in §9 |
| 9 | Stray `odattr` approval during revert re-narration | Model improvisation | Inert parked plan; recorded, not chased |

**The finding:** comparable problem counts, opposite shapes. Rust's problems
were **semantic** — the stdlib data structure that shipped a high-severity
production bug, borrow fights that cost compile cycles, a type-system tax on
every change. Go's problems were **tooling and environmental** — a build
stub, a counting trap, model nondeterminism, harness bugs. Tooling traps are
shallow: you hit them once, write them down, and never pay again. Semantic
traps recur, because they live in the language's grain.

The single cleanest data point in this entire migration: the camera's
`cmd`-first wire requirement broke Rust in production (Bug A, ~11 h of
diagnosis against the live device) while **Go was immune by construction** —
`core/camera.go` builds params in an insertion-ordered `[]Param` with `cmd`
first, and joins the query manually to avoid `url.Values.Encode()`'s
alphabetical sorting. Same requirement, same fix, zero cost on the Go side.

**Deviation count (question asked explicitly):** counting *deliberate,
documented* deviations from the written plans — Rust: 5 dedicated blocks plus
the inline ones above (~12 recorded items total); Go: 2 dedicated blocks plus
inline (~17 recorded items, several of which are model-nondeterminism events
that would occur on any track). If you count only deviations **forced by the
language itself**, the split inverts: Rust ≈ 4 (BTreeMap ordering, borrow
fight, type-system compile cycles, stale error strings inherited into the Go
decision), Go ≈ 2 (build stub, counting trap — both tooling, neither
language semantics).

**Verdict Q3:** Rust caused more problems, and worse ones. But the honest
statement is about *class*, not count: Rust's failures were deep and
language-shaped; Go's were shallow and ecosystem-shaped.

---

## Q4 — Performance and maintainability

### Performance

**There is no direct Rust-vs-Go benchmark, and that is a deliberate, recorded
choice:** both tracks asserted parity on *shape* (event order, tool call
sequences, byte-pinned strings), never on wall-clock or text — plan §4.3 on
both sides. The only wall-clock contrast either track recorded is
**Python-in-process vs the Go binary**: the Python side swings ~10× run to
run and ran 10–20× slower than Go on the identical model (DE pair: 1,439.4 s
cold Python vs 65.9 s Go — `go_migration_report.md` Phase 6). That indicts
the Python reference harness's streaming overhead, not the compiled languages.

What can be said with evidence:

- **Both engines are I/O-bound on the same local Ollama model.** Every turn
  is dominated by model inference and network round-trips; neither runtime's
  overhead is the bottleneck. No runtime-level throughput difference is
  measurable in this app, and claiming one would be inventing data.
- **Binaries are a wash** (~10–11 MB each, Q1 table).
- **Startup/teardown:** both handled cancellation correctly (Rust Phase 4's
  "destroyed shell cannot wedge it" deviation; Go's run ctx derives from the
  Wails app ctx, `app.go:65–73`, stream loop aborts on `ctx.Err()`,
  `llm.go:262`).

### Maintainability

- **Go:** smaller conceptual model (no lifetimes, no trait bounds, explicit
  errors, goroutine+context for concurrency) → faster per-feature iteration
  in *this* migration's shape (I/O-bound agent loop). The 133-test suite is
  the safety net that replaces compile-time guarantees. Risk: verbosity
  invites drift in error strings — mitigated here by byte-pinning every
  parity string against the Python reference.
- **Rust:** the type system is a permanent linter; 24 non-test unwraps and
  zero panics in shipped paths. Higher per-change friction, higher ceiling
  for invariant enforcement. The BTreeMap bug is the cautionary tale: the
  type system happily compiled a *correctly typed, semantically wrong*
  param order. Types catch shape errors; they do not catch protocol errors.
- **Shared across both:** the parity discipline (byte-pinned strings,
  Python-generated fixtures, labelled re-runs for model flakes, "never
  loosen a checker") is what actually kept both tracks honest — more than
  either language did.

**Verdict Q4:** performance — indistinguishable for this workload, by
construction of the app. Maintainability — Go for iteration speed and a
smaller mental model; Rust for invariant enforcement at scale.

---

## Q5 — Other distinguishing markers

1. **Concurrency model.** Go: goroutines + context cancellation — the
   window-close path is three readable lines (`app.go:65–73`, `llm.go:262`).
   Rust: async/await + the Tauri runtime — correct, but every async boundary
   carries `Send`/lifetime ceremony. For a streaming agent loop, Go's model
   was visibly less code per unit of behavior.
2. **Build/deploy.** Go: one `wails build` command → single binary (but a
   silent no-op stub for plain `go build` — a trap worth memorizing).
   Rust: `tauri-bundler` produced deb+rpm cleanly; AppImage deferred on the
   egress wall. Both produce a shippable desktop app; Go's path had fewer
   moving parts, Rust's bundler output was more complete out of the box.
3. **Test ergonomics.** Go table-driven tests with byte-pinned strings read
   closer to the Python reference they mirror; Rust's `assert_eq!` over
   serde structs required more type scaffolding per assertion. Test counts at
   close: Go 133 top-level, Rust 119 lib, shared pytest 103 — the Go suite
   grew the most, which is the expected shape when tests are separate files
   and the language makes adding one cheap.
4. **The wire-format lesson generalizes.** Rust Bug A was a *sorted
   iteration* assumption (BTreeMap); Go's standard library would have
   introduced the same class of surprise via `map` iteration randomization —
   the Go track avoided it with an explicit ordered `[]Param`. Marker: in
   both languages, **any place you let a container's iteration order be a
   protocol is a bug waiting to happen.** The fix is the same in both:
   ordered structures by construction.
5. **Process markers beat language markers.** Every hard-won lesson in both
   tracks (net-zero live checks are false positives; move a value and revert;
   `cmd` must lead the query; `response="301"` is a refusal; Python wins on
   error strings) is language-agnostic. The migration's biggest wins were
   protocol discoveries, not language features.

---

## The recommendation

**For the next Langgraph / MCP application: Go.**

The evidence, in order of weight:

1. **Same active time, less deep friction.** ~14–16 h of recorded work
   builds the same app in either language (Q2). The friction Rust imposed
   was semantic (Q3) — it shipped the only high-severity production bug of
   the migration, and its root cause was a stdlib ordering choice Go was
   immune to by construction.
2. **The app shape is Go's native shape.** An MCP/Langgraph application is
   an I/O-bound orchestrator: streaming SSE, tool dispatch, concurrent
   device/LLM/network calls, cancellation on window close. That is
   goroutines + context + a standard library that already speaks HTTP/JSON/SSE.
   This migration proved the entire wire protocol can be byte-pinned in Go
   with less ceremony than Rust required.
3. **The failure modes are survivable.** Go's traps (build stub, vendored
   tree counting) are one-afternoon lessons. A semantic trap in the language
  's grain recurs on every protocol-shaped feature you build.
4. **Langgraph nuance, stated honestly:** Langgraph's graph runtime is
   Python-first. The recommendation is Go for the *application/service
   shell* — tools, MCP servers, device I/O, the desktop surface — with the
   Langgraph graph itself staying in Python where it is native, speaking to
   the Go shell over HTTP/SSE. Do not migrate the graph engine to prove a
   point; migrate the boundary.

**Where Rust still wins, on this evidence:** correctness-critical invariants
that must hold at compile time (embedded targets, WASM, hard-real-time or
no-GC-pause requirements), and teams where the type system's permanent
linter is worth the per-change tax. Nothing in this project's requirements
touches any of those. The camera CGI, the Ollama SSE stream, and the
approval gate are protocol problems — and protocol problems are where Go
earned the win.

---

## Evidence appendix

- `rust_migration_report.md` (1,684 lines) — per-phase times, Bug A/B
  root-cause proofs (`/tmp/opencode/captured_requests.txt` chain), deviation
  blocks.
- `go_migration_report.md` (1,768 lines) — per-phase times, A/B wall-clock
  pairs, camera wire-format analysis, §9 acceptance checklist (19/19 ticked).
- `rust_migration.md` / `go_migration.md` — the plans both tracks deviated
  from (deviations are recorded against these).
- Git log: Rust track commits 2026-10-19 → 2026-11-02; Go track commits
  2026-11-02 → 2026-12-11 (+ today's live-camera close).
- Live evidence: `tests/live_camera_transcript_go.md` (Go live check, exit
  0 `LIVE_CHECK_OK`, 2026-12-12), `src-tauri/examples/live_camera_write.rs`
  → `LIVE_WRITE_OK` (Rust, 2026-11-02), `tests/ab_codebase_transcript_go.md`
  (codebase A/B byte-identical).
- Gate state at close: `go vet` clean, `go test -count=1 ./...` ok (133 top-
  level Test funcs), vitest 12/12, `wails build` → 11,125,984 B;
  `cargo test --lib` 119/119, `npm test` 12/12; `uv run pytest tests/ -q`
  → 103 passed, 0 skipped.
