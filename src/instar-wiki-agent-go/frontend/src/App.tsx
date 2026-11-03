// App.tsx — Phase 1 placeholder harness.
//
// Its ONLY job is to prove the frozen IPC contract end-to-end: send()
// kicks off a turn, subscribe() receives the AgentEvent stream, and the
// terminal events end the turn. In a plain browser it runs against
// makeMockTransport() (agent.ts), in the Wails shell against the Go
// engine (Phase 4). The real UI (components/, ApprovalPanel, i18n
// segmented control) is Phase 5 and will replace this file.

import {useEffect, useRef, useState} from "react";
import {transport} from "./agent";
import type {AgentEvent} from "./agent";
import "./theme.css";
import "./style.css";

type Bubble = {role: "user" | "assistant"; text: string};

function App() {
    const [bubbles, setBubbles] = useState<Bubble[]>([]);
    const [cue, setCue] = useState<string>("");
    const [busy, setBusy] = useState(false);
    const [draft, setDraft] = useState("");
    const finalRef = useRef<{text: string}>({text: ""});

    // e2e probe (Phase 4, step 15): every raw event is logged to the
    // webview console (step 15 literal) and, when the vite dev server
    // serves a `frontend/e2e.json` with {q, capture}, one turn is fired
    // on load and each event is POSTed (sequentially, so capture order =
    // wire order) so the UI→Go→Ollama→UI round-trip is assertable
    // headlessly. Disposable — Phase 5 replaces this file.
    const captureRef = useRef<string | null>(null);
    const captureQueue = useRef<Promise<unknown>>(Promise.resolve());

    function capture(e: AgentEvent) {
        if (!captureRef.current) {
            return;
        }
        captureQueue.current = captureQueue.current.then(
            () =>
                fetch(captureRef.current as string, {
                    method: "POST",
                    headers: {"Content-Type": "application/json"},
                    body: JSON.stringify(e),
                    keepalive: true,
                }).catch(() => {
                    /* capture is best-effort */
                }),
        );
    }

    useEffect(() => {
        return transport.subscribe((e: AgentEvent) => {
            console.log("[wiki-agent event]", JSON.stringify(e));
            capture(e);
            switch (e.kind) {
                case "status":
                    setCue(e.code === "search" ? "Searching the wiki" : "Thinking");
                    break;
                case "token":
                    finalRef.current.text += e.text;
                    setBubbles((prev) => {
                        const next = [...prev];
                        const last = next[next.length - 1];
                        if (last && last.role === "assistant") {
                            next[next.length - 1] = {role: "assistant", text: finalRef.current.text};
                        } else {
                            next.push({role: "assistant", text: finalRef.current.text});
                        }
                        return next;
                    });
                    break;
                case "done":
                case "error":
                case "approval":
                    if (e.kind === "done" && !finalRef.current.text) {
                        setBubbles((prev) => [...prev, {role: "assistant", text: e.text}]);
                    }
                    if (e.kind === "error") {
                        setBubbles((prev) => [...prev, {role: "assistant", text: "Something went wrong: " + e.text}]);
                    }
                    if (e.kind === "approval") {
                        setBubbles((prev) => [...prev, {role: "assistant", text: "Plan ready for approval (ApprovalPanel lands in Phase 8): " + e.plan_id}]);
                    }
                    setCue("");
                    setBusy(false);
                    break;
            }
        });
    }, []);

    async function runQuery(query: string) {
        setBusy(true);
        setCue("Thinking");
        setBubbles((prev) => [...prev, {role: "user", text: query}]);
        finalRef.current = {text: ""};
        await transport.send(query);
    }

    function send() {
        const q = draft.trim();
        if (!q || busy) {
            return;
        }
        setDraft("");
        void runQuery(q);
    }

    // e2e auto-fire: fire once on load when the probe config is present.
    useEffect(() => {
        fetch("./e2e.json", {cache: "no-store"})
            .then((res) => (res.ok ? res.json() : null))
            .then((cfg: {q?: string; capture?: string} | null) => {
                if (!cfg || typeof cfg.q !== "string" || !cfg.q.trim()) {
                    return; // no probe config — normal interactive mode
                }
                if (typeof cfg.capture === "string") {
                    captureRef.current = cfg.capture;
                }
                void runQuery(cfg.q.trim());
            })
            .catch(() => {
                /* no probe config — normal interactive mode */
            });
    }, []);

    return (
        <div id="App">
            <div id="header">
                <strong>INSTAR Wiki</strong>
                <button onClick={() => { setBubbles([]); setCue(""); }}>New chat</button>
            </div>
            <div id="thread">
                {bubbles.map((b, i) => (
                    <div key={i} className={"bubble " + b.role}>
                        <span className="role">{b.role === "user" ? "You" : "Agent"}</span>
                        <span className="text">{b.text}</span>
                    </div>
                ))}
                {busy && <div className="status-cue">{cue}</div>}
            </div>
            <div id="composer">
                <textarea
                    value={draft}
                    disabled={busy}
                    placeholder="Type your question here, e.g. 'How do I configure the INSTAR MQTT Broker?'"
                    onChange={(e) => setDraft(e.target.value)}
                    onKeyDown={(e) => {
                        if (e.key === "Enter" && !e.shiftKey) {
                            e.preventDefault();
                            void send();
                        }
                    }}
                />
                <button disabled={busy || !draft.trim()} onClick={() => void send()}>Send</button>
            </div>
            <footer className="footnote">
                Phase 1 contract harness — the full UI (components, ApprovalPanel,
                language control) arrives in Phase 5.
            </footer>
        </div>
    );
}

export default App;
