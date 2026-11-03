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

## Phase 3 — Agent engine + tools + live end-to-end
- **Date:** 2026-11-03
- **What shipped:** `core/evaluator.go` (3-attempt language step, exact
  retry/fallback/`RuntimeError` text), `core/agent.go` (`RunStream` —
  `status:thinking` → evaluator → ReAct loop → `done|error` — plus the
  per-chunk event rule and `dispatch` loop-back), `core/tools.go` (search
  ES mapping + scrape), `core/html.go` (x/net/html tokenizer port of the
  HTMLParser skip logic), `core/messages.go` (typed message assembly),
  `core/engine_test.go` (all 11 engine cases a)–k) with script LLM + HTTP
  doubles), `core/tools_test.go`, `core/schema_test.go` (byte pins),
  `core/parity_test.go` (live Python cross-check, extended to the FULL
  evaluator wire), `cmd/console` (exit harness).
- **Issues run into:**
  1. **Go ASI bite — `return (` across lines:** in test helpers, a
     `return\n(expr)` group got parsed as `return` + bare statement —
     "missing argument" errors at positions far from the cause. Fix:
     single-line returns for compound expressions; don't trust error
     positions, trust the line that's ACTUALLY named.
  2. **x/net/html API:** `Tokenizer.Tokenize()` doesn't exist in this Go
     toolchain — it's `Next()` + `Token()` (with `NextFragment()` for raw
     text). Read the doc, not the memory.
  3. **`floatPtr` redeclaration:** first pass declared it in evaluator.go;
     the canonical home is `core/agent.go` (next to `LlmOptions`). One
     definition, one owner.
  4. **`inspect.getsource` on a LangChain `StructuredTool`:** the parity
     test needs the FUNCTION source, so `.func` is required on the bound
     method, not the object. (Caught when the regex anchored against
     nothing.)
  5. **RuntimeError literal regex in `parity_test.go`:** the failure
     message contains apostrophes and parens; anchoring the regex on the
     full string matched nothing after a single-character drift. Fixed by
     comparing the constant directly against Python's literal string —
     regex is the wrong tool for byte-parity.
  6. **Non-int / negative `limit` divergence (documented, not fixed):**
     Python's `pydantic` rejects non-int and negative limits with a
     `ValidationError`; Go's `map[string]any` `args["limit"]` is `any`, so
     I clamp `<0 → 0` and let non-numeric pass through as the default
     (`5`). Both behaviors are reachable; the wire text differs. Pinned in
     `tools_test.go` with a comment pointing to this choice. Acceptable
     because the model is instructed to send an integer; not acceptable for
     a public API — noted for a future hardening pass.
  7. **`bindLanguage` named-return trap — the one REAL engine bug caught
     by tests:** `func (a *Agent) bindLanguage(lang string) (language,
     wikiBase, wikiAPI string, err error)` with `return language, a.DE.Base,
     …` in the German branch — where `language` was the UNASSIGNED named
     return (the BLANK identifier), not the local `lang`. Go happily
     returned `language = ""`, the German branch silently fell through, and
     the caller got the RIGHT endpoints with the WRONG prompt (English
     default under a German query). The German test caught it on the first
     run (system-prompt drift: "Always answer in English" under a German
     query). Fix: return `lang` explicitly. This is a language-level trap
     with no Python equivalent; Go rewards the discipline of never
     shadowing a named return.
  8. **Evaluator wire divergence (D3 overturned by live evidence):** the
     plan's adapted evaluator (`set_language` tool + `tool_choice:"required"`
     + 1 property) was empirically BROKEN — `qwen3.8` answered
     `{"language": …}` only, which the (pydantic-parity-correct) 3-field
     validator rejected 0/3 → exhaustion error. Captured the real LangChain
     wire (local capture server + `evaluator_node`): `bind_tools(
     [model_schema])` sends the pydantic CLASS NAME as tool name, `""`
     function description, all THREE required properties with verbatim
     field descriptions, NO `tool_choice`. `EvaluatorToolSchema` now
     byte-exact (schema pin pasted verbatim from a live
     `convert_to_openai_tool(model_schema)` dump; `parity_test.go` §4 now
     re-derives the FULL shape live — the old partial pin was the tripwire
     that went quiet); `runEvaluator` drops `tool_choice`. Same schema
     live: 6/6. **The schema AND its behavior are the parity contract —
     "we adapted the schema so the model would call it more reliably" is a
     bug, not a feature, when the Python runtime calls it fine.**
  9. **Dead `httpGet` in `core/http.go`:** I'd ported Python's `_http_get`
     as a shared helper in Phase 2; Phase 3's tools needed different error
     shapes (model-visible `HTTP {status}: {body}` in `tools.go`, vs the
     LLM client's `LLM API error: …`). Removed the dead helper; kept
     `readAllLossy`/`fixUtf8` (both used by `llm.go`).
  10. **`collapseWhitespace` single-rune + trailing-run fix:** the
     first port treated each run of whitespace as a replacement group
     without remembering the FIRST rune (so a lone `\t` collapsed to
     nothing instead of to a single space, and a trailing run of spaces
     at the end of a string was over-collapsed). Fixed with a "first rune
     of the run is remembered, the rest are dropped" pass. Pinned with a
     BOM-prefixed fixture and a trailing-whitespace case.
  11. **My test expectation: `runEvents` call-count (j, k):** the
     text-fallback cases expected 1 LLM call; it's 2 (ONE evaluator
     attempt + the agent's first turn). My harness's `callCount` is the
     source of truth — read it, don't guess. (Same for the `http.Error`
     `\n` case: `http.Error(w, "boom", 500)` writes `"boom\n"`, so the
     assertion expected the wrong bytes; switch to `w.WriteHeader(500);
     io.WriteString(w, "boom")` so the error text under test is exactly
     what the code will see.)
  12. **`schema_test.go` stray-quote typo:** my first hand-typed
     `want` string had a doubled quote (`''` vs `'`) in the
     `wiki_base`/`wiki_api` description. Fixed by pasting the
     Python-`json.dumps`-generated literal verbatim — never type byte-pins
     by eye. (Third time this class of bug bit; the standard is now:
     generate test JSON with Python and paste, don't type.)
- **Time taken:** ~5 h in-session (engine + tools ~1 h 30 min; the
  `set_language` saga ~1 h — live capture, rewrite, test re-basing, live
  re-verify; engine tests ~1 h, most of it the `bindLanguage` trap and the
  call-count re-derivations; schema/parity rebase ~30 min; live harness +
  wails build ~15 min; plan/report/commit ~15 min).
- **Difficulty read:** moderate, with one genuinely nasty sub-part and one
  real design lesson. The engine itself (loop + events + dispatch) is
  straightforward Go once the per-chunk rule is pinned; the two hard parts
  are (a) the **evaluator wire** — the one place where "parity" is not a
  style choice but a functional requirement, because the model's behavior
  is a function of the schema it sees — and (b) **Go named-return
  shadowing**, which is a language-level trap with no Python equivalent and
  which cost a real (caught-by-tests, not in production) bug. For the
  production comparison: Rust's `match` + `impl Trait` would make the
  dispatch loop more explicit and the named-return trap structurally
  impossible; the evaluator wire difficulty is language-agnostic — it
  lives in the model, not the runtime.

## Phase 4 — Wails wiring
- **Date:** 2026-11-03
- **What shipped:** `app.go` now carries the whole Phase 4 surface:
  `StreamQuery` with the single-run guard (Rust `RunSlot` semantics verbatim —
  token slot claimed on start, **released by the run's own goroutine** so a
  destroyed webview can't wedge it; second call refused with the Rust Busy text
  "a query is already running; please wait for it to finish"; rejection, never
  abort), `StopQuery()` (new — cancels the in-flight run; idle call → "no query
  is running"; no Rust equivalent to mirror, semantics documented), `OpenURL(u)`
  (http(s)-only, else the Rust `Refused` text verbatim; then
  `runtime.BrowserOpenURL`), `shutdown(ctx)` wired to Wails `OnShutdown`
  (cancels the active run). `NewApp` honors `LLM_BASE_URL` (`.env.example` key)
  as a shell-level override so the smoke could hit a dead endpoint without
  touching the real Ollama — Phase 8's Settings supersede it. Frontend harness
  (`App.tsx`, disposable Phase 5 target): every raw event now logged to the
  webview console (step 15 literal) + optional `frontend/e2e.json`
  `{q, capture}` probe — auto-fires one turn on load and POSTs events to a
  local capture hook through a sequential queue (capture order = wire order) —
  the Rust track's headless `?e2e=1` concept, re-derived for Wails because
  Wails has no queryable window URL (the probe reads a dev-served file
  instead).
- **Live evidence (both exit-criterion halves):**
  - Round-trip, real `qwen3.8:latest` on local Ollama, EN query "What does the
    MQTT broker do?": **574 events, in order** — `status:thinking` →
    `status:search` ×2 → 569 `token`s → `done` (2 278-char answer);
    **token-join byte-equal to the `done` text**; zero events after the
    terminal. This is the UI → Go → Ollama → UI path over the real Wails bridge
    (bound `StreamQuery` + `EventsOn`), not the engine harness.
  - Ollama-down (`LLM_BASE_URL=http://127.0.0.1:9`): `status:thinking` →
    `error "Ollama unreachable at http://127.0.0.1:9: Post …: dial tcp
    127.0.0.1:9: connect: connection refused"`; app kept running (verified
    alive afterwards). Cross-checked against Python's `evaluator_node`: a
    transport refusal fails fast in BOTH (the 3-attempt budget is for malformed
    answers, not connection errors) — so the fast-fail error event is parity,
    not a divergence.
  - Transcripts saved: `tests/ab_artifacts/go_phase4/go_phase4_events_{1,2}.log`
    (gitignored like the sibling A/B artifacts) + `/tmp/opencode/` copies.
- **Issues hit & fixed:**
  1. **`BrowserOpenURL` returns nothing** — I wrote
     `return wailsruntime.BrowserOpenURL(…)`; the compiler's "no value used as
     value" caught it instantly. Same for **`OnShutdown` expecting
     `func(ctx context.Context)`**, not `func()`. Both one-liners; the compiler
     is the source of truth, not memory of another framework's callback shapes.
  2. **Default GOPROXY times out on this machine** — first gate run died on
     `proxy.golang.org` (i/o timeout). Baseline (go_migration.md §2) already
     carried the answer: `GOPROXY=https://goproxy.cn,direct`. Set it per
     command; the module cache then populated and every subsequent run was fast.
  3. **Wails v2.17 dev-server host guard** — first `wails dev` run booted, but
     the webview's requests (Host `wails.localhost:34115`) were rejected with
     "set WAILS_DEV_ALLOWED_HOSTS to trust additional hostnames". Read the
     guard in the vendored source (`v2/internal/frontend/devserver/
     host_guard.go`): localhost + bind address are trusted by default,
     everything else via the env var. `WAILS_DEV_ALLOWED_HOSTS=wails.localhost`
     fixed it. Documented in `main.go`. (First `wails dev` on this track —
     Phases 0–3 verified `wails build`, never dev.)
  4. **CORS on the capture hook** — events never arrived; the Wails webview is
     a real browser, so the JSON `Content-Type` POST from the webview origin
     needed an OPTIONS preflight answer + `Access-Control-Allow-Origin`, which
     the naive Python hook didn't serve. Tauri's webview doesn't enforce this —
     which is why the identical Rust probe worked without it. A Wails-track
     dev-loop gotcha the Rust track never paid.
  5. **Capture-hook process hygiene, my own foot-shots ×3:** (a) deleting the
     log file while the capture server held it open wrote events to an unlinked
     inode (restarted server fresh); (b) `pkill -f <pattern>` matched my own
     bash wrapper twice and killed my own shell — from now on: `fuser -k
     PORT/tcp` for servers, and the bracket trick (`pgrep -f "foo[.]py"`)
     whenever a pattern text can appear in the running command line.
  6. **Hand-typed condition logic in the TS probe** — my first `App.tsx` probe
     edit shipped a mangled `if` condition and a stray `captionUrl` leftover;
     caught by re-reading before building. Same discipline as the Go side:
     don't ship a branch you haven't re-read.
- **Time taken:** ~2 h 20 min active this session (app.go + main.go ~25 min;
  compile loop incl. both API-shape errors ~15 min; `wails build` + bindings
  ~5 min incl. GOPROXY detour; harness probe + e2e.json design ~30 min;
  smoke round-trip + both down-case runs ~50 min, mostly the dev-guard and CORS
  detours; plan tick + report ~15 min).
- **Difficulty read:** easy on the Go, moderate on the ecosystem. The
  wiring itself (guard, cancel, opener) is ~90 lines over two files and the
  two compile errors were the only Go-side surprises. The real cost was the
  **headless-smoke problem** — proving the UI→Go→Ollama→UI path with nobody at
  the window — and paying two Wails-specific taxes the Rust track's Tauri
  didn't charge (dev host guard, webview CORS) because Wails ships a real
  browser where Tauri ships a permissive one. For the production comparison:
  Go's IPC surface (goroutine + `context.WithCancel` + `sync.Mutex` slot) is
  the cheapest of the three tracks so far to reason about — no async runtime,
  no managed-state plumbing, no macro-generated visibility rules (cf. the
  Rust track's Phase 4, where every error was a Tauri macro/ecosystem edge).
  The counter-entry: Wails gives you fewer guarantees, so the tripwire that
  catches the Rust compiler's edges (tests) is the only thing standing between
  you and a shipped `return` of a zero-value function — and it did, here.
