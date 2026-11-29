// agent.ts — the frozen UI-side IPC contract (plan §4.3, "frozen in
// Phase 1"). The Go side emits core.AgentEvent over event name
// EVENT_NAME; this file defines the TS mirror and the Transport surface.
// The Go types in core/events.go are the source of truth; any change
// lands in BOTH files in the same step.
//
// Two transports behind one interface:
//   - wailsTransport:  production — Wails runtime events + bound method.
//   - mockTransport:   the Vite-HMR dev loop (decision A) + component
//     tests — plays back a scripted event sequence, zero Go required.

import {EventsOn} from "../wailsjs/runtime/runtime";
import {OpenURL, ResolveApproval, StreamQuery} from "../wailsjs/go/main/App";

/** The frozen wire event (Go core.AgentEvent — 1:1).
 *  pair: server-resolved wiki language pair ("EN"/"DE"), present on the
 *  terminal events it was set on (omitempty ⇒ optional on every member).
 */
export type AgentEvent =
    | {kind: "status"; code: "thinking" | "search" | "executing" | "rejecting"}
    | {kind: "token"; text: string}
    | {kind: "done"; text: string; pair?: string}
    | {kind: "approval"; plan_id: string; changes: unknown[]; expires_in_seconds: number; pair?: string}
    | {kind: "error"; text: string; pair?: string};

/** Event name the Go shell emits on (Go core.EventName). */
export const EVENT_NAME = "wiki-agent/event";

export type EventCallback = (event: AgentEvent) => void;

/** Terminal events end the turn (done, approval, error). */
export function isTerminal(e: AgentEvent): boolean {
    return e.kind === "done" || e.kind === "approval" || e.kind === "error";
}

export interface Transport {
    /** Subscribe to engine events. Returns an unsubscribe function. */
    subscribe(cb: EventCallback): () => void;
    /** Start one turn; rejects with the shell's error, resolves once kicked off. */
    send(query: string): Promise<void>;
    /**
     * Decide on a parked approval (step 4; the ApprovalPanel UI is step 5).
     * The CONTINUATION arrives as events over the same channel — done, error
     * (a rejected/expired plan re-narrates; a not-found id terminates with
     * the pinned Go message). Rejects with the shell's guard error (run
     * still in flight, bad arguments); the engine's own failures are events.
     */
    resolve(planID: string, decision: "approve" | "reject"): Promise<void>;
}

// ---------------------------------------------------------------------------
// Production: Wails runtime events + bound StreamQuery.
// ---------------------------------------------------------------------------

export const wailsTransport: Transport = {
    subscribe(cb) {
        return EventsOn(EVENT_NAME, (e: AgentEvent) => cb(e));
    },
    send(query) {
        return StreamQuery(query);
    },
    resolve(planID, decision) {
        return ResolveApproval(planID, decision);
    },
};

// ---------------------------------------------------------------------------
// Dev loop (decision A) + tests: scripted event playback.
// ---------------------------------------------------------------------------

export type ScriptedStep = readonly [delayMs: number, event: AgentEvent];

export function makeMockTransport(script: readonly ScriptedStep[] = defaultScript): Transport {
    let listener: EventCallback | null = null;
    let timers: ReturnType<typeof setTimeout>[] = [];
    return {
        subscribe(cb) {
            listener = cb;
            return () => {
                listener = null;
                timers.forEach(clearTimeout);
                timers = [];
            };
        },
        send(_query) {
            // Reset per run: subscribers attach in useEffect before send.
            timers.forEach(clearTimeout);
            timers = [];
            let at = 0;
            for (const [delay, event] of script) {
                at += delay;
                timers.push(setTimeout((ev: AgentEvent) => listener?.(ev), at, event));
            }
            return Promise.resolve();
        },
        // Dev loop has no engine: a decision cannot park or resume anything.
        // Resolve after the scripted turn completes so UI state (busy slot)
        // settles the same way as in production; the "decision" itself is
        // not exercised until the step-5 panel wires it.
        resolve(_planID, decision) {
            if (decision !== "approve" && decision !== "reject") {
                return Promise.reject(new Error("decision must be 'approve' or 'reject'"));
            }
            return Promise.resolve();
        },
    };
}

/**
 * The default mock script mirrors one real turn (plan §3.1 sequence):
 * think → search → token fragments → terminal done.
 */
const defaultScript: ScriptedStep[] = [
    [50, {kind: "status", code: "thinking"}],
    [300, {kind: "status", code: "search"}],
    [400, {kind: "token", text: "This is the "}],
    [60, {kind: "token", text: "mock "}],
    [60, {kind: "token", text: "transport. "}],
    [60, {kind: "done", text: "This is the mock transport. Wire the Go engine in Phase 4."}],
];

// ---------------------------------------------------------------------------
// Transport selection: Wails when the host bridge exists, else the mock —
// so `npm run dev` in a plain browser drives the whole UI with zero Go.
// ---------------------------------------------------------------------------

export function isWailsAvailable(): boolean {
    // The Wails v2 host injects its bridge on window.go at startup.
    return typeof window !== "undefined" && (window as unknown as Record<string, unknown>)["go"] !== undefined;
}

export const transport: Transport = isWailsAvailable() ? wailsTransport : makeMockTransport();

/**
 * Open a URL in the **system browser** (bound `App.OpenURL`, Go side
 * validates the scheme and the Rust Refused text is byte-pinned there).
 * Refused/transport failures are logged, never thrown into the UI.
 * In a plain browser (mock transport) there is no Go shell to ask, so
 * the call is a no-op — the link still renders, clicks just warn.
 */
export function openUrl(url: string): void {
    if (!isWailsAvailable()) {
        console.warn("[openUrl] no Wails shell; ignoring", url);
        return;
    }
    void OpenURL(url).catch((err) => {
        console.warn("[openUrl]", err);
    });
}
