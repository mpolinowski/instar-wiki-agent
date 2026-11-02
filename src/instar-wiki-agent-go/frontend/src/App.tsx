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

    useEffect(() => {
        return transport.subscribe((e: AgentEvent) => {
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

    async function send() {
        const q = draft.trim();
        if (!q || busy) {
            return;
        }
        setDraft("");
        setBusy(true);
        setCue("Thinking");
        setBubbles((prev) => [...prev, {role: "user", text: q}]);
        finalRef.current = {text: ""};
        await transport.send(q);
    }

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
