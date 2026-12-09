/**
 * Phase 6 (plan step 21) — the React ports of the four `tests/test_main.py`
 * scenarios, mirrored 1:1 (plus the German-interface toggle the Rust track
 * also carries). The fake replaces the `./agent` `transport` (the React
 * analog of patching `instar_wiki_agent.agent.stream_query` before `AppTest`
 * runs `main.py`), so these exercise the REAL UI — components, turn state,
 * cue lifecycle, token reassembly, error handling — with **no Ollama, no
 * network, and no Wails bridge** (jsdom only).
 *
 * The mock shapes are the Python ones, verbatim
 * (`tests/test_main.py::_patch_stream_ok` / `_patch_stream_error`):
 *   ok:    status thinking → status search → token×3 → done
 *   error: status thinking → error "boom: simulated failure"
 *
 * and the "assert the assistant bubble equals the mock's text" checks are
 * self-validating exactly as in Python: they only pass if this fake — not a
 * live transport — is what ran.
 *
 * The fake `transport.send` re-plays the queued script **synchronously** on
 * the registered listener (registered by `App`'s `useEffect` before any
 * interaction), so the suite is timer-free and deterministic.
 */
import {afterEach, beforeEach, describe, expect, it, vi} from "vitest";
import {act} from "react";
// Explicit cleanup: vitest globals are OFF, so RTL's auto-cleanup (which
// hooks `afterEach` at import time) never registers itself.
import {cleanup, fireEvent, render, screen} from "@testing-library/react";
import App from "./App";
import {transport} from "./agent";
import type {AgentEvent} from "./agent";
import {t} from "./i18n";

/**
 * The fake transport. `subscribe` captures the listener (as the real one
 * does); `send` synchronously replays the queued script through it and
 * exposes `__setScript`/`__reset` as test-only seams (they exist at runtime
 * on this mock — not on the real `./agent`).
 *
 * `resolve` (Phase 8, Step 5) mirrors the Go backend's fire-and-forget shape:
 * it records the call and synchronously replays the queued *resolve* script
 * through the SAME registered listener — exactly how the real resume events
 * arrive over the one subscription while `App`'s `resumeIdxRef` routes them.
 */
vi.mock("./agent", () => {
    const state = {
        listener: null as null | ((e: unknown) => void),
        script: [] as unknown[],
        resolveScript: [] as unknown[],
        resolveCalls: [] as Array<[string, string]>,
    };
    const transport = {
        subscribe(cb: (e: unknown) => void) {
            state.listener = cb;
            return () => {
                state.listener = null;
            };
        },
        send(_query: string): Promise<void> {
            const events = state.script.splice(0, state.script.length);
            for (const ev of events) {
                state.listener?.(ev);
            }
            return Promise.resolve();
        },
        resolve(planID: string, decision: string): Promise<void> {
            state.resolveCalls.push([planID, decision]);
            const events = state.resolveScript.splice(0, state.resolveScript.length);
            for (const ev of events) {
                state.listener?.(ev);
            }
            return Promise.resolve();
        },
        __setScript(events: unknown[]) {
            state.script = events.slice();
        },
        __setResolveScript(events: unknown[]) {
            state.resolveScript = events.slice();
        },
        __resolveCalls(): Array<[string, string]> {
            return state.resolveCalls.slice();
        },
        __reset() {
            state.script = [];
            state.listener = null;
            state.resolveScript = [];
            state.resolveCalls = [];
        },
    };
    return {transport, openUrl: (_url: string) => {
        /* no-op in tests: no link is clicked in these scenarios */
    }};
});

// Access to the test-only seams (the real module types don't declare them).
const setScript = (events: readonly AgentEvent[]) =>
    (transport as unknown as {__setScript(e: AgentEvent[]): void}).__setScript([...events]);
const setResolveScript = (events: readonly AgentEvent[]) =>
    (transport as unknown as {__setResolveScript(e: AgentEvent[]): void}).__setResolveScript([...events]);
const resolveCalls = (): Array<[string, string]> =>
    (transport as unknown as {__resolveCalls(): Array<[string, string]>}).__resolveCalls();
const resetMock = () => (transport as unknown as {__reset(): void}).__reset();

/**
 * React 19's `act` (used by RTL and the `submit` helper) refuses to run —
 * with a big stderr warning — unless this flag is set. RTL's act-compat module
 * exposes a setter, but it is not re-exported, so set the global directly
 * (the documented requirement).
 */
(globalThis as {IS_REACT_ACT_ENVIRONMENT?: boolean}).IS_REACT_ACT_ENVIRONMENT = true;

const EN = t("en");
const DE = t("de");

// Python verbatim mock scripts (tests/test_main.py).
const MOCK_ANSWER = "Answer part one. part two.";
const SCRIPT_OK: readonly AgentEvent[] = [
    {kind: "status", code: "thinking"},
    {kind: "status", code: "search"},
    {kind: "token", text: "Answer "},
    {kind: "token", text: "part one. "},
    {kind: "token", text: "part two."},
    {kind: "done", text: MOCK_ANSWER},
];
const SCRIPT_ERROR: readonly AgentEvent[] = [
    {kind: "status", code: "thinking"},
    {kind: "error", text: "boom: simulated failure"},
];

// ---------------- Phase 8, Step 5 — approval panel fixtures ---------------- //

/** A pending camera plan: one group-scoped + one flat command (exact wire shape). */
const PLAN_ID = "ab12cd34ef56";
const CHANGES: unknown[] = [
    {command_id: "mdattr", key: 1, params: {s: 85, enable: 1}},
    {command_id: "odattr", key: null, params: {enable: "1"}},
];

// `formatChangeLines` output for CHANGES — fields sorted per change, group
// row shows `mdattr/area=1`, the flat row carries no key (byte-exact).
const CODE_LINES = "- mdattr/area=1: enable=1, s=85\n- odattr: enable=1";

/** Proposal turn: narration, then the terminal `approval` event. */
const SCRIPT_APPROVAL: readonly AgentEvent[] = [
    {kind: "status", code: "thinking"},
    {kind: "token", text: "I propose this plan. "},
    {kind: "approval", plan_id: PLAN_ID, changes: CHANGES, expires_in_seconds: 600},
];

/**
 * Resume stream for a decision (the Go backend replays these over the SAME
 * subscription — the mock's `resolve` does exactly that): the status cue
 * (`executing` / `rejecting`), the answer tokens, `done`.
 */
function resumeScript(
    decision: "approve" | "reject",
    pieces: readonly string[],
): readonly AgentEvent[] {
    return [
        {kind: "status", code: decision === "approve" ? "executing" : "rejecting"},
        ...pieces.map((text) => ({kind: "token", text}) as AgentEvent),
        {kind: "done", text: pieces.join("")},
    ];
}

const composer = () =>
    screen.getByPlaceholderText(/Type your question|Gib hier deine Frage ein/);
const bubbleCount = () => document.querySelectorAll(".bubble").length;
// No @testing-library/jest-dom in this setup — plain DOM property checks.
const btn = (name: string) => screen.getByRole("button", {name}) as HTMLButtonElement;

/**
 * Type into the composer and press Enter (the native submit path).
 * Two `act` blocks: the first flushes `setDraft` so the second block's
 * `onSubmit` closure reads the fresh value (a single act would submit the
 * pre-edit draft — the stale one).
 */
async function submit(question: string) {
    const box = composer();
    await act(async () => {
        fireEvent.change(box, {target: {value: question}});
    });
    await act(async () => {
        fireEvent.keyDown(box, {key: "Enter"});
        // Flush async continuations (the `finally`/catch state updates) in act.
        await Promise.resolve();
    });
}

describe("App (test_main.py ports, plan step 21)", () => {
    beforeEach(() => {
        resetMock();
    });
    afterEach(() => cleanup());

    // test_renders_empty_state
    it("renders the empty state (title, composer, toggle, New chat, no bubbles)", () => {
        render(<App/>);
        expect(screen.getByRole("heading", {level: 1, name: /INSTAR Wiki/})).toBeTruthy();
        expect(screen.getByPlaceholderText(/Type your question/)).toBeTruthy();
        expect(screen.getByRole("radiogroup", {name: EN.interface_language})).toBeTruthy();
        expect(screen.getByRole("radio", {name: "English"})).toBeTruthy();
        expect(screen.getByRole("radio", {name: "German"})).toBeTruthy();
        expect(screen.getByRole("button", {name: /New chat/})).toBeTruthy();
        // The three localized suggestion pills.
        for (const suggestion of EN.suggestions) {
            expect(screen.getByRole("button", {name: suggestion})).toBeTruthy();
        }
        // No chat messages yet.
        expect(bubbleCount()).toBe(0);
    });

    // test_chat_turn_streams_the_answer
    it("streams a turn and reassembles every token into the answer", async () => {
        setScript(SCRIPT_OK);
        render(<App/>);
        const question = "How do I configure the INSTAR MQTT broker?";
        await submit(question);

        // The streamed text must equal the mock's full answer — proving the
        // status → token handoff reassembles every fragment.
        expect(await screen.findByText(MOCK_ANSWER)).toBeTruthy();
        // The user bubble is exactly the question sent.
        expect(screen.getByText(question)).toBeTruthy();
        // Both bubbles are in the thread (user + assistant).
        expect(bubbleCount()).toBe(2);
        // The cue collapsed to its terminal "Thought", and the live "Searching"
        // cue is gone.
        expect(screen.getByText(EN.thought)).toBeTruthy();
        expect(screen.queryByText(EN.search)).toBeNull();
    });

    // test_error_path_is_handled
    it("handles the error path without fabricating an assistant message", async () => {
        setScript(SCRIPT_ERROR);
        render(<App/>);
        await submit("hi");

        // The error cue carries the exact localized prefix + payload…
        expect(await screen.findByText(`${EN.error_prefix}boom: simulated failure`)).toBeTruthy();
        // …and the failed turn produced exactly one bubble (the user's) —
        // no assistant message was created (§3.2 / the spec's hard rule).
        expect(bubbleCount()).toBe(1);
        expect(screen.getByText("hi")).toBeTruthy();
    });

    // test_new_chat_clears_history
    it("New chat clears the history", async () => {
        setScript(SCRIPT_OK);
        render(<App/>);
        await submit("first question");

        expect(await screen.findByText(MOCK_ANSWER)).toBeTruthy();
        expect(bubbleCount()).toBe(2);

        fireEvent.click(screen.getByRole("button", {name: /New chat/}));

        // Thread cleared; the empty state (suggestion pills) is back and the
        // previous answer is gone.
        expect(bubbleCount()).toBe(0);
        expect(screen.getByRole("button", {name: EN.suggestions[0]})).toBeTruthy();
        expect(screen.queryAllByText(MOCK_ANSWER).length).toBe(0);
    });

    // Bonus (mirrors the Rust track; pins the Phase 5 i18n wiring): the
    // interface-language toggle actually switches the whole copy to German.
    it("the interface-language toggle switches the interface copy to German", () => {
        render(<App/>);
        fireEvent.click(screen.getByRole("radio", {name: "German"}));
        expect(screen.getByRole("radio", {name: "German", checked: true})).toBeTruthy();
        expect(screen.getByPlaceholderText(/Gib hier deine Frage ein/)).toBeTruthy();
        expect(screen.getByRole("radiogroup", {name: DE.interface_language})).toBeTruthy();
        expect(screen.getByRole("button", {name: /Neuer Chat/})).toBeTruthy();
        expect(screen.getByRole("button", {name: DE.suggestions[0]})).toBeTruthy();
        // The English copy is gone.
        expect(screen.queryByPlaceholderText(/Type your question/)).toBeNull();
    });
});

describe("approval panel (Phase 8, Step 5)", () => {
    beforeEach(() => {
        resetMock();
    });
    afterEach(() => cleanup());

    it("shows the panel when the approval event arrives, and locks the composer", async () => {
        setScript(SCRIPT_APPROVAL);
        render(<App/>);
        await submit("Turn on motion detection for area 1");

        // The panel renders in the Python order: title, hint, code, expires…
        const panel = await screen.findByRole("group", {name: EN.approval_title});
        expect(panel.textContent).toContain(CODE_LINES);
        expect(screen.getByText(EN.expires.replace("{seconds}", "600"))).toBeTruthy();
        // …the "ready" cue replaced the shimmer…
        expect(screen.getByText(EN.approval_ready)).toBeTruthy();
        // …the proposal narration survived as the assistant message…
        expect(screen.getByText("I propose this plan.")).toBeTruthy();
        // …and both decision buttons are live and enabled.
        expect(btn(EN.approve).disabled).toBe(false);
        expect(btn(EN.reject).disabled).toBe(false);
        // The composer stays locked while the plan awaits a decision.
        expect((composer() as HTMLTextAreaElement).disabled).toBe(true);
    });

    it("approve path: consumes the decision once, narrates the resume, freezes the panel", async () => {
        setScript(SCRIPT_APPROVAL);
        setResolveScript(resumeScript("approve", ["Applied: ", "motion detection is on."]));
        render(<App/>);
        await submit("Turn on motion detection for area 1");

        await screen.findByRole("group", {name: EN.approval_title});
        fireEvent.click(screen.getByRole("button", {name: EN.approve}));

        // The resume narration streamed into its own bubble…
        expect(await screen.findByText("Applied: motion detection is on.")).toBeTruthy();
        // …the decision went to the exact parked plan, exactly once…
        expect(resolveCalls()).toEqual([[PLAN_ID, "approve"]]);
        // …the executing caption appeared, both buttons froze…
        expect(document.querySelector(".approval-caption--decided")?.textContent).toBe(EN.executing);
        expect(btn(EN.approve).disabled).toBe(true);
        expect(btn(EN.reject).disabled).toBe(true);
        // …and the composer unlocked again (the plan is decided).
        expect((composer() as HTMLTextAreaElement).disabled).toBe(false);
        // User + proposal + resume = exactly three bubbles.
        expect(bubbleCount()).toBe(3);
    });

    it("reject path: decides once with 'reject' and shows the rejecting caption", async () => {
        setScript(SCRIPT_APPROVAL);
        setResolveScript(resumeScript("reject", ["Rejected — ", "nothing was written."]));
        render(<App/>);
        await submit("Turn on motion detection for area 1");

        await screen.findByRole("group", {name: EN.approval_title});
        fireEvent.click(screen.getByRole("button", {name: EN.reject}));

        expect(await screen.findByText("Rejected — nothing was written.")).toBeTruthy();
        expect(resolveCalls()).toEqual([[PLAN_ID, "reject"]]);
        expect(document.querySelector(".approval-caption--decided")?.textContent).toBe(EN.rejecting);
        expect(btn(EN.approve).disabled).toBe(true);
        expect((composer() as HTMLTextAreaElement).disabled).toBe(false);
    });

    it("New chat clears a pending approval panel and unlocks the composer", async () => {
        setScript(SCRIPT_APPROVAL);
        render(<App/>);
        await submit("Turn on motion detection for area 1");

        // Panel present, composer locked…
        expect(await screen.findByRole("group", {name: EN.approval_title})).toBeTruthy();
        expect((composer() as HTMLTextAreaElement).disabled).toBe(true);

        fireEvent.click(screen.getByRole("button", {name: /New chat/}));

        // …everything about the plan is gone, and asking is possible again.
        expect(screen.queryByRole("group", {name: EN.approval_title})).toBeNull();
        expect(bubbleCount()).toBe(0);
        expect((composer() as HTMLTextAreaElement).disabled).toBe(false);
    });
});
