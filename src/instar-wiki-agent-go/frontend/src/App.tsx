// App.tsx — Phase 5 (plan steps 16–19): the real UI.
//
// One *turn* owns the whole reply lifecycle (§3.2), so the status cue always
// renders in its Streamlit position — between the user bubble and the answer:
//
//   user bubble
//   [shimmer cue]  Thinking… → Searching the wiki… → (collapses to) Thought
//   answer (streams token-by-token)     — or, on failure: an error cue and
//   NOTHING else. A failed turn never creates an assistant message.
//
// Driven through the frozen Transport (agent.ts): the Wails shell in
// production, the scripted mock in a plain browser. Events arrive on the
// subscription; terminal events (done/error/approval) end the turn. The
// Phase 4 e2e.json probe (auto-fire + capture POST) survives here for the
// headless live smoke; its console-only harness UI does not.

import {useEffect, useRef, useState} from "react";
import {transport} from "./agent";
import type {AgentEvent} from "./agent";
import {t, type Lang} from "./i18n";
import {Header} from "./components/Header";
import {MessageBubble} from "./components/MessageBubble";
import {StatusCue, type CueTone} from "./components/StatusCue";
import {ApprovalPanel, type ApprovalPlan, type Decision} from "./components/ApprovalPanel";
import {Composer} from "./components/Composer";
import {SuggestionPills} from "./components/SuggestionPills";
import "./theme.css";

interface Cue {
    tone: CueTone;
    text: string;
}

/** One pending camera plan (the terminal `approval` payload) + its decision. */
interface PendingApproval {
    plan: ApprovalPlan;
    /** `null` until the user clicks; frozen on the chosen decision after. */
    decision: Decision | null;
}

interface Turn {
    user: string;
    /** The answer, "" while it has not started (a failed turn stays ""). */
    assistant: string;
    /** Narration after the decision (the resumed run); "" until one is made. */
    resume: string;
    cue: Cue;
    /** Present when this turn paused on a camera plan (Phase 8). */
    approval?: PendingApproval;
}

// Localized cue label for a wire status code (exact wire codes: agent.ts).
function statusLabel(code: string, lang: Lang): {tone: CueTone; text: string} {
    const s = t(lang);
    const tone = code as CueTone;
    switch (code) {
        case "thinking":
            return {tone, text: s.thinking};
        case "search":
            return {tone, text: s.search};
        case "executing":
            return {tone, text: s.executing};
        case "rejecting":
            return {tone, text: s.rejecting};
        default:
            // Unknown code: don't crash — rest state, raw code as the label.
            return {tone: "thought", text: code};
    }
}

// e2e probe (Phase 4 carry-over): the vite dev server may serve an
// `e2e.json` with {q, capture} — then one turn is fired on load and every
// wire event is POSTed (sequentially, so capture order = wire order) so a
// headless window run is assertable. Invisible without the file.
interface E2eProbe {
    q: string | null;
    capture: string | null;
    fired: boolean;
}

async function loadE2eProbe(): Promise<E2eProbe> {
    try {
        const res = await fetch("./e2e.json", {cache: "no-store"});
        if (!res.ok) {
            return {q: null, capture: null, fired: false};
        }
        const cfg = (await res.json()) as {q?: string; capture?: string};
        if (typeof cfg.q !== "string" || !cfg.q.trim()) {
            return {q: null, capture: null, fired: false};
        }
        return {
            q: cfg.q,
            capture: typeof cfg.capture === "string" ? cfg.capture : null,
            fired: false,
        };
    } catch {
        return {q: null, capture: null, fired: false}; // no probe — normal use
    }
}

function App() {
    const [lang, setLang] = useState<Lang>("en");
    const [turns, setTurns] = useState<Turn[]>([]);
    const [active, setActive] = useState(false);
    const [draft, setDraft] = useState("");
    const threadRef = useRef<HTMLDivElement>(null);
    const busyRef = useRef(false); // synchronous double-submit guard
    // Non-null while a decision's resume stream is in flight: token events
    // are then routed into that turn's `resume` narration instead of the
    // proposal/answer bubble. Cleared by the resume's terminal event.
    const resumeIdxRef = useRef<number | null>(null);
    const probeRef = useRef<E2eProbe | null>(null);
    const captureRef = useRef<string | null>(null);
    const captureQueueRef = useRef<Promise<unknown>>(Promise.resolve());

    const strings = t(lang);

    /** True while any turn holds a plan the user has not yet decided. */
    const hasPendingPlan = (ts: readonly Turn[]) =>
        ts.some((t) => t.approval !== undefined && t.approval.decision === null);

    // Keep the thread pinned to the latest content.
    useEffect(() => {
        const el = threadRef.current;
        if (el) {
            el.scrollTop = el.scrollHeight;
        }
    }, [turns, active]);

    // Sequential capture so hook order == wire order (Phase 4 lesson).
    function capture(e: AgentEvent) {
        if (!captureRef.current || !probeRef.current) {
            return;
        }
        const url = captureRef.current;
        captureQueueRef.current = captureQueueRef.current.then(
            () =>
                fetch(url, {
                    method: "POST",
                    headers: {"Content-Type": "application/json"},
                    body: JSON.stringify(e),
                    keepalive: true,
                }).catch(() => {
                    /* capture is best-effort */
                }),
        );
    }

    // The engine's event stream → the newest turn (single-run guard on the
    // Go side means there is always at most one in-flight turn).
    useEffect(
        () =>
            transport.subscribe((e: AgentEvent) => {
                capture(e);
                if (e.kind === "status") {
                    const cue = statusLabel(e.code, lang);
                    patchLast((turn) => ({...turn, cue}));
                } else if (e.kind === "token") {
                    // Capture the routing decision NOW, at event time: the ref
                    // may change before React flushes the patch below. While a
                    // decision's resume is in flight the same wire events flow
                    // over this one subscription, and the narration belongs to
                    // the decided turn's `resume` field, not its answer bubble.
                    const resuming = resumeIdxRef.current !== null;
                    patchLast((turn) => ({
                        ...turn,
                        // First token: the shimmering cue collapses to done.
                        cue:
                            turn.cue.tone === "thought"
                                ? turn.cue
                                : {tone: "thought", text: t(lang).thought},
                        ...(resuming
                            ? {resume: turn.resume + e.text}
                            : {assistant: turn.assistant + e.text}),
                    }));
                } else if (e.kind === "approval") {
                    // Terminal: the run is parked on a camera plan — nothing
                    // written yet. Keep any narration as the proposal message,
                    // park the plan for the decision, set the "ready" cue.
                    // Also arrives mid-resume when the model re-proposes after
                    // a decision (main.py L241-245): the fresh plan replaces
                    // the decided one and locks the composer again.
                    resumeIdxRef.current = null;
                    patchLast((turn) => ({
                        ...turn,
                        cue: {tone: "approval", text: t(lang).approval_ready},
                        approval: {
                            plan: {
                                plan_id: e.plan_id,
                                changes: e.changes,
                                expires_in_seconds: e.expires_in_seconds,
                            },
                            decision: null,
                        },
                    }));
                    endTurn();
                } else if (e.kind === "done") {
                    // Terminal. Its full text is the token concat by design —
                    // the bubble already shows it. Zero tokens → no-response,
                    // but only on the ask path: Rust's decideTurn has no
                    // no-response check on the resume path either.
                    if (resumeIdxRef.current === null) {
                        patchLast((turn) =>
                            turn.assistant === ""
                                ? {...turn, cue: {tone: "no-response", text: t(lang).no_response}}
                                : turn,
                        );
                    }
                    resumeIdxRef.current = null;
                    endTurn();
                } else if (e.kind === "error") {
                    // Terminal. Error cue; the assistant bubble is never created.
                    resumeIdxRef.current = null;
                    patchLast((turn) => ({
                        ...turn,
                        cue: {tone: "error", text: `${t(lang).error_prefix}${e.text}`},
                    }));
                    endTurn();
                }
            }),
        [lang],
    );

    function patchLast(patch: (turn: Turn) => Turn) {
        setTurns((ts) => {
            if (ts.length === 0) {
                return ts;
            }
            const next = [...ts];
            next[next.length - 1] = patch(next[next.length - 1]);
            return next;
        });
    }

    function endTurn() {
        setActive(false);
        busyRef.current = false;
    }

    async function runAsk(rawQuery: string) {
        const q = rawQuery.trim();
        if (!q || busyRef.current || hasPendingPlan(turns)) {
            return; // the Go run-guard would refuse anyway; don't even ask
        }
        busyRef.current = true;
        const s = t(lang);
        setActive(true);
        setTurns((ts) => [
            ...ts,
            {user: q, assistant: "", resume: "", cue: {tone: "thinking", text: s.thinking}},
        ]);
        try {
            await transport.send(q);
        } catch (err) {
            // Command-level rejection (busy guard text, transport) — the same
            // "no answer" shape: an error cue, never an assistant message.
            busyRef.current = false;
            setActive(false);
            const s2 = t(lang);
            patchLast((turn) => ({
                ...turn,
                cue: {tone: "error", text: `${s2.error_prefix}${String(err)}`},
            }));
        }
    }

    /**
     * Decide a paused plan (Step 4's `ResolveApproval`) and receive the resumed
     * run. Mirrors `main.py::_render_approval_panel`'s decision path: freeze
     * the buttons + caption, consume the decision exactly once, stream the resume
     * narration as the turn's `resume` message, and handle the re-proposal
     * (`approval` again) by parking the fresh plan.
     *
     * The one architectural difference from the Rust track: Go's
     * `ResolveApproval` (app.go) is fire-and-forget — acquire → launch → nil —
     * so the resumed events arrive over the SAME subscription, not a per-call
     * callback. `resumeIdxRef` bridges the two: it routes token events into this
     * turn's `resume` field and is cleared by the resume's terminal event, which
     * also releases busy via `endTurn`. Rust's blocking command instead frees
     * busy in a `finally` after its stream ends.
     */
    function decideTurn(idx: number, decision: Decision) {
        const s = t(lang);
        if (busyRef.current) {
            return;
        }
        const plan = turns[idx]?.approval?.plan;
        if (!plan) {
            return;
        }
        busyRef.current = true;
        // Route the resume's token events into this turn's `resume` field.
        resumeIdxRef.current = idx;

        // Freeze the buttons and surface the executing/rejecting caption.
        patchLast((turn) =>
            turn.approval ? {...turn, approval: {...turn.approval, decision}} : turn,
        );
        // The resume's first status cue will be `executing` / `rejecting`.
        patchLast((turn) => ({
            ...turn,
            cue: {
                tone: decision === "approve" ? "executing" : "rejecting",
                text: decision === "approve" ? s.executing : s.rejecting,
            },
        }));
        setActive(true);

        transport.resolve(plan.plan_id, decision).catch((err) => {
            // Command-level rejection (run-guard, bad plan id) — the same
            // "no answer" shape as runAsk's catch. The happy path needs no
            // continuation here: the resume's terminal event releases busy.
            resumeIdxRef.current = null;
            patchLast((turn) => ({
                ...turn,
                cue: {tone: "error", text: `${s.error_prefix}${String(err)}`},
            }));
            endTurn();
        });
    }

    function newChat() {
        if (busyRef.current) {
            return; // never interrupt an in-flight stream
        }
        setTurns([]);
        setDraft("");
        setActive(false);
    }

    // e2e auto-fire: once, on load, when the probe config is present.
    useEffect(() => {
        let cancelled = false;
        void loadE2eProbe().then((probe) => {
            if (cancelled || !probe.q) {
                return;
            }
            probeRef.current = probe;
            if (probe.capture) {
                captureRef.current = probe.capture;
            }
            void runAsk(probe.q);
        });
        return () => {
            cancelled = true;
        };
        // eslint-disable-next-line react-hooks/exhaustive-deps
    }, []);

    return (
        <div className="app">
            <div className="app-inner">
                <Header strings={strings} lang={lang} onLangChange={setLang} onNewChat={newChat} />

                <div className="thread" ref={threadRef}>
                    {turns.length === 0 && !active && (
                        <SuggestionPills
                            title={strings.try_asking}
                            suggestions={strings.suggestions}
                            onPick={(s) => void runAsk(s)}
                        />
                    )}

                    {turns.map((turn, i) => {
                        // The decided turn is always the last one while its
                        // resume streams (a pending plan locks the composer),
                        // so the last-turn convention matches Rust's isLive.
                        const isLive = active && i === turns.length - 1;
                        return (
                            <div key={i} className="turn">
                                <div className="row-user">
                                    <div className="bubble">{turn.user}</div>
                                </div>
                                <StatusCue tone={turn.cue.tone} text={turn.cue.text} />
                                {turn.assistant !== "" && (
                                    <MessageBubble
                                        role="assistant"
                                        content={turn.assistant}
                                        streaming={isLive && !turn.approval}
                                    />
                                )}
                                {turn.approval && (
                                    <ApprovalPanel
                                        plan={turn.approval.plan}
                                        lang={lang}
                                        decision={turn.approval.decision}
                                        onDecide={(d) => void decideTurn(i, d)}
                                    />
                                )}
                                {turn.resume !== "" && (
                                    <MessageBubble
                                        role="assistant"
                                        content={turn.resume}
                                        streaming={isLive && turn.approval?.decision != null}
                                    />
                                )}
                            </div>
                        );
                    })}
                </div>

                <Composer
                    placeholder={strings.placeholder}
                    value={draft}
                    onChange={setDraft}
                    onSubmit={() => {
                        setDraft("");
                        void runAsk(draft);
                    }}
                    disabled={active || hasPendingPlan(turns)}
                />
            </div>
        </div>
    );
}

export default App;
