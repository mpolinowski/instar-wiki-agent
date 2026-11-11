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
import {Composer} from "./components/Composer";
import {SuggestionPills} from "./components/SuggestionPills";
import "./theme.css";

interface Cue {
    tone: CueTone;
    text: string;
}

interface Turn {
    user: string;
    /** The answer, "" while it has not started (a failed turn stays ""). */
    assistant: string;
    cue: Cue;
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
    const probeRef = useRef<E2eProbe | null>(null);
    const captureRef = useRef<string | null>(null);
    const captureQueueRef = useRef<Promise<unknown>>(Promise.resolve());

    const strings = t(lang);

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
                    patchLast((turn) => ({
                        ...turn,
                        // First token: the shimmering cue collapses to done.
                        cue:
                            turn.cue.tone === "thought"
                                ? turn.cue
                                : {tone: "thought", text: t(lang).thought},
                        assistant: turn.assistant + e.text,
                    }));
                } else if (e.kind === "approval") {
                    // Terminal. The ApprovalPanel lands in Phase 8; for now the
                    // turn rests in the "ready" state (main.py's approval cue).
                    patchLast((turn) => ({
                        ...turn,
                        cue: {tone: "approval", text: t(lang).approval_ready},
                    }));
                    endTurn();
                } else if (e.kind === "done") {
                    // Terminal. Its full text is the token concat by design —
                    // the bubble already shows it. Zero tokens → no-response.
                    patchLast((turn) =>
                        turn.assistant === ""
                            ? {...turn, cue: {tone: "no-response", text: t(lang).no_response}}
                            : turn,
                    );
                    endTurn();
                } else if (e.kind === "error") {
                    // Terminal. Error cue; the assistant bubble is never created.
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
        if (!q || busyRef.current) {
            return; // the Go run-guard would refuse anyway; don't even ask
        }
        busyRef.current = true;
        const s = t(lang);
        setActive(true);
        setTurns((ts) => [
            ...ts,
            {user: q, assistant: "", cue: {tone: "thinking", text: s.thinking}},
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

                    {turns.map((turn, i) => (
                        <div key={i} className="turn">
                            <div className="row-user">
                                <div className="bubble">{turn.user}</div>
                            </div>
                            <StatusCue tone={turn.cue.tone} text={turn.cue.text} />
                            {turn.assistant !== "" && (
                                <MessageBubble
                                    role="assistant"
                                    content={turn.assistant}
                                    streaming={active && i === turns.length - 1}
                                />
                            )}
                        </div>
                    ))}
                </div>

                <Composer
                    placeholder={strings.placeholder}
                    value={draft}
                    onChange={setDraft}
                    onSubmit={() => {
                        setDraft("");
                        void runAsk(draft);
                    }}
                    disabled={active}
                />
            </div>
        </div>
    );
}

export default App;
