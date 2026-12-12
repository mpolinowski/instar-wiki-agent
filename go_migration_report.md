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

## Phase 5 — React UI port (i18n, components, App.tsx)

- **Date:** 2026-11-11
- **What shipped:** the Phase 1 harness (`App.tsx` + `style.css`) is gone; the
  real conversational UI is in place, all five components in plan order plus
  the state machine:
  - `i18n.ts` — the EN/DE `STRINGS` tables brought back to **verbatim** parity
    with `main.py`: the copy inherited from the Rust track had gone stale
    against Python (the camera sentences were missing from EN+DE
    `subtitle`/`placeholder`). Now EN subtitle ends "…You can also inspect or
    change settings on your own camera — every change needs your approval
    first." and EN placeholder offers "or 'Turn on motion area 1'" (same for
    DE). Three localized suggestions per language. `Strings`, `UI_CODES`,
    `langLabel`, `t(lang)` (Python-equivalent `.get(lang, STRINGS["en"])`
    fallback) unchanged.
  - `theme.css` — carried over from the Rust track, verified authoritative:
    the four token values verbatim from `.streamlit/config.toml`
    (`#212121`/`#2b2b2b`/`#ececec`/`#10a37f`), the `:shimmer[label]`-analog
    gradient sweep, the streaming caret, the centered 780 px column. **Deviation
    from step 16's "self-host Material Symbols font":** native emoji/text-glyph
    icons instead (shared Rust-track choice) — no network fetch, renders offline;
    the Streamlit original icon names kept as comments in `StatusCue.tsx` /
    `Composer.tsx`. The harness `style.css` and its `main.tsx` import are
    deleted; only `theme.css` remains. `index.html` title → "INSTAR Wiki Agent".
  - `components/` (plan order): `MessageBubble` (pre-wrap text, `https?://`
    URLs auto-detected — trailing punctuation stays out of the link — click →
    the Go `OpenURL` bound method, never the webview), `StatusCue` (the §3.2
    lifecycle as eight tones; the two live ones shimmer, terminals rest),
    `Composer` (Enter sends / Shift+Enter newline / auto-grow, disabled input
    **and** button while active — Streamlit's `submit_mode="disable"`),
    `SuggestionPills` (empty idle thread only, click = submit), `Header`
    (title+icon, localized subtitle, EN/DE segmented *interface* toggle, New
    chat, the one-line "menus only" note).
  - `App.tsx` — state `Turn[]` (one turn owns `user`/`assistant`/`cue`) +
    `active`/`lang`/`draft`. `runAsk` guards via a synchronous `busyRef` (the
    Go slot-guard refuses a second call anyway), appends the user bubble with a
    shimmering `thinking` cue, `transport.send`. Events on the frozen
    `agent.ts` subscription: `status`→localized cue (exact wire codes
    thinking/search/executing/rejecting), first `token`→cue collapses to
    `Thought` + tokens grow the bubble, `done`→keep text (token-join ≡ done by
    design) or the `no_response` cue when the bubble stayed empty, `error`→
    `Something went wrong: …` cue with **no** assistant message, `approval`→
    the `Plan ready for your approval` cue (the panel itself is Phase 8, not
    this step); a `send` rejection (busy text) reuses the same error-cue shape.
    New chat clears `turns`+`draft`, refusing mid-turn.
    `agent.ts` gained one export — `openUrl()` (Wails→`OpenURL`, plain
    browser→no-op warn) — the frozen Transport surface is otherwise untouched.
- **Live evidence (all six §3.2 behaviors, real `qwen3.8:latest` on local
  Ollama, through the real Wails dev window driving the Phase 5 code path via
  the carried-over `e2e.json` probe):**
  - Streaming, run 1: **838 events, in order** — `status:thinking` →
    `status:search` ×5 → 831 `token`s → `done` (3 313-char answer);
    **token-join byte-equal to the `done` text**; exactly one terminal, last.
    Cites 2 `wiki.instar.com` URLs.
  - Streaming, run 2 (independent): **821 events** — `thinking` → `search` ×3
    → 816 `token`s → `done` (3 261 chars, cites 6 `wiki.instar.com` URLs);
    token-join byte-equal to `done`; single terminal last. Two independent
    clean passes, not a one-off.
  - Ollama-down (`LLM_BASE_URL=http://127.0.0.1:9`): `status:thinking` →
    `error "Ollama unreachable at http://127.0.0.1:9: … connect: connection
    refused"` — the `no assistant message` path; no `done`, no tokens, no
    crash.
  - The six §3.2 behaviors: streaming (both runs above), error-no-assistant
    (down run), empty-state pills, new-chat clear, EN/DE toggle, clickable
    cited URLs — the first is proven live; the others are client-only state
    (no LLM round-trip) and are covered by Phase 6's four 1:1 component tests
    against the `MockTransport`.
  - Transcripts: `tests/ab_artifacts/go_phase5/go_phase5_success_{1,2}.jsonl`,
    `go_phase5_error.jsonl` (gitignored like the siblings) + wails dev logs
    `wails_dev_{success_1,success_2,error}.log`, all copied from `/tmp/opencode`.
- **Issues hit & fixed:**
  1. **`pkill -f "wails dev"` matched my own bash wrapper** and SIGTERMed my
     cleanup command mid-script (the pattern appears in the `bash -c "… pkill
     -f 'wails dev' …"` line). The wails process died (good), but the shell
     following it was killed too. Rule for this box, confirmed twice across
     tracks: `pgrep` first (bracket trick `[x]`) and kill by PID, or `fuser -k
     PORT/tcp`.
  2. **`i18n.ts` was stale, not just inherited.** The Rust-track copy was
     dropped in before Python gained the camera copy, so its
     `subtitle`/`placeholder` were short of `main.py` by exactly the camera
     sentences. Step 17 says *verbatim from main.py* — a plain copy from the
     sibling track would have shipped wrong strings. Diffed field-by-field
     against `main.py` rather than trusting the source file I copied from.
  3. **Dev-window screenshot isn't captureable in this environment.** This box
     is Wayland (`XDG_SESSION_TYPE=wayland`); the Wails/GTK window is X11 under
     XWayland, and `grim`/`scrot` (Wayland) can't screenshot XWayland surfaces,
     while `import -window root` hangs (no file written, times out). So the
     "pixel-close dark UI" half of the exit criterion is **not screenshot-
     verified headlessly** — the same honest gap the Rust track recorded. What
     IS proven: the exact tokens, the exact localized strings, and the exact
     lifecycle render through the live code path (two independent runs). I'm
     not going to pretend the pixels were seen.
- **Time taken:** ~1 h 35 min active. Components + App.tsx port ~40 min (the
  Rust-track UI was a close analog, so it was adaptation not authorship);
  i18n de-stale + field diff ~10 min; `npm run build` (tsc strict + vite) green
  first-try; `gofmt`/`go build`/`go vet`/`go test` green; **three live window
  runs** (2 clean streaming + 1 Ollama-down) ~35 min, each dominated by the
  `wails dev` compile-and-boot rather than the turn; screenshot pursuit
  (Xlib/PIL/grim) ~5 min, inconclusive; plan tick + report + artifacts ~10 min.
- **Difficulty read:** the easiest phase of the Go track so far — and I say
  that with the caveat that it's the phase where the *other two tracks' work
  did most of the thinking*. The UI is a direct port of the Rust track's
  (itself a port of the Streamlit behavior), the frozen `agent.ts` contract
  meant the Go side was already speaking the exact wire dialect, and there was
  no new Go engine code at all (Phase 8 is where the Go camera/approval logic
  lands). What actually cost time was **not writing** a line Go-side, but
  (a) catching that the inherited `i18n.ts` had silently drifted from the
  authoritative Python source — the one genuinely wrong thing I could have
  shipped — and (b) the standing headless-verification tax: proving a *window*
  without a window, and accepting I can't screenshot it on Wayland. For the
  production decision: Phase 5 is a tie by construction (both language tracks
  ported the same React source). The differentiator is still the backend
  phases (3, 5, 8), where Go keeps coming in as the cheapest-surface track and
  Rust's compiler keeps catching what Go leaves to runtime + tests.

## Phase 6 — Parity tests (core suite, React component tests, live A/B)

- **Date:** 2026-11-12
- **What shipped:** all three Phase 6 steps, in order.
  - **Step 20 — multi-step exact-sequence engine test.** No new test was
    needed, and I *verified* rather than duplicated: the Phase 3 core suite
    already carried the requirement. `TestEngine_SearchThenAnswer_ToolsEchoAndOutputBytes`
    (evaluator → search → answer) and
    `TestEngine_SearchThenScrape_AllowlistAndPipeline` (evaluator → search →
    scrape → answer) drive the real ReAct loop against the **scripted Ollama
    double** and assert the **exact** event sequence via `checkSeq` (status
    codes + token text + a single terminal `done` last, `done.text` = Σ
    tokens), plus the exact wire/tool-echo bytes the model reads next. Fresh
    `go test ./core/... -count=1`: **49 top-level tests, 0 failures.**
  - **Step 21 — React component tests.** New `frontend/src/App.test.tsx`: the
    four `test_main.py` UI scenarios mirrored 1:1 (empty state; a turn streams
    & reassembles; an error adds no assistant message; New chat clears) plus
    the German-interface-toggle bonus the Rust track also carries. The mock
    replaces the frozen `./agent` transport and re-plays the
    **Python-verbatim** scripts (`status thinking → status search → token×3 →
    done`, and `status thinking → error "boom: simulated failure"`),
    synchronously on the registered listener, so the suite is timer-free and
    deterministic. Setup mirrors the Rust track: `vitest`/`jsdom`/
    `@testing-library/react`/`@testing-library/dom`, `test:{environment:'jsdom'}`
    in `vite.config.ts`, an `npm test` script. `vitest run`: **5 passed**;
    strict `npm run build` (tsc + vite) green.
  - **Step 22 — live A/B parity, one transcript.** New
    `src/instar-wiki-agent-go/cmd/ab_parity/main.go` (the driver — one real
    Ollama query through the real `core.RunStream` engine, stdout as
    canonical `{"type","code?","text?"}` JSON-lines, exit 0 on a `done`
    terminal / 1 otherwise, no hard deadline) + `tests/ab_parity_go.py` (the
    1:1 mirror of the Rust track's `tests/ab_parity.py`). Same fixed EN+DE
    pairs, same structural checker, Python `stream_query` in-process vs the Go
    binary, both against real Ollama + production wiki search. Transcripts
    record under the `ab_go_` prefix so they never clobber the Rust track's
    `ab_2026-10-22.txt`.
- **Live evidence — the A/B numbers (parity asserted on structure, not
  text/speed — plan §4.3):**
  - **EN pair — PASS, both sides `done`.** Python: **807.9 s**, 757 events,
    **3029-char** answer, **3** `wiki.instar.com` citations. Go: **80.8 s**,
    893 events, **3353 chars**, **4** citations. Identical shape — `thinking`
    first, `search` before the first token, one terminal `done` last, `done`
    text = Σ tokens, both English, both cited.
  - **DE pair — first run FAIL on `[python]` only, then RE-RUN PASS.** First
    run: all three Python attempts (61.6 / 51.3 / 39.3 s) terminated `done`
    but went `thinking → token` with **no `search` status** — the model
    answered the German MQTT question from **parametric memory** (citing
    `wiki.instar.com` it had never fetched) while Go searched (`done`, 89.1 s,
    757 events, 11 citations). This is the *stochastic tool-call decision*,
    not an engine/prompt defect: the DE prompt line is byte-identical on both
    sides and the EN pair proved the search tool is wired. The labelled
    `ab_parity_go.py de` **re-run → `RE-RUN VERDICT: PASS`** (python 1439.4 s,
    1083 events, 4194 chars, 4 citations — searched this time; go 65.9 s, 691
    events, 2604 chars, 4 citations).
  - **Timing note:** the in-process Python side swings ~10× run-to-run and is
    ~10–20× slower than the Go binary on the same model (DE: 1439.4 s cold vs
    65.9 s). Parity is asserted on **shape**, never on text or wall-clock.
- **Issues hit & fixed:**
  - **Warm-up 404 on a live turn.** My first live pre-check set
    `LLM_BASE_URL=http://127.0.0.1:11434` *without* the `/v1` the client
    expects → `HTTP 404`. That was my test mis-set, **not** a driver defect —
    the production default `http://localhost:11434/v1` 200s directly. No code
    change; recorded so a future reader doesn't blame the driver.
  - **DE answer-from-memory flake** (the `[python]` no-`search` 3/3): the same
    class the Rust track hit *worse* on the identical model + identical Python
    `stream_query` (their Python DE *crashed* with
    `'NoneType' object has no attribute 'language'` — the documented
    evaluator-call-drop quirk). Mine was the *lighter* twin: the model didn't
    crash, it just answered directly. Same root cause, same resolution: the
    harness's labelled re-run. **No checker was loosened.**
  - A small transcript verifier I wrote to independently confirm the EN Go
    token-join broke on its own line-slicing; I dropped it — the harness had
    already validated that invariant and my live warm-up check had confirmed it
    separately. Not worth the cleverness.
- **Deliberate deviations (documented, not accidents):**
  - **Go driver emits the canonical wire, not `core.AgentEvent`'s `kind`
    form.** `ab_parity` projects onto `{"type","code?","text?"}` so the
    harness checker is **byte-identical** to the Rust track's and the
    transcript is line-diffable across all three implementations. The in-app
    Wails path still emits `core.AgentEvent` (`kind/…`) over the frozen
    `wiki-agent/event` name — the driver is a harness-only surface.
  - **"search-before-first-token" is stricter than `e2e_live.py`.** The
    `e2e_live.py` spec treats the status cues as *optional*; both the Rust and
    Go parity harnesses enforce a `search` before the first token. That is the
    correct, stricter reading for a *parity* harness (we are proving the
    engine actually searched), so I kept it and resolved the one flake by
    re-running — I did not relax the check to paper over the model.
- **Time taken:** ~2 h 20 min active. Driver + harness authorship ~35 min;
  live pre-checks (dead-port + one warm-up EN turn) ~15 min; **the full
  EN+DE live run + DE re-run ~1 h 40 min** wall, almost entirely the in-process
  Python turns (the model, not the tooling); plan tick + report ~15 min.
- **Difficulty read:** a *verification* phase, not a *construction* phase — the
  hard thinking was done by earlier phases and by the Rust track, of which
  this is a faithful mirror. The only real decisions were (a) reusing the Phase
  3 exact-sequence tests instead of writing a duplicate (step 20), (b) mirroring
  the Rust harness 1:1 so the checker stays byte-identical and the transcript
  diffable (step 22), and (c) — the one moment that could have gone wrong —
  **refusing to loosen "search-before-first-token" when a live flake hit**, and
  re-running instead, exactly as the Rust track disposed of its own (worse) DE
  flake. For the production read: Phase 6 is a parity gate, and it passed
  without a single Go-side defect surfacing — every failure traced to either my
  own warm-up mis-set or the *model's* stochastic call on the Python side. Go
  kept coming in as the cheapest-surface track; the parity harness is what
  turns that from a claim into an artifact (`tests/reference_transcripts/
  ab_go_2026-11-12.txt`).

## Phase 7 — Branding, production build, packaged smoke

- **Date:** 2026-11-12 → 2026-11-13
- **What shipped:**
  - **Step 23 — branding + production build.** App title "INSTAR Wiki
    Agent" across `wails.json`, `main.go`, and the frontend document
    title (parity with the Rust track's `productName` and the Python
    `page_title`). Discovered the tag trap that makes this matter: Wails
    compiles a **deliberate no-op stub** without the `production` tag —
    a plain `go build` *exits 0*, "succeeds", and the app does nothing.
    The shipping build therefore carries `production,webkit2_41`
    (`webkit2_41` alone still hits the stub; both together are required).
    The `build/bin/instar-wiki-agent` artifact verified self-contained
    (`ldd`: all shared objects resolve; only system WebKitGTK/GTK needed)
    and clean (zero probe payload inside).
  - **Step 24 — packaged-app smoke, one transcript per launch.** New
    `tests/smoke_packaged_go.py` (orchestrator) + `tests/smoke_hook.py`
    (the LLM hook that *is* the capture point): the case's app points
    `LLM_BASE_URL` at a per-case local hook; every SSE wire event the
    engine emits lands at `POST /<case>/events`, and the case-tag admits
    only its own hook client — cross-case or stale probes get **403 + a
    DENY log line and no CORS headers** (verified for all six admit/deny
    behaviours with curl before the first real run). Launch is outside
    the repo clone (`/tmp/opencode/smoke-go/<case>`), clean environment,
    one turn per launch, with **double reaping**: `kill_strays` verified
    *before* launch and `reap_webkit_orphans` after teardown — the
    webview's `webkitnetworkprocess`/`webkitwebprocess` children do not
    survive a case and cannot leak into the next one. The checkers stay
    structural and byte-strict: event shape, `thinking` first,
    `search` before the first token, **exactly one terminal and it is
    last**, `done.text` = Σ tokens, language match (DE case reads German),
    ≥ 1 `wiki.instar.com` citation, and the down case reaching
    `thinking → error` with the unreachable marker and **zero tokens**.
    Never text, never speed.
  - **Step 25 — README, Go-first.** (Committed separately, after the gate.)
- **Live results (2026-11-12 → 13):**
  - **EN PASS** (packaged): 678 events (4 status / 673 token / 1 done),
    terminal last, 2546-char answer, **5 citations**, `done` = Σ tokens;
    finished ~40 min wall inside the 2400 s budget — near its edge, which
    is exactly why the budget was re-sized *after* measurement (below).
  - **DOWN PASS** (both days): `thinking → error`, correct unreachable
    contract text, zero tokens — the failure contract of the packaged
    binary works as the parity surface promises.
  - **DE: four labelled draws, zero structural violations, all time-based.**
    - Draw #1 (11-12): `thinking → error` — the evaluator's CoT ran past
      the **parity-frozen 600 s** non-streaming deadline
      (`CompleteTimeout`, `core/llm.go`; a direct port of LangChain's
      `request_timeout`).
    - Draw #2 (11-13 re-run): the evaluator *passed* this time; the ReAct
      loop ran **3 searches**, then the turn consumed the **entire 2400 s
      budget with no terminal** (`thinking + 3×search`, zero tokens at
      the deadline) — the model was still generating.
    - Draws #3 and #4 (11-13 re-runs): back to `thinking → error` on the
      evaluator's 600 s deadline.
  - **Headless structural proof (the missing DE evidence):**
    `ab_parity_go.py de` on this same box — **`RE-RUN VERDICT: PASS`**
    (`tests/reference_transcripts/ab_go_2026-11-13.txt`, 1707 lines).
    Python reference: `done`, 894.4 s, 2411 chars, 3 citations. Go engine:
    `done`, **920 events**, 1099.7 s, **6 search cues**, 3476 chars,
    **4 citations**. Every strict checker green on both sides: shape,
    first status `thinking`, `search` before the first token, exactly-one
    terminal `done` last, `done` payload = Σ tokens, German answer,
    ≥ 1 `wiki.instar.com` citation. **The Go engine completes a DE turn
    with a structurally perfect stream on this box** — the packaged
    DE failures were never a structural question.
- **Root-cause chain (closed, no engine defect found):** every DE failure
  traces to the thinking model's silent CoT on a **95 W power-capped
  5090** (~16 T/s measured; `nvidia-smi`: Default 95 W / Max 130 W) vs.
  (a) the parity-frozen 600 s evaluator deadline and (b) wall-clock
  budgets — never to the engine, wire, or rig. The streaming path was
  audited end-to-end and is deadline-free (`app.go` cancels only,
  `Stream` is uncapped, tool HTTP at 20 s, Wails ctx carries no
  deadline). The EN turn proves the whole path — evaluator, ReAct loop,
  tools, stream, terminal — is structurally correct in the packaged
  binary.
- **Issues hit & fixed:**
  - **Budget sizing (the one legitimate lever).** 300 s → 2400 s →
    5400 s, each step cited to a *measured* turn on this box (EN
    headless 1021 s; EN packaged ~40 min; DE draw #2 consuming a full
    2400 s after 3 searches). The docstring carries the citations; the
    structural checkers were never touched. The 600 s evaluator deadline
    is a **parity surface (frozen)** — not a budget — and stayed where
    LangChain and Rust put it.
  - **DE: 4 packaging draws was the self-set cap, kept.** Recovery ran as
    promised: headless structural proof first (above), verdict to the user
    with the evidence chain. Decision (2026-11-13): **close the phase with
    the DE packaged line as a documented deviation** (below) rather than
    roll for a green; the draw remains one command away.
- **Deliberate deviations (documented, not accidents):**
  - **Step 24's smoke gate closed green for EN + DOWN; the DE packaged
    line is a documented deviation.** Exit criterion: EN + DE + DOWN
    packaged all green. State at close: EN PASS, DOWN PASS, DE × 4
    labelled draws with **zero structural violations** — each failure a
    time-based collision between the thinking model's CoT on a 95 W
    power-capped 5090 and either the parity-frozen 600 s evaluator
    deadline (draws 1, 3, 4) or a wall-clock budget (draw 2). The
    structural claim stands on the headless A/B
    (`tests/reference_transcripts/ab_go_2026-11-13.txt`: Go DE `done`,
    920 events, 6 searches, 4 citations, German, terminal last,
    `done`=Σ tokens — checker-verified against the Python reference on
    the same box, same model). Nothing was loosened: no checker moved,
    no parity constant moved, every transcript preserved, and a clean
    re-roll is `tests/smoke_packaged_go.py de`.
- **Time taken:** two evenings (2026-11-12 → 13). Rig (case-tagged
  capture, admit/deny, double reaping) + branding + production build
  ≈ 3 h active; live draws ≈ 5 h wall (EN turn ≈ 40 min, DE draws 1–4,
  headless DE A/B ≈ 35 min); root-cause chain + report + plan tick
  ≈ 30 min.
- **Difficulty read:** the only phase in this migration whose gate you
  cannot turn green by writing more code — the engine, the wire, the
  rig, and the checkers were all proven correct by the time the DE line
  turned red, and what was left was a coin flip of model CoT against a
  frozen deadline on a power-capped GPU. The real substance of the
  phase is the evidence discipline: six labelled DE draws across two
  transcripts, every failure mode traced to a named root cause before
  anything was decided, the budget — and only the budget — moved with
  a cited measurement, and a gate closed as a **documented deviation
  with the structural parity proof in hand**, rather than a
  superstitious fifth roll. That is exactly the difference between a
  parity claim and a parity *artifact*.

## Phase 8 — Camera settings & approval gate

*Executed as discrete steps (the protocol Rust Phase 8 established):
work → all suites green → plan marks the step ✅ with its exit evidence
→ this report appends the step (issues + time) → commit. One step per
context window; a half-finished step is documented in the plan, so the
next session resumes from a file, not from memory.*

### Step 1 — Core camera port (registry + device I/O + env config) ✅ DONE 2026-11-14

- **Delivered**
  - `core/commands.go` (NEW, 936 lines): the 20-command registry ported 1:1
    from `commands.py::COMMANDS` — field kinds (toggle / int-range / choice /
    text / hex / polygon / 96-slot schedule), `ValidateKey`, `ValidateParams`,
    `ValidateChanges` (incl. the bool-is-not-an-int, flat-carries-a-key,
    not-a-JSON-object, duplicate-key and 16-cap rejections),
    `CommandReference()`, `FormatChangeLines()`, frame-bound constants, and
    the py-repr/str shims (`pyRepr` — `True/False`, single-quoted strings;
    `pyStr` — JSON `50` renders `"50"`, not `"50.0"`; `isPyStrOrInt`
    excludes bools and fractional floats) that make the error strings
    byte-pinned.
  - `core/camera.go` (NEW, 439 lines): `ParseFlat` / `ParseGroup` (line-based
    parsers for `field="v";`, `field[N]="v";`, `field['label']="v";`,
    `cmd`/`response` noise untouched), `DeviceRequest` (fixed CGI path,
    Basic auth, per-request timeout, invalid-CGI-path guard, **empty-200-body
    → hard error**, non-200 → hard error, and the wire-captured
    `response="…"≠200` refusal line treated as failure, `response="200"`
    accepted), ordered `[]Param` wire format (`cmd` must lead the query —
    `url.Values.Encode()` would sort and break it), `BuildWrite` (merged
    full-field write: current state + validated overrides, per-key for groups,
    no partial writes), `ExecutePlan` (revalidate → read → one merged write
    per change → read-back → per-key `verified` report, exact Python failure
    message families), `NewPlanID` (6 bytes `crypto/rand` =
    `uuid.uuid4().hex[:12]` parity).
  - `core/settings.go` (NEW, 407 lines): stdlib-only `.env` loader
    (KEY=VALUE, `#` comments, blank lines, `export ` prefix, optional
    quotes, real env wins, absent file is a normal state — no
    `joho/godotenv` in go.mod), `findProjectRoot` (≤10 levels up from cwd
    on the `assets/object-detection/` marker, like the Rust app),
    `LoadSettings` / `LoadSettingsFromEnv` (deterministic split), typed
    `DeviceConfig` (device section **optional** — missing
    `INSTAR_DEVICE_URL` = unconfigured, never a config error; presence with
    path/query/embedded credentials rejected with the Python messages),
    `WikiConfig` + `ScrapeHosts` gate, `LLMConfig` (temperature/top-p range
    0..1 with the Python messages, ``""``→`"ollama"` key fallback), the
    verbatim `Missing required environment variable …` message, and the fixed
    defaults `max_plan_age_seconds = 600`, `max_response_length = 10000`.
    Validation order mirrors Python `get_settings()` expression order.
  - Tests: `core/commands_test.go` (NEW, 476 lines, 21 top-level tests
    incl. the 12-case mirror of the `tests/test_camera.py` rejection suite
    with the same byte-pinned fragments, bool/flat-key/bad-entry/16-cap
    rejections, `BuildWrite` wire-order pin) + `core/settings_test.go`
    (NEW, 326 lines, 18 top-level tests: device optionality +
    `NO_CAMERA_MESSAGE` verbatim, URL/CGI-path/empty-body/refusal-body
    guards with the pinned strings, `response="200"` acceptance,
    query-order + Basic-auth wire pins, required-variable message parity,
    temperature range/number messages, api-key fallback, defaults,
    `ScrapeHosts`, dotenv semantics, project-root discovery).
  - Evaluator parity hardening items from the step scope — already landed in
    earlier phases; verified present, not re-landed:
    `EvaluatorTemperature = 0.0` (core/config.go:19), `languageFromText`
    fallback (core/evaluator.go:121), `NormalizeContent` content-as-array
    (core/llm.go:366), pinned exhaustion message (core/evaluator.go:32).
- **Green gate for the step (re-run at close 2026-11-14, not assumed):**
  `gofmt` clean; `go vet ./...` clean; `go test ./...` green
  (`instar-wiki-agent-go/core` ok 4.8 s — the only test package in the Go
  module); `go build -tags 'production,webkit2_41'` exit 0 (the
  `wails build` equivalent on this box); camera-less boot confirmed —
  production binary launched with `INSTAR_DEVICE_URL` / `USERNAME` /
  `PASSWORD` all unset, alive ≥6 s, clean SIGTERM shutdown, no config
  error. Pinned strings sourced from `tests/test_camera.py` and
  `src/instar_wiki_agent/commands.py` (incl. L517–526 plan-level messages).
- **Issues hit & fixed**
  1. **Validation scope bug: proposed fields vs the whole registry.** First
     port validated every FIELD THE COMMAND REGISTERS, so a valid
     `mdattr {"enable":"0"}` died with `rect: … got None` — Python's
     `validate_params` only sees the fields the caller actually proposed
     (`params.items()`). Caught immediately by the mirror tests (5 cases
     red). Fixed to parity: only proposed fields are validated, in registry
     order; unproposed fields ride into the write via `BuildWrite`'s
     current-state merge, exactly as Python composes it.
  2. **Plan shorthand vs the pinned reference.** The plan text writes the
     CGI-path check as `^/param\.cgi$`; the byte-pinned Python check is
     `startswith("/")` + not `"//"`, with message
     `Invalid CGI path: {path!r}` — test-pinned against plain
     `'param.cgi'`. Parity wins: implemented the Python check, kept the
     message byte-for-byte, deviation documented in the plan tick.
  3. **Go's strictness bit the test plumbing, not the port.** Three
     test-side compile bugs — `t.Cleanup` called with an extra argument,
     `append(list, m[]...)` spread of `map[string]any` into `[]any` (no
     implicit conversion), a typo'd dotenv fixture key
     (`ENVIROn_TEST_PLAIN`) that made one assertion compare absent-against-
     absent and *pass by accident*. All caught by the compiler/gate or an
     explicit re-read before close; all fixed.
  4. **`dict.update` parity hidden in the merge order.** Python's
     `build_write` updates the current-state dict with the overrides
     (insertion position preserved, new keys appended); Go maps carry no
     order, so `BuildWrite` replays the update on the ordered `[]Param`
     slice — override-replace-in-place, new-key-append. Pinned by the
     `BuildWrite` wire-order test.
- **Deliberate dead code, flagged on purpose:** `ExecutePlan` /
  `ValidateChanges` / `CurrentState` are unit-tested but **unreachable from
  the running app** — the LLM still has no camera tools. Steps 2–5 wire
  them; Step 4 makes `ResolveApproval` the only path into `ExecutePlan`.
- **Time taken** two context-window sessions (implementation; then the
  green-gate loop and close), one of them this morning — active time ≈3.5 h
  combined (port, fix loop, wire tests, gate, boot check, docs); no
  reliable per-session clock kept.
- **Difficulty read:** broad but mechanical, and the byte-pinned mirror
  suite carried most of the load — the only real trap was spec-vs-reference
  drift (the plan's `^/param\.cgi$` shorthand vs the pinned Python behavior),
  resolved the only honest way: follow the pinned bytes, document the
  deviation. Step 2 is the first one where the running app actually talks
  to the camera.

### Step 2 — Read-only `investigate_device` tool ✅ DONE 2026-11-20

- **Delivered**
  - `core/agent.go` (+202 lines): `investigateDevice` — the five Python
    branches in the **exact** order (`agent.py` L384–426): unknown id
    **first** (listing the 20 sorted ids), unconfigured camera
    (`NO_CAMERA_MESSAGE`), read error (verbatim error text in the payload),
    group (keys sorted non-digit-first-then-digits-as-ascending-integers,
    fields folded in), flat (document order, `response="200"` protocol line
    filtered, duplicate keys first-position/last-value) — success payloads
    byte-pinned through `dumpsCompact(…, ensure_ascii=False)` and
    **rune-sliced** to `MaxResponseLength` (default 10000). Plus
    `InvestigateSchema()` (`command_id` only — URL/creds never model-visible),
    `sortedInvestigateGroups`, `isAllDigits`, the `runTool` dispatch branch,
    and `SystemPrompt`'s full assembly:
    `BASE + " Always answer in {language}.\n" + CameraSystemRules + "\n" +
    CommandReference()` — byte-exact with Python's `_system_prompt` up to
    the Phase-9 codebase segment (deliberately still absent).
  - `core/tools.go` (+136 lines): `dumpsCompact` — the JSON writer pinned
    against `json.dumps` in the repo venv: compact separators, both
    `ensure_ascii` modes (C0 controls short-escaped in **both**, NUL/0x1f
    always `\u00XX`, DEL raw only under `False`, non-ASCII raw under `False`
    / lowercase `\uXXXX` under `True`), astrals as correct surrogate pairs
    (`𝄞` → `\ud834\udd1e`), Python-repr floats (`.0` suffix, `1e+300`).
  - `core/camera.go` (+55 lines): the read path — `ReadCommand` with the
    exact error families: 401 → `HTTP Error 401: Unauthorized` (the
    `str(HTTPError)` shape), transport → `device request failed: …`, empty
    200 body → `Device returned an empty response (check URL and
    credentials)`, `response="N"≠200` → `Device rejected the request
    (response='N')`.
  - Shells: `app.go::StreamQuery` loads a **fresh `core.LoadSettings()`**
    per call while holding the single-run slot and threads the `*Settings`
    into the `Agent` (nil-tolerant → `NO_CAMERA` branch); `cmd/console` and
    `cmd/ab_parity` do the same per run. A broken `.env` fails with Python's
    verbatim `get_settings()` message as a structured `*ConfigError` —
    never a silent default.
  - Tests: `core/investigate_test.go` (NEW, 291 lines, 12 top-level tests —
    10 `TestInvestigateDevice*` byte-pinned against `agent.py` L384–426,
    driven by a `fakeCamera` httptest fixture that asserts the exact
    `GET /param.cgi`, `cmd`-first query, `INSTAR-Config-Agent/1.0` UA, Basic
    auth, and 404 for an unknown id; + the two `dumpsCompact` escape/float
    pins). Prompt golden pins: `engine_test.go::fullSystemPrompt` (both
    languages, asserted on the wire messages) and `TestPythonParity`
    (`base_prompt`, `camera_rules`, `investigate_schema` vs the LIVE Python
    reference).
- **Green gate for the step (re-run at close 2026-11-20, not assumed):**
  `gofmt` / `go vet` clean; `go test ./core/... -count=1` → `ok … 7.6 s`
  (incl. the live-venv `TestPythonParity`); `uv run pytest
  tests/test_main.py -q` → 8 passed, 4.28 s; `~/go/bin/wails build`
  (production, `webkit2_41`) exit 0; **camera-less boot** — console driver
  launched from a marker-less directory with only the wiki/LLM vars
  exported (device lines absent): the model called `investigate_device` to
  check the motion-detection state, received `NO_CAMERA_MESSAGE`, answered
  the user that no camera is configured with the setup instructions,
  terminal `done`, no config error; live A/B —
  `uv run python tests/ab_parity_go.py` → **A/B PARITY PASS (EN, DE)** —
  shape, terminal, payload, language, citations all match; transcript
  `tests/reference_transcripts/ab_go_2026-11-20.txt`.
- **Documented deviations (numbered, also in the plan tick)**
  1. Missing `command_id` — **and a non-string value for it** — returns
     exactly `"Tool call failed: missing 'command_id' argument"`. Python's
     LangChain/pydantic surfaces its own validation-failure text at that
     spot; we surface one stable, model-readable message. Pinned by
     `TestInvestigateDeviceMissingAndNonStringCommandID`.
  2. `isAllDigits` accepts ASCII digits only; Python's `str.isdigit()`
     also accepts Unicode digits (`３`, `²`), so a hypothetical
     non-ASCII-digit group key would bucket differently in the group sort.
     No camera group key is a non-ASCII digit; divergence is unreachable in
     practice and documented in-code.
  3. The shells load Settings **per call** (fresh `LoadSettings()` per
     `StreamQuery`/run) instead of Python's process-level `lru_cache`'d
     `get_settings()`. Stricter, not looser: config edits take effect
     without an app restart, and a broken env fails with the verbatim
     message either way.
  4. The `investigate_device` schema is compared **semantically** via
     `canon()` (a sorted-key JSON round-trip) inside `TestPythonParity`,
     not byte-compared — the two wire shapes are structurally identical
     OpenAI tool definitions.
  5. Branch-3 (read-error) payload texts are `str(exc)` parity, not free
     translations: `HTTPError` → `HTTP Error 401: Unauthorized` (the
     `str(HTTPError)` shape), transport → `device request failed: …`,
     empty body / refusal line → the pinned guard strings. Documented
     here as parity, listed for completeness.
- **Verified parity, deliberately *not* deviations**
  - The `writeJSONString` astral branch (surrogate pairs, lowercase hex) —
    pinned against `json.dumps("𝄞")` = `\ud834\udd1e`.
  - DEL (`\x7f`): `\u007f` under `ensure_ascii=True`, raw byte under
    `False` — both modes pinned.
  - `json.dumps(-0.0)` = `-0.0`: dropped from the Go special-case because
    it's unreachable (a Go `-0.0` **literal** carries no sign bit, and the
    live camera payload only ever carries strings, bools and string keys —
    no `float64` reaches `dumpsCompact`); the reachable float behaviors
    (`.0`, `1e+300`) stay pinned.
  - Flat duplicate keys (first position, last value) and the
    `response="200"` protocol line passing the guard but being filtered
    from the flat fields — pinned.
- **Issues hit & fixed**
  1. **Surrogate-pair escape bug in `writeJSONString`.** The astral branch
     computed the high surrogate as `0xd800 + (r>>10)&0x3ff` — forgetting
     to subtract `0x10000` first — so `𝄞` escaped as `\ud874\udd1e` where
     Python writes `\ud834\udd1e`. Caught before the gate by comparing
     against `json.dumps` in the repo venv; fixed to `v := r - 0x10000` and
     pinned in both modes by `TestDumpsCompactEscapeModes`.
  2. **A `-0.0` float special-case that could never fire.** The first draft
     pinned `json.dumps(-0.0) == "-0.0"` with a `math.Signbit` branch — but
     in Go the `-0.0` **literal** does not carry the sign bit (only
     arithmetic like `-1.0*0.0` does), so the branch was dead code and the
     test line red. Since the live camera payload never carries a float at
     all, the honest move was to delete both the special-case and the
     `-0.0` fixture line, keeping the reachable behaviors pinned.
  3. **My own test tripped Go's raw strings — twice.** Backtick strings do
     not interpret `\n` or `\x7f`: the fixture bodies needed the
     `+ "\n" +` idiom, and the expected raw-DEL byte needed a double-quoted
     string that also carries the **JSON quote bytes** (the first fix
     compared a bare `ab` against `"a<DEL>b"`). Neither the gate nor a
     casual `t.Errorf` print made it obvious — a hex-dump probe
     (`22 61 7f 62 22` vs `61 7f 62`) did. Rule now in the file comment:
     literal escape *text* in backticks, real control *bytes* in
     double-quotes.
- **Time taken** three context-window sessions (implementation + first
  green gate; surrogate fix + float revert + escape pins; test-string
  traps + final gate run + this close) — active time ≈3 h combined
  (tool, JSON writer, wire tests, five gates, live A/B, docs); no reliable
  per-session clock kept.
- **Difficulty read:** the tool branches were mechanical once Step 1's
  primitives were in place — the real weight sat in the **byte-pinned JSON
  writer**: escape tables, surrogate pairs, float reprs are exactly the
  class of behavior where Go and Python diverge silently, and two of the
  three bugs this step hit lived in my own tests, not the port.
  Hex-probing both sides before trusting a printed string is now the
  standing rule for parity work. Step 3 is first where the running app
  can *act*: `proposeDeviceChanges` + the approval pause — everything it
  needs (`ExecutePlan`, validators, wire events, the terminal fold) is
  already in the tree.

### Step 3 — `propose_device_changes` + approval pause ✅ DONE 2026-11-21

- **Delivered**
  - `core/approvals.go` (NEW, 161 lines): the process-wide parking store —
    `ParkPlan` / `PeekPlan` / `TakePlan` / `ForgetPlan` under a `sync.Mutex`
    (parity: the plan dict Python holds in graph state), plus
    `changesJSON([]Change)` — the validator `changes` serializer, byte
    matching the Python engine: entry order `command_id, key, params`,
    `key` always present (normalized string, `null` for flat), `params`
    lexicographically sorted (parity: `validate_params` returns
    `dict(sorted(...))`); and the CPython-style invalid-JSON mapper
    `pyJSONDecodeError(raw, err)` / `pySyntaxMessage` / `pyLineColumnChar`
    (line/column/char from Go's `syntax.Offset` via CPython's own
    line/column formula).
  - `core/agent.go`: `ProposeSchema()` (docstring byte-exact with
    `agent.py`, including the 96-char scheduleex line; `changes_json:
    {type: "string"}`, required; appended LAST to the tools slice, parity
    with the Python `tools` list); `proposeDeviceChanges` — the four
    branches in `agent.py` L429–478 order: **(1)** no camera → pinned
    `{"ok": false, "error": <NO_CAMERA_MESSAGE>}` (`ensure_ascii=True`);
    **(2)** invalid JSON → `changes_json is not valid JSON: <mapped>`
    (never a crash); **(3)** `ValidateChanges` `ValueError` text verbatim;
    **(4)** success → `ok / status:"awaiting_user_approval" /
    plan{plan_id, changes, created_at} / message` with
    `ensure_ascii=False`, `", "` / `": "` separators, and `changes`
    serialized **once** and reused verbatim in payload, parked plan and
    approval event. `plan_id` = 12 lowercase hex (`NewPlanID`),
    `created_at` = epoch float (`time.Now().UnixNano()/1e9`). `dispatch`
    now returns `(string, *PendingPlan)`; the `RunStream` loop captures
    the last valid plan (`activePlan`) and the terminal fork either parks
    it and emits the terminal `approval` event
    `{plan_id, changes, expires_in_seconds, pair}` (`pair` LAST — the wire
    order `events_test` pins) or falls through to `done` as before.
    `expires_in_seconds` = `MaxPlanAgeSeconds`, nil/0 →
    `DefaultMaxPlanAgeSeconds` (600). propose itself NEVER parks and NEVER
    writes — the camera is touched zero times (hit-counter pinned).
  - Wire contract: `core/events.go::AgentEvent{PlanID, Changes
    json.RawMessage, ExpiresInSeconds, Pair}` (`omitempty`, Pair last)
    matches the TS `AgentEvent` member 1:1 — **no frontend edit needed
    this step**.
  - Tests: `core/propose_test.go` (NEW, 215 lines, 5 top-level):
    3 mirrors of `test_camera.py` L480/L493/L510 — invalid plan (offending
    field named, no plan object leaks, no awaiting, nothing parked),
    awaiting-and-stored (12-hex id, key normalized `1` → `"1"`, parked
    bytes re-findable via `PeekPlan`, exact message text), invalid JSON
    (prefix byte-pinned) — plus the no-camera pinned branch (exact bytes)
    and the one invalid-JSON case where Go and CPython provably agree
    (empty input), pinned WHOLE-MESSAGE byte-exact
    (`changes_json is not valid JSON: Expecting value: line 1 column 1
    (char 0)`). All five run against a `countedDevice` httptest
    hit-counter asserting zero camera I/O; the three success/park bytes
    are asserted verbatim:
    `[{"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}]`.
  - `core/parity_test.go`: `propose_schema` added to the exp map and
    canon-compared against the LIVE `convert_to_openai_tool(a.
    propose_device_changes)`; contract string
    `"changes_json is not valid JSON: "` resolved by adding
    `src_of(a.propose_device_changes)` to the source pool.
  - `core/engine_test.go`: the pinned agent tool set went 3 → 4
    (`propose_device_changes` LAST) — expected drift as the new tool
    lands, now re-pinned.
- **Green gate for the step (re-run at close 2026-11-21, not assumed):**
  `gofmt` / `go vet ./...` clean; `go test ./...` → `ok
  instar-wiki-agent-go/core 7.5 s` (incl. the live-venv
  `TestPythonParity` with the new `propose_schema` pin — GREEN, meaning
  the Go schema is canon-equal to the Python `@tool`'s OpenAI form);
  `pytest tests/ -q` → 102 passed, 1 skipped; `~/go/bin/wails build`
  (production, `webkit2_41`) exit 0; **camera-less boot** — console
  driver from a marker-less directory (`/tmp/opencode/boot3`) with only
  the wiki/LLM vars (device lines absent): the model called
  `propose_device_changes`, received the no-camera error (quoting
  INSTAR_DEVICE_URL / USERNAME / PASSWORD + restart instructions
  verbatim), answered that the change could not be proposed, terminal
  `done`, no config error; a second run (natural wording) had it call
  `investigate_device` first, then propose — both returned the pinned
  message, terminal clean.
- **Documented deviations (numbered, also in the plan tick)**
  1. Missing **or non-string** `changes_json` → exactly
     `"Tool call failed: missing 'changes_json' argument"` (Step 2's
     `command_id` idiom). Python's LangChain/pydantic surfaces its own
     validation-failure text at that spot; we surface one stable,
     model-readable message.
  2. Invalid-JSON message: the prefix `changes_json is not valid JSON: `
     is byte-pinned (the live mirror test asserts only
     `"not valid JSON" in error`, and the parity harness checks the
     prefix appears in the Python source). The text after it is
     CPython-*style* but **mapped from Go's `json.SyntaxError`**:
     `after top-level value` → `Extra data`, `invalid number` →
     `Invalid number literal`, `invalid character` / `unexpected end` →
     `Expecting value`, otherwise Go's own text — with line/column/char
     computed from the input + Go's byte offset using CPython's own
     formula. Go and CPython flag the same input at different offsets in
     some cases (verified live: `1 2` → CP `Extra data (char 2)` vs Go
     offset 3; `[1` → CP `Expecting ',' delimiter (char 2)` vs Go
     offset 2), so the tail is guaranteed byte-exact only where the two
     provably agree — pinned for EMPTY input (`Expecting value:
     line 1 column 1 (char 0)`). A documented deviation, not a parity
     break: the model sees the same prefix, a parse-error tail, and a
     loop-continuing tool result either way.
- **Verified parity (not deviations)**
  - `TestPythonParity::propose_schema` — canon JSON equality vs the
    live Python `convert_to_openai_tool` (2026-11-21): green.
  - Success payload structure byte-matching the Python template: key
    order, `", "` / `": "` separators, `ensure_ascii=False`, the exact
    two-literal message, `created_at` as a JSON number (both Go float
    renderings — `…0`-suffixed and `FormatFloat('g')` — are legal JSON,
    verified by `json.Unmarshal` in the test, no string scraping).
  - Parked `changes` bytes identical to the Python engine's
    `validate_changes` output: entry order `command_id, key, params`,
    key normalized (int → `"1"`), params sorted — asserted verbatim in
    the payload AND re-read from the parked plan.
- **Issues hit & fixed**
  1. **First-draft `propose_test.go` build error** — two call sites used
     `countedDevice(t)` in a single-value context while the helper
     returns `(Settings, hits)`; caught by `go vet` before the gate
     (2026-11-21); fixed by unpacking.
  2. **A pre-existing wire pin went red on purpose** —
     `TestEngine_DirectAnswer_WireAndEventParity` pinned the agent tool
     count at 3 (search/scrape/investigate). The fourth tool made it
     fail, which is exactly the pin doing its job; updated to 4 and
     added the `tools[3].name == "propose_device_changes"` assertion so
     the new tool's *position* can't silently move.
- **Time taken** two context-window sessions (port + tests; call-site
  fix + five gates + camera-less boot runs + this close) — active time
  ≈2.5 h combined (port, parking store, error mapper, five tests, gate,
  boot, docs); no reliable per-session clock kept.
- **Difficulty read:** mostly mechanical once Step 1's primitives and
  Step 2's `dumpsCompact` were in place — four ordered branches, one
  store, one terminal fork. The single real decision was **what to pin
  on the invalid-JSON tail**: pinning Go's own text would be a silent
  divergence from what a Python user has seen, so the mapper renders
  CPython's shape and we pin byte-exact only where both parsers agree
  (empty input) and prefix-only elsewhere. The parking store is
  deliberately process-wide and mutex-guarded, mirroring Python's
  single-graph-state model; Step 4 consumes it through `TakePlan`
  exactly once. Step 4 is the door: `ResolveApproval` becomes the ONLY
  entry to `ExecutePlan` — the server-side gates live there.

### Step 4 — `resolveApproval` Wails method + server-side gates ✅ DONE 2026-11-30

- **Delivered**
  - `core/resume.go` (NEW, 129 lines): `Resume(ctx, planID, decision, emit)`
    — the **only** engine path into `ExecutePlan`; the LLM's tool surface
    still cannot reach the write path. Order of operations mirrors the
    Python actor cluster: **cue first, then consume** — approve →
    `status executing`, reject → `status rejecting`, THEN `TakePlan` (so a
    not-found plan still shows the cue it was handed). Branches:
    **(1)** bad decision → exactly one `error` event
    `"decision must be 'approve' or 'reject'"`, parked plan untouched
    (store left for a retry); **(2)** not-found → single `error` with
    `planNotFoundMessage` (`"No plan with id '%s' is awaiting approval (it
    may already have been decided or expired)."`), and per the documented
    Go/Rust divergence the WHOLE store is cleared — Python's
    `approval_node` rejects and routes back into re-narration, we surface
    the structured failure and stop; **(3)** approve + unexpired →
    `ExecutePlan` exactly once, its report (or
    `{"ok": false, "error": "Execution failed: " + <err>}` on a hard
    failure) appended to the parked transcript as a ground-truth user
    message (`"Device execution result (ground truth…) :"` + compact JSON,
    `dumpsCompact`) and `runLoop` re-narrated over it; **(4)** reject or
    expired → plan consumed, NO message appended, NO camera I/O.
    `planExpired` = strict `>` on wall-clock float seconds vs
    `MaxPlanAgeSeconds` (default 600) — parity with Python's
    `time.time() - created_at > max_plan_age` including the boundary
    (a plan exactly 600 s old still executes).
  - `core/agent.go`: `runLoop` gained the resume entry point — resume
    re-enters the same loop over the parked `Messages` with no
    re-evaluation (parity: `resume_query` continuing the LangGraph
    checkpoint); the per-turn status emit lives in `RunStream` only, so a
    resume over `s_text2` yields exactly `cue → Token "First " → Token
    "World!" → Done "First World!"` (pinned).
  - `app.go`: bound method `ResolveApproval(planID, decision string)` —
    mirrors `StreamQuery`'s guard 1:1 (nil-ctx check, empty-planID →
    synchronous error, single-run slot claimed under `a.mu` with the SAME
    busy text — the plan's L1059-1060 requirement "guard must cover a
    parked run AND its resume" is satisfied by sharing the slot),
    `core.LoadSettings` while holding the slot (config error → cancel +
    synchronous claim release, same pattern as `StreamQuery`), then a
    goroutine defers the release and runs `a.agent.Resume` — failures are
    EVENTS on the wire, never bound-method errors (`void` promise). No
    `main.go` change: struct binding auto-exposes it.
  - Tests: `core/resume_test.go` (NEW, 9 `TestResume*`) against the
    `scriptedLLM` + `mdattrDevice` httptest fake (branches on the
    `cmd` query arg), distinct 12-hex parked ids per test,
    `t.Cleanup(ClearPlans)`: invalid decision leaves the plan parked and
    emits exactly one error; not-found → pinned message + **zero** camera
    requests; wrong-id clears the store and the surviving plan's first
    decision hits not-found (single-consumption pinned); reject → consumed,
    zero writes, no message appended; approved-but-expired (created 601 s
    back) → refused, zero writes; approved executes-once → exactly
    2 read GETs + 1 SET write, `ok` verification report, re-narration
    over the parked transcript, and a second `Resume` on the same id is
    not-found; failed write (`response="301"`) → ok:false report,
    re-narrated.
  - Frontend (minimal per plan — the panel is Step 5):
    `frontend/src/agent.ts` `Transport.resolve(planID, decision):
    Promise<void>` in the interface + `wailsTransport` (delegates to the
    bound method) + `makeMockTransport` (rejects bad decision with the
    pinned message, resolves otherwise); `ResolveApproval` hand-added to
    wailsjs `App.js` + `App.d.ts` in the same shape as the existing
    hand-edited `StreamQuery` binding. `App.test.tsx`'s `vi.mock` fake is
    a loose object — no interface-conformance break.
- **Issues / gotchas**
  - **Go raw strings don't interpret `\n`.** The fake `setmdattr` reply
    initially wrote `response="200"` joined into one line in a raw string;
    the anchored refusal regex `(?m)^response="([^"]*)";` (core/camera.go:48)
    never matched, so the write SUCCEEDED where the test expected a
    refusal. Fixed with a real newline; lesson + the failure mode are
    pinned in a comment on the fixture. Raw strings are the default for
    multi-line fixtures here — remember this for Step 6's invariant suite.
  - `Resume` signature: no return value. Every failure is an event, which
    forces the tests to assert on the event sequence instead of an error
    object — matches the wire contract and keeps `ResolveApproval` a
    plain `void` promise.
  - `wailsjs` is normally `wails`-generated; the `ResolveApproval` binding
    is hand-added (precedent: `StreamQuery` was hand-edited in Step 2).
    If the generated file regenerates, `wails build` will re-add it — no
    action needed, but don't be surprised by it in a future diff.
- **Time** — one context window: core + 9 tests + app.go guard + frontend
  seams + the two raw-string fixture iterations + five gates + this close —
  active time ≈2 h combined (resume path, event-ordering tests, gate,
  docs); no reliable per-session clock kept.
- **Difficulty read:** mechanical once Step 1's `ExecutePlan` and Step 3's
  parking store existed — the hard part was DECIDING the divergence
  (whole-store clear on not-found vs Python's reject-and-route) and the
  pinning (cue-before-consume, exactly-one-write arithmetic
  2 reads + 1 write, boundary 601 > 600). The app.go guard was a copy of
  `StreamQuery`'s pattern, not a design. Step 5 is where the wire
  contract gets exercised from a real UI; Step 6's invariant suite will
  re-prove the zero-writes arithmetic end-to-end through the full engine.

### Step 5 — `ApprovalPanel` UI (EN/DE) + composer lock ✅ DONE 2026-12-09

- **Delivered**
  - `frontend/src/approvalFormat.ts` (NEW): verbatim 2-space TS port of
    Python's `format_change_lines` (`commands.py:577`) — group rows
    `id/key=value`, flat rows `id`, `(no fields)` for empty params, `?` for
    a missing `command_id`, `pyRepr` fallback for non-dict entries.
    Verified byte-identical against the LIVE Python function on every shape
    the unit tests pin (ran Python on the fixtures: `- mdattr/area=1:
    enable=1, s=85`, `- odattr: enable=1`, `- sdaction/type=x: (no
    fields)`, `- ?: a=1`, `- 42`, `- 'oops'` — all match).
  - `frontend/src/components/ApprovalPanel.tsx` (NEW): verbatim port of
    the Rust component — `role="group"` aria-label panel, plan rows via
    `formatChangeLines`, hint + expiry captions (`{seconds}` filled), 👍
    approve (primary) / 👎 reject (secondary) disabled once decided,
    decided captions; all copy via `t(lang)` from `i18n.ts` (the eight
    approval strings already existed as groundwork).
  - `App.tsx` rewired (417 lines): `PendingApproval` type + `Turn.resume`
    caption, `resumeIdxRef` busy management, `hasPendingPlan` composer lock
    (send guard + input disable), resolve `.catch` → error bubble. Render
    uses the last-turn convention (`isLive = active && i ===
    turns.length - 1`) and reuses Go's `statusLabel` helper instead of
    Rust's inline ternary chain.
  - `App.test.tsx`: fake-transport resolve seam (`__setResolveScript` /
    `__resolveCalls`, `kind` discriminators) + fixtures (`PLAN_ID`,
    `CHANGES`, `CODE_LINES`, `SCRIPT_APPROVAL`) + four approval scenarios
    ported from Rust's `App.test.tsx`: panel appears + composer locked;
    approve path (decision consumed once, resume narrated, panel frozen,
    3 bubbles, composer unlocked); reject path (rejecting caption); New
    chat clears the pending panel + unlocks the composer.
  - `approvalFormat.test.ts` (NEW, 3 unit pins): group + flat rows, empty
    params / missing command_id, non-dict fallback.
  - wailsjs bindings regenerated by `wails build` — the `ResolveApproval` /
    `StopQuery` alphabetical swap is the generator's canonical ordering,
    exactly as Step 4's gotchas predicted; kept.
- **Issues / gotchas**
  - Test doubles adapted, not copied: Go's fake transport keys off `kind`
    discriminators with a hand-rolled resolve seam, and Go's
    `Transport.resolve` has no onEvent callback — so `decideTurn` manages
    busy state EVENT-DRIVEN via `resumeIdxRef` (the terminal resume event
    clears it), unlike Rust's blocking `resolve_approval`. Same observable
    behaviour, different mechanism: exactly the kind of divergence the
    Rust-vs-Go comparison exists to measure.
  - `pyRepr` is deliberately "close enough" to CPython `repr()` on the
    non-dict defensive path: strings and ints match exactly; a dict value
    would render `[object Object]` where Python renders a dict repr —
    unreachable shape (`validate_changes` guarantees dicts), documented in
    the source rather than papered over with a test.
  - Pre-existing gofmt debt surfaced by the gate: `gofmt -l` flags five
    committed files (`main.go`, `core/agent.go`, `core/engine_test.go`,
    `core/parity_test.go`, `core/propose_test.go`) — comment-alignment /
    struct-tag padding from earlier steps; Step 5 touched zero Go files.
    Fixed in a separate formatting-only commit to keep this step's diff
    frontend-only.
- **Time** — one implementation context window + a close session; no
  reliable per-session clock kept. File mtimes bracket the frontend
  authoring at 19:10–19:35 (~25 min); gates + close docs after. Same order
  as Step 4 (≈2 h active combined including exploration).
- **Difficulty read:** the mechanical part (component + formatter +
  strings) was a verbatim port with clean diffs against the Rust sources;
  the real work was adapting the test doubles (resolve seam, event-driven
  busy state vs Rust's blocking resolve) and verifying the formatter's
  defensive-path parity against live Python. The composer lock turned out
  to be a one-line predicate (`hasPendingPlan`) once `Turn.resume` existed
  — the state model, not the UI, was the hard part. Step 6's invariant
  suite is the next proof point: zero set* before decision, one merged
  full-field write after approve, end-to-end through the full engine.

### Step 6 — Invariant suite (httptest camera + scripted LLM) ✅ DONE 2026-12-10

- **Delivered**
  - `core/invariants_test.go` (NEW, 549 lines): five `TestInvariant*`
    end-to-end proofs through the FULL engine (RunStream → park → Resume →
    ExecutePlan) against the `scriptedLLM` double and an httptest camera
    double — no live camera, no live provider:
    - `TestInvariantFullMdattrApproveFlow`: the propose RunStream emits
      exactly thinking + search×6 + token×2 + approval (10 events, no
      done); **zero** `set*` requests hit the mock before a decision; on
      approve, exactly ONE merged full-field write with the wire-order
      query byte-pinned (`cmd=setmdattr&area=1&enable=1&rect=1&s=80&…&polyY=0%2C0%2C1080%2C1080&name=`);
      read-back `verified: true` under `"mdattr/1"`; the resume sequence
      pinned as cue → 2 tokens → done with the exact text `"Acknowledged -
      proceeding per your decision."`; the approval event pins
      `ExpiresInSeconds == 600`, `Pair == "EN"`, and both `Changes` byte
      strings.
    - `TestInvariantMdattrRejectFlowNeverWrites`: reject → 1 read, 0
      writes, 5 LLM calls (the full re-narration loop, no camera I/O).
    - `TestInvariantWrongPlanIdClearsStoreAndNeverCallsLLM`: parks an
      unrelated plan first to prove the whole-store wipe at FLOW level
      (Step 4's documented Go divergence from Python's reject-and-route);
      an empty LLM queue proves zero calls; executing cue + terminal
      ErrorEvent on the wire.
    - `TestInvariantFlatOdattrApproveFlow`: the flat write is exactly
      `cmd=setodattr&enable=1` (key omitted), verified under `"odattr"`
      with `"key": null`.
    - `TestInvariantCameraUnsetGuards`: with the device section unset,
      both camera tools answer the single structured `NoCameraMessage`,
      and `ExecutePlan` keeps its last-line-of-defence guard —
      failure-as-data (`ok: false`, nil error) carrying `"Nothing was
      written"`; the unconfigured camera emits ZERO requests to the mock.
  - Six SSE fixture bodies generated from the Python reference
    (`tests/test_camera.py` fixture shapes) and spliced verbatim — never
    hand-typed (parity rule held).
  - Gate evidence paragraph appended to the Step 6 section of
    `go_migration.md` (re-run at close, not assumed): `go vet` clean;
    `go test -count=1 ./...` core ok; `pytest tests/ -q` 102 passed, 1
    skipped; frontend `tsc && vite build` green (bundle 235.59 kB —
    Step 6 touched zero frontend files), vitest 12/12; `wails build`
    green in 3.2 s; project-tree `gofmt -l` clean.
- **Issues / gotchas**
  - **`Params.Encode()` sorts alphabetically ≠ wire order.** Pinning the
    merged write through the parsed query would have hidden the actual
    request shape. Added a `RawQuery` field to `fakeCall` recording
    `r.URL.RawQuery`; the byte-pinned string is the wire order, not a
    sorted re-render.
  - **Deliberately did NOT re-pin what's already pinned elsewhere**: the
    expired-plan flow (already flow-pinned by
    `TestResumeApproveExpiredPlanNeverWrites` in resume_test.go) and the
    empty-200-body / bad-CGI-path guards (already in settings_test.go).
    The invariants suite owns the end-to-end engine proof only —
    duplicating those pins would be coverage theatre.
  - Go's wrong-plan behaviour diverges from Python BY DESIGN (whole-store
    clear vs Python's reject-and-route-into-re-narration); the suite pins
    Go's actual behaviour, per Step 4's documented divergence.
  - The vendored `wails-2.17.0/` tree is untracked and carries
    third-party gofmt debt — out of scope; project-tree `gofmt -l` is
    clean.
  - Camera deferral is now EVIDENCED, not assumed: `.env` does set a
    camera URL (192.168.2.224), but a live curl probe from this box
    returns HTTP 000 (timeout) — configured but unreachable. That probe
    is the evidence for Step 7's recorded deferral.
- **Time** — one context window; no reliable per-session clock kept. Same
  order as Step 4/5 (≈2 h active combined: fixture generation, suite
  authoring, gate, close docs).
- **Difficulty read:** the suite is the payoff of Steps 1–5 — every
  primitive was already built and unit-pinned, so it was mostly assembly.
  The real work was (a) deciding what NOT to re-prove (expired /
  empty-200 / bad-CGI already have dedicated pins), (b) pinning wire
  order rather than sorted params, and (c) asserting the camera-unset
  failure-as-data behaviour as data, not error. Step 7 is now the last
  piece of Phase 8: record the camera-check deferral and tick the §9
  Phase 8 lines.

### Step 7 — Close: live check deferred + §9 ticks ✅ DONE 2026-12-10

- **Delivered**
  - **Live camera check recorded as DEFERRED, with evidence** — not assumed.
    `.env` sets `INSTAR_DEVICE_URL` (192.168.2.224), but probes from this box
    failed three times across two sessions: HTTP 000 after a ~3 s timeout,
    then curl exit 6 (host unreachable), then the close re-probe gave curl
    exit 7 (connection refused). The camera is not on this network segment.
    Per the plan's own fallback clause (`go_migration.md` Step 7: "If no
    camera is reachable from this box, the Step-6 httptest suite is the exit
    criterion"), the Step-6 `httptest` invariant suite (5 `TestInvariant*`
    proofs, green) is the exit criterion. The live check needs no code change
    to re-run — just a box that can reach the camera.
  - **§9 checklist ticks** — the three unambiguously-Phase-8 lines are ticked
    with inline evidence notes: camera writes only via the approval flow;
    reject/wrong-`plan_id`/expired never write; `ApprovalPanel` shows the
    plan + localised strings + composer lock. Two compound lines deliberately
    left unticked, reasoning recorded in the plan's Step-7 Gate paragraph:
    the byte-exact-system-prompt line (its codebase tool-set-leak clause is
    Phase 9 — the byte-exact prompt clause itself is already proven by
    `core/parity_test.go` check #1 and check #5) and the Go-core-tests line
    (its two-stage codebase turn test is Phase 9). Both get ticked when those
    clauses land.
  - Phase 8 header in `go_migration.md` marked ✅ with the deferral note.
  - Gate re-run at close (not assumed): `go vet ./...` clean;
    `go test -count=1 ./...` core ok (7.55 s); `uv run pytest tests/ -q`
    102 passed, 1 skipped (Python untouched this step); `gofmt -l` clean on
    the project tree. Frontend + Wails build untouched since Step 6's green
    gate (`f1cb17a`) — zero frontend files changed, so no rebuild was needed.
- **Issues / gotchas**
  - The compound checklist lines were the only judgement call: the
    system-prompt line and the Go-core-tests line each contain a Phase-9
    clause, so ticking them wholesale would have claimed unproven work, and
    leaving them silently unticked would understate Phase 8. Resolution: tick
    only fully-evidenced lines, annotate the ticks inline, and record the
    compound-line reasoning in the plan's Gate paragraph.
  - curl exit 6 (host unreachable) vs exit 7 (connection refused) across
    probes — both mean "camera not on this network segment"; either is
    sufficient evidence for the deferral, both are recorded.
- **Time** — one context window; close-only step (docs + checklist + gate
  re-run), lighter than Step 6's suite authoring. No reliable per-session
  clock kept.
- **Difficulty read:** easiest close of the phase — everything was built and
  pinned by Steps 1–6; the work was recording honestly (evidenced deferral,
  compound-line judgement) and committing. **Phase 8 complete.** Phase 9
  (codebase RAG tools, `go_migration.md` L1191+) is next: Step 1 is
  `core/codebase.go` (load the `db/object_detection/code_index.json`
  artifact read-only, embed the query via Ollama, hand-rolled cosine rank,
  enclosing-span context) — no SQLite/HNSW/Chroma on the Go side.

**UPDATE 2026-12-12 — live camera check CLOSED, deferral retired.** The camera
became reachable from this box (the deferral above stands as history). New
state-independent driver `src/instar-wiki-agent-go/cmd/live_camera/main.go`:
reads BEFORE, model proposes, approve via `Agent.Resume`, read-back must show
the value actually moved (exit 5 = net-zero, the Rust `live_camera_flow.rs`
false-positive trap is structurally impossible here), driver-built revert
restores the original state, then a fresh plan is rejected and the camera
state is diffed before/after. Run against `http://192.168.2.224/` (admin),
LLM `qwen3.8:latest`: **exit 0, `LIVE_CHECK_OK`** — approve moved
`enable[1]` 1→0, revert restored 0 differing lines, reject left all 82 state
lines identical; camera left exactly as found. Evidence:
`tests/live_camera_transcript_go.md`. One in-driver design fix was needed
(first run: the reject-path query asked for the inverse of an already-satisfied
state, so the model correctly proposed nothing — exit 6; fixed by reusing the
approve-path query, which guarantees a genuine change). That is a driver flaw,
not an app bug. Gates re-run green at close: `go vet` clean, core tests ok
(133 top-level Test funcs), pytest **103 passed / 0 skipped** (the
`tests/test_camera.py` setdefault-before-import harness bug is now FIXED —
that was the 1 skipped line, not a camera failure), vitest 12/12, wails
build 11,125,984 bytes. §9 camera line re-annotated; Phase 8 header and the
plan's Step-7 Gate paragraph carry the closure note.

## Phase 9 — Codebase RAG tools (object-detection source search)

### Step 1 — `core/codebase.go` (load, embed, rank, context) ✅ DONE 2026-12-10

- **Delivered**
  - `core/codebase.go` (NEW, 576 lines): the whole RAG layer —
    `searchCodebase` (order of operations mirrors `codebase.py search_code`:
    limit gate FIRST, then index load, then query embed — even for an empty
    collection, then f32 cosine scoring, stable descending sort, k-cut),
    `loadCodeIndex` (dual-path read: `{db}/{collection}/code_index.json`
    then `{db}/code_index.json`), `embedQuery` (base resolved AT USE TIME:
    `CODE_EMBEDDING_BASE_URL` falling back to `LLM_BASE_URL`; failures
    propagate RAW — `agent.py` catches only `CodebaseError`, so an embed
    failure must escape the wrapper uncaught, exactly like Python),
    `cosine32` (vectors stored `[][]float32`, accumulated in f64, 0.0 on
    dimension mismatch or zero denominator), `getCodeContext` (3-arg
    signature; branch order verified against Python: start_index-missing
    early-return → stored-span branch → char-window branch; the 12 000-char
    `[truncated]` cap applies to the span/window branches ONLY),
    `normalizeNewlines` (Python universal-newline `read_text` semantics),
    `pySliceLines`/`pySliceChars` (Python slice-clamping semantics),
    `assembleContext`, `CodebaseError`.
  - `core/codebase_test.go` (NEW, 451 lines): 10 tests — seven
    `get_code_context` branches mirroring `tests/test_codebase.py` stage 2
    (:148 enclosing span, :172 assets-tree fallback, :191 shape-4 missing
    source, :209 window fallback, :231 shape-3 unknown chunk, :246
    start_index 0-is-real, :269 offset-missing header) plus shape-1
    missing-index (:289), shape-2 bad-limit, and the Go-only cosine-ranking
    test. All four Python error shapes byte-pinned; the shape-1 pin uses the
    model in SINGLE QUOTES (`'qwen3-embedding:0.6b'`) mirroring Python's
    `_fake_settings`.
  - `core/llm.go`: `Embed` method — wire body `{model, input}` with input
    as a PLAIN STRING, Bearer auth, `data[0].embedding` out; typed errors
    (`UnreachableError` / `APIError`), never a panic.
  - `core/settings.go`: `CodebaseConfig` + `CODE_*` env wiring (
    `CODE_COLLECTION`, `CODE_DB_DIR`, `CODE_ASSETS_DIR`,
    `CODE_EMBEDDING_MODEL`, `CODE_EMBEDDING_BASE_URL`), defaults mirroring
    `config.py` semantics; empty `EmbeddingBaseURL` means "fall back to
    `LLM.BaseURL` at use time".
  - Gate evidence paragraph appended to the Step 1 section of
    `go_migration.md` (re-run at close, not assumed): `go vet` clean;
    `go test -count=1 ./...` core ok; `pytest tests/ -q` 102 passed, 1
    skipped (Python untouched); vitest 12/12 (frontend untouched);
    `wails build` green in 3.32 s; project-tree `gofmt -l` clean.
- **Issues / gotchas**
  - **Stale planning figures.** The plan (and this report's earlier
    inventory) said 621 chunks / 35 files; the artifact audit found
    **2474 chunks / 96 files / dim 1024**, all chunks sharing the keyset
    (source, absolute_path, language, chunk_index, start_index, enclosing,
    snippet), `start_index` never null in the real artifact, `enclosing`
    null in 2012 module-level chunks. No behaviour impact — ranking is
    in-memory O(n·d) — but the corrected figures are the record now.
  - **Runtime AST vs stored span (deliberate divergence).** Python's
    `get_code_context` re-derives the enclosing span AT RUNTIME via
    `_enclosing_definition`; Go never runs an AST and slices the stored
    `enclosing` span. Consequence: the five Python
    `_enclosing_definition` tests (`tests/test_codebase.py:58–111`) have NO
    Go counterpart — they exercise a resolver Go deliberately replaces. Go
    span-branch fixtures must supply `enclosing` in the JSON index; the
    window/offset-missing tests leave it null.
  - **`getCodeContext` arg-shape difference.** Python's
    `get_code_context(..., chunk_index=0, start_index=None)` accepts a
    start_index; Go's `getCodeContext(settings, source, chunkIndex int)`
    takes none — the offset comes from the stored chunk's `start_index`
    field. Test fixtures control the branch via stored data, not call args.
  - **Float `start_index` divergence.** Python accepts a float start_index
    (str slicing); Go's `*int` JSON decode rejects floats. Accepted — the
    exporter writes ints; noted, not chased.
  - **Index gate divergence.** Python gates on `chroma.sqlite3`; Go gates on
    the JSON artifact (dual-path). The error MESSAGE shape is pinned
    identically either way. Deliberate: no Chroma in Go.
  - **Go-only error shapes, recorded not chased:** `"Failed to read %s: %s"`,
    `"Codebase index at %s is not valid JSON: %s"`, and embedQuery's
    `"embedding endpoint returned an empty vector"` — Go failure modes with
    no byte-identical Python counterpart.
  - **The draft test file was written against an imagined API** and needed a
    full rewrite: wrong fixture body, hardcoded offsets (now computed via
    `strings.Index`), plain strings/ints where the struct wants
    `*string`/`*int` (helpers `strPtr`/`intPtr`), 4-arg `getCodeContext`
    calls, ctx-less `searchCodebase` calls, a nonexistent handler-style HTTP
    double (replaced with tools_test.go's fixed-body `newHTTPDouble`),
    per-chunk vectors in a Go map (the real artifact stores a top-level
    `"vectors"` array paired index-for-index with chunks), contradictory
    ranking vectors (a=[1,0,0]/b=[0,1,0]/c=[1,0.1,0] expecting [c, b] —
    replaced with c=[-1,0,0] so the hand-computed order is [a, b]), and
    `"nomic-embed-text"` where Python's fixture uses
    `'qwen3-embedding:0.6b'`. Lesson: write tests against the real API
    surface, verified by reading it — not from a draft's memory of it.
  - gofmt caught alignment drift in both new files on first write; `-w`
    applied, full suite re-run green afterwards.
- **Time** — one context window; no reliable per-session clock kept. Same
  order as Steps 4–6 (bulk of the window went into verifying ground truth —
  signatures, JSON tags, wire shapes, the Python fixture line map — before
  the test rewrite).
- **Difficulty read:** medium. The implementation compiled first-try because
  the ground truth had been pinned by full reads beforehand; the test file
  was the real work, and the contradiction hunt (draft vs real API) is where
  the time went. Step 2 (tool wiring + two-step turn + live A/B) is next —
  the engine fold already handles the tool surface, so it is mostly
  registration, the `CodebaseRules` prompt append, and the scripted-LLM turn
  test.

### Step 2 — Tool wiring + two-step turn + live A/B ✅ DONE 2026-12-11

- **Delivered**
  - `core/agent.go`: the two agent wrappers, branch-for-branch against
    `agent.py:346–378` — `searchCodebaseTool` (query required; limit
    defaults 5 via float64/int decode switch; `Settings == nil` guard →
    `"Tool call failed: codebase tools are unavailable (no settings)"`;
    `*CodebaseError` → compact `{"ok": false, "error": ...}` via
    `dumpsCompact`; no hits → PLAIN STRING `"No code sections found for:
    {query}"`, not JSON; hits → `{"ok": true, "results": [...]}` through
    the exported `codebaseSearchEnvelope` struct + `dumpsLikePython`) and
    `getCodeContextTool` (source required; chunk_index defaults 0; success
    returns the text AS-IS; only `*CodebaseError` becomes the envelope).
    Non-CodebaseError errors propagate raw to `"Tool call failed: {exc}"`,
    exactly like Python catching only `CodebaseError`.
  - `SearchCodebaseSchema()` / `GetCodeContextSchema()` — generated
    byte-exact from the live `.venv` via `convert_to_openai_tool`, saved at
    `/tmp/opencode/schema_{search,context}.json`, canon-compared in
    `parity_test.go`.
  - Tool order pinned at 6 with the codebase pair BETWEEN scrape and
    investigate (Python's `_tools_for` order); `engine_test.go` asserts
    indices 0–5 by name.
  - System prompt: `CodebaseRules` appended LAST
    (`BASE + language line + camera rules + command reference + codebase
    rules`); the parity prompt invariant upgraded from prefix check to FULL
    equality against live Python's `_system_prompt`.
  - `dispatch` signature gained `ctx` (the embedding needs it); both new
    cases route to the wrappers and return nil `*PendingPlan` — the engine
    fold was already right from Phase 8, as Step 1's difficulty note predicted.
  - Public surface renamed to mirror Python/Rust: `CodebaseRow`,
    `SearchCodebase`, `GetCodeContext` (word-boundary sed; test call sites
    followed mechanically).
  - Live A/B: `cmd/codebase_ab/main.go` (GO_ blocks, fresh `LoadSettings`,
    exit-code grading, argv query override) + `tests/run_codebase_ab_go.sh`
    (Go twin of `run_codebase_ab.sh`; the query is extracted from
    `tests/live_codebase_ab.py`, so all halves pin the same question by
    construction) → **LIVE_AB_PARITY: PASS**; transcript committed at
    `tests/ab_codebase_transcript_go.md`.
  - New tests: `core/agent_codebase_test.go` (no-index structured error;
    two-step turn through the full engine with a local embedding double and
    scripted LLM), parity_test.go extended (2 schemas + contract string +
    full-equality prompt check), engine_test.go re-pinned (4→6 tools).
- **Issues / gotchas**
  - **The first live A/B run showed a stage-2 "mismatch" — it was my own
    driver.** Python's `print(top_fn)` appends a trailing newline; the Go
    driver's `fmt.Print` did not, so the `GO_TOPFN_END` marker glued onto
    the block's last line and the awk extractor swallowed everything after
    it. Fixed with `fmt.Println`; re-run: top-k AND top-fn byte-identical.
    Lesson: the extraction markers are part of the A/B contract — print
    semantics must match across halves, or the diff lies.
  - **Stale baseline figure.** The November transcript recorded an
    8343-byte stage-2 block; the asset snapshot changed outside git
    (8343→8999) — `assets/object-detection/start_watchdog.py` shows no git
    history/status output, so it is not a repo change to chase. The Go twin
    transcript records the current figures honestly.
  - **Turn-level status-cue counts differ** (PY 9 vs GO 8 search calls) —
    nondeterministic model behavior; turns are recorded, never diffed, per
    the runner's header convention.
  - Serializer trap avoided by reading first: `jsonObject` renders its
    unexported fields as `{}` under Go's encoder, so the success envelope
    needed an exported struct (`codebaseSearchEnvelope`).
  - Missing-arg convention documented in-code: `"Tool call failed: missing
    'query'/'source' argument"` instead of Python's pydantic ValidationError
    body — same pattern as `investigateDevice`'s missing `command_id`.
- **Time** — one context window; no reliable per-session clock kept. Bulk
  went into pinning ground truth (wrapper branches, schema generation, tool
  order, prompt assembly order) before writing code — same pattern as
  Steps 4–6.
- **Difficulty read:** low-medium. The engine fold, dispatch plumbing, and
  settings binding already carried the shape of a tool call from Phase 8, so
  the production code was mostly registration; the real work was the A/B
  extraction artifact (a self-inflicted "parity" failure) and keeping the
  honest-baseline story straight. Step 3 (close: report + README + §9
  ticks) is next and is documentation-only.

### Step 3 — Close: report + README + §9 ticks + final state ✅ DONE 2026-12-11

- **Delivered**
  - README: the tools list now names all six tools with the Go track marked
    done (Rust first, then Go); the test block counts corrected to reality
    (133 top-level Go Test funcs; 12 vitest tests — 9 `App.test.tsx` +
    3 `approvalFormat.test.ts`); new section documenting the codebase live
    A/B (`tests/run_codebase_ab{,_go}.sh`, byte-identical grading contract).
  - `go_migration.md`: Phase 9 header marked ✅; **every §9 acceptance
    checklist line ticked with an evidence note** — 15 lines total (10
    product + 5 Phase-9), zero remaining unticked. The window-close /
    zombie-goroutine clause is ticked with a mechanism note (run ctx derives
    from the Wails app ctx, `app.go:65–73`; stream loop aborts on
    `ctx.Err()`, `llm.go:262`) and an honest caveat that the clause is not
    headlessly pinned — same precedent as the camera live-check deferral.
  - `core/agent_codebase_test.go`: +`TestEngineSearchCodebaseEmbeddingsDownTurnTerminates`
    (+110 lines) — the last unticked §9 no-crash-matrix row. Pins the
    contract SHAPE: readable error as an ordinary tool message, turn
    terminates, embeddings endpoint hit exactly once (no retry storm). No
    Python twin exists for this row; the Go test is the first pin, contract
    checked against documented Python behaviour (raw exception → tool_node
    catch-all, agent.py:561 → loop survives).
  - This report: Step 3 entry, per-step-state bullet, inventory-block
    header updated, final-state paragraph replacing "where to resume".
    **Go migration complete: Phases 0–9 all executed and committed.**
- **Issues / gotchas**
  - The README's test-count claims were stale twice over: "132 top-level"
    (now 133 with the embeddings-down test) and "UI component tests (5),
    ported 1:1 from tests/test_main.py's scenarios" — vitest actually runs
    12, and `tests/test_main.py` holds 8 scenario functions, so "1:1" was
    never literally true. Counting must be scoped: a naive grep over
    `src/instar-wiki-agent-go` returns 1517 `^func Test` matches because of
    the vendored `wails-2.17.0` tree (excluded from `go test ./...` by the
    nested go.mod module boundaries at `v2/`, `v3/`, `tools/*/`).
  - The pinned embeddings-down error string ends in `\n` — that trailing
    byte is `http.Error`'s Fprintln, an honest byte of Go's error shape,
    not a typo. Documented in the test header so nobody "fixes" it.
  - Turn-level status-cue counts differ between A/B halves (nondeterministic
    27B model) — recorded, never diffed, per the runner's header convention.
  - §9's packaged-binary line is ticked WITH the documented Phase-7
    deviation note attached (EN PASS, DOWN PASS, four time-based DE draws,
    zero structural violations; headless DE A/B proves the structure;
    re-roll = `tests/smoke_packaged_go.py de`). `smoke_go_2026-11-13.txt`
    ending in SMOKE VERDICT: FAIL is that recorded deviation, not a new
    failure.
- **Time** — one context window; documentation-only step plus one new test.
- **Difficulty read:** low. Steps 1–2 did the parity and A/B work; Step 3
  is bookkeeping — but bookkeeping that caught two stale README claims and
  one unpinned contract row, which is exactly why the close step exists.

### Steps 6–7 + Phase 9 Step 1 — remaining scope (verified inventory, 2026-11-16, updated 2026-12-11 — Phase 8 COMPLETE, Phase 9 COMPLETE — GO MIGRATION FINISHED)

*Not step entries — Steps 6–7 closed green on 2026-12-10 (Steps 2–5 closed
earlier, see the entries above), and Phase 9 Step 1 closed the same day.
This block is the state of the code read, not remembered, so the next
session resumes from a file: what exists, what is missing, where.*

**Present in the tree (state as of Step 5 close)**

- Command & device layer, all reachable from the bound API (Step 4 wired
  the last link): `ValidateChanges`, `FormatChangeLines`, `NewPlanID`,
  `CommandReference()` (core/commands.go:869), `ParseFlat` / `ParseGroup`,
  `DeviceRequest`, `BuildWrite`, and the write path itself — `ExecutePlan`
  (core/camera.go:284), now reached via `Resume` (core/resume.go) — the
  ONLY entry point; the LLM tool surface still cannot call it. Correction to Step 1's "deliberate dead code" line
  (updated Step 4): its *primitives* were tested first; `ExecutePlan`
  itself now has direct coverage — `core/resume_test.go` drives it through
  `Resume` (approved-executes-once pins the exact 2 reads + 1 write
  arithmetic, the failed-write path pins `response="301"` → ok:false);
  Step 6's invariant suite now owns the end-to-end proof through the full
  engine (5 `TestInvariant*` tests in `core/invariants_test.go`, green).
- `NoCameraMessage` guard (core/camera.go:144): present, never triggered.
- `CameraSystemRules` (core/config.go:76): present verbatim, never appended
  to any prompt.
- Wire contract for the gate: `EventApproval` (core/events.go:15) is now
  EMITTED by the `RunStream` terminal fork (Step 3); `StatusExecuting` /
  `StatusRejecting` (core/events.go:25–26) are EMITTED by `Resume` (Step 4)
  as the resume cues; the `approval` event's `plan_id` / `changes` /
  `expires_in_seconds` fields are what `ApprovalPanel` reads (wired in
  Step 5).
- The engine's terminal fold already *handles* approval: `collect()`
  (core/agent.go:254) ends the run on `EventApproval` and returns
  `ApprovalPending` (core/agent.go:276–279, :296–298). When the tools land,
  the fold is already right.
- Frontend groundwork: the full `AgentEvent` wire types including `approval`,
  `executing` / `rejecting`, `pair?` (frontend/src/agent.ts:20–24) and all
  eight approval strings verbatim EN+DE (frontend/src/i18n.ts, key block
  L20–28, EN values L53–60, DE block around L88).

**Per-step state**

- **Step 2 — `investigate_device` (read-only): DONE 2026-11-20 ✅.** See the
  step entry above: `investigateDevice` + dispatch + schema + full
  `SystemPrompt` (core/agent.go), per-call `LoadSettings` in all three
  shells, 12 new tests, five green gates including the live A/B pass.
- **Step 3 — `propose_device_changes` + approval pause: DONE 2026-11-21 ✅.**
  See the step entry above: `proposeDeviceChanges` + `ProposeSchema` + the
  terminal fork in `core/agent.go`, the parking store + `changesJSON` +
  invalid-JSON mapper in `core/approvals.go`, 5 new byte-pinned tests in
  `core/propose_test.go`, parity harness green on `propose_schema`, five
  green gates including the camera-less boot calling the new tool.
- **Step 4 — `ResolveApproval` + server-side gates: DONE 2026-11-30 ✅.**
  See the step entry above: `Resume` (core/resume.go) as the ONLY path into
  `ExecutePlan`, the `runLoop` resume entry in core/agent.go, the
  `ResolveApproval` bound method in app.go sharing `StreamQuery`'s
  single-run slot (parked runs AND their resumes covered), 9 new
  `TestResume*` tests pinning cue-before-consume order, the 2-reads
  +1-write execute-once arithmetic, zero-write invariants and
  single-consumption semantics, five green gates.
- **Step 5 — `ApprovalPanel` UI (EN/DE) + composer lock: DONE 2026-12-09
  ✅.** See the step entry above: `approvalFormat.ts` (byte-verified against
  live Python), `components/ApprovalPanel.tsx` (verbatim Rust port),
  `App.tsx` rewire (`PendingApproval`, `resumeIdxRef` busy management,
  composer lock), four approval scenarios in `App.test.tsx`, three unit pins
  in `approvalFormat.test.ts`, five green gates.
- **Step 6 — invariant suite (httptest camera + scripted LLM): DONE 2026-12-10
  ✅.** See the step entry above: `core/invariants_test.go` (5
  `TestInvariant*` end-to-end proofs through the full engine — zero set*
  before decision, one merged full-field write after approve with the
  wire-order query byte-pinned, read-back verified, reject/wrong-id
  zero-writes, flat odattr flow, camera-unset guards), five green gates.
- **Step 7 — Close + live check: DONE 2026-12-10 ✅.** Live check recorded
  as deferred by design — no camera is reachable from this box, EVIDENCED not
  assumed: `.env` sets a camera URL (192.168.2.224) but probes returned HTTP
  000 (timeout) / curl exit 6 (host unreachable) / curl exit 7 (connection
  refused) — so per the plan's own fallback (`go_migration.md` Step 7,
  "If no camera is reachable…") the Step-6 httptest suite is the exit
  criterion. §9 Phase 8 lines ticked (three fully-evidenced lines; two
  compound lines with Phase-9 clauses left unticked on purpose — reasoning
  in the plan's Step-7 Gate paragraph). Phase 8 header marked ✅.
- **Phase 9 Step 2 — Tool wiring + two-step turn + live A/B: DONE
  2026-12-11 ✅.** See the step entry above: `searchCodebaseTool` +
  `getCodeContextTool` wrappers (branch-for-branch vs `agent.py:346–378`),
  `SearchCodebaseSchema`/`GetCodeContextSchema` (byte-exact vs live
  `convert_to_openai_tool`), 6-tool order pinned, `CodebaseRules` appended
  LAST in the system prompt (parity prompt check upgraded prefix → FULL
  equality), exported `CodebaseRow`/`SearchCodebase`/`GetCodeContext`,
  live A/B PASS (top-k + stage-2 block byte-identical; transcript committed
  at `tests/ab_codebase_transcript_go.md`), five green gates.
- **Phase 9 Step 1 — `core/codebase.go` RAG layer: DONE 2026-12-10 ✅.**
  See the step entry above: `searchCodebase` / `loadCodeIndex` / `embedQuery`
  / `cosine32` / `getCodeContext` + `CodebaseConfig` env wiring + `Embed`
  in llm.go, 10 tests (all four Python error shapes byte-pinned), five green
  gates. Artifact audit corrected the plan's figure: real index is 2474
  chunks / 96 files / 1024-d, not 621 / 35.
- **Phase 9 Step 2 — Tool wiring + two-step turn + live A/B: DONE
  2026-12-11 ✅.** See the step entry above: `searchCodebaseTool` +
  `getCodeContextTool` wrappers (branch-for-branch vs `agent.py:346–378`),
  `SearchCodebaseSchema`/`GetCodeContextSchema` (byte-exact vs live
  `convert_to_openai_tool`), 6-tool order pinned, `CodebaseRules` appended
  LAST in the system prompt (parity prompt check upgraded prefix → FULL
  equality), exported `CodebaseRow`/`SearchCodebase`/`GetCodeContext`,
  live A/B PASS (top-k + stage-2 block byte-identical; transcript committed
  at `tests/ab_codebase_transcript_go.md`), five green gates.
- **Phase 9 Step 3 — Close: DONE 2026-12-11 ✅.** See the step entry above:
  README counts corrected (133 Go / 12 vitest) + six-tools list + codebase
  A/B section, Phase 9 header ✅, all 15 §9 checklist lines ticked with
  evidence notes, embeddings-down contract pinned as the first Go-side test,
  gates re-run green. **Phase 9 complete — all Go phases executed,
  committed. The Go migration is DONE.**

**Final state (2026-12-12):** the Go migration is **DONE**. Phases 0–9 all
executed and committed; every §9 acceptance-checklist line is ticked with an
evidence note. One recorded deferral stands, deliberate and documented:
the window-close/zombie-goroutine clause — mechanism implemented
(`app.go:65–73`, `llm.go:262`), not headlessly pinned, noted inline on the
§9 line. The camera live check — deferred 2026-12-10 while the camera was
unreachable — was CLOSED 2026-12-12: the state-independent driver
`cmd/live_camera/main.go` ran green end-to-end against 192.168.2.224
(approve moved a real value, revert restored it, reject left 82 lines
identical, exit 0); evidence in `tests/live_camera_transcript_go.md`. There
is nothing left to resume on the Go track; this report is the comparison
baseline for the Rust migration (`rust_migration_report.md`) and for the
culminating `MIGRATION_REPORT.md`.

Reference facts for Step 2, read not remembered: the real index holds
**2474 chunks / 96 files / 1024-d vectors** (`db/object_detection/code_index.json`,
gitignored, 72 MB; the plan's 621/35 figure at go_migration.md L1229 was
stale — corrected in this report, the plan line is left as history with the
correction noted in the Phase 9 Step 1 gate paragraph); embeddings via
`qwen3-embedding:0.6b`; Go reads the static JSON artifact dual-path
(`{db}/{collection}/code_index.json` then `{db}/code_index.json`), no
SQLite/HNSW/Chroma; `scripts/build_code_db.py` stays Python-only,
deliberately not ported. Phase 8 is COMPLETE; its live camera check was
deferred 2026-12-10 (camera unreachable) and CLOSED 2026-12-12 with the
green live run described in the Step-7 UPDATE block above. Phase 9 Step 2
baseline fact: the live A/B stage-2 block is now **8999 bytes** on both
halves (the November transcript's 8343 predates an out-of-git asset snapshot
change); the A/B query of record is `"how are object detection events queued
and processed by the worker"`, extracted from `tests/live_codebase_ab.py` by
`tests/run_codebase_ab_go.sh`.
