/**
 * Phase 6 (plan step 22) — the React ports of the four `tests/test_main.py`
 * scenarios, mirrored 1:1. The fake replaces the `./agent` transport (the
 * React analog of patching `instar_wiki_agent.agent.stream_query` before
 * `AppTest` runs `main.py`), so these exercise the real UI — components,
 * turn state, cue lifecycle, token reassembly, error handling — with
 * **no Ollama, no network, and no Tauri commands** (jsdom only).
 *
 * Mock shapes are the Python ones, verbatim:
 *   ok:    status thinking → status search → token×3 → done
 *   error: status thinking → error "boom: simulated failure"
 *
 * and the "assert the assistant bubble equals the mock's text" checks are
 * self-validating exactly as in Python: they only pass if this fake — not
 * a live transport — is what ran.
 */
import { describe, expect, it, vi, beforeEach, afterEach } from "vitest";
import { act } from "react";
// Explicit cleanup: vitest globals are OFF, so RTL's auto-cleanup
// (which hooks `afterEach` at import time) never registers itself.
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import App from "./App";
import { resolveApproval, streamAsk } from "./agent";
import { t } from "./i18n";

/** The fake transport — stand-in for the Rust `stream_ask` command. */
vi.mock("./agent", () => ({
  streamAsk: vi.fn(),
  resolveApproval: vi.fn(),
}));

/**
 * React 19's `act` (used by RTL and the `submit` helper below) refuses to
 * run — with a big stderr warning — unless the environment flag is set.
 * RTL's act-compat module exposes a setter, but it is not re-exported, so
 * set the global directly (the documented requirement).
 */
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const EN = t("en");
const DE = t("de");

function mockStreamOk() {
  vi.mocked(streamAsk).mockImplementation((_query, onEvent) => {
    onEvent({ type: "status", code: "thinking" });
    onEvent({ type: "status", code: "search" });
    for (const piece of ["Answer ", "part one. ", "part two."]) {
      onEvent({ type: "token", text: piece });
    }
    onEvent({ type: "done", text: "Answer part one. part two." });
    return Promise.resolve(null);
  });
}

function mockStreamError() {
  vi.mocked(streamAsk).mockImplementation((_query, onEvent) => {
    onEvent({ type: "status", code: "thinking" });
    onEvent({ type: "error", text: "boom: simulated failure" });
    return Promise.resolve(null);
  });
}

// ---------------- Phase 8, Step 5 — approval panel helpers ---------------- //

/** A pending camera plan: one group-scoped + one flat command (exact wire shape). */
const PLAN_ID = "ab12cd34ef56";
const CHANGES: unknown[] = [
  { command_id: "mdattr", key: 1, params: { s: 85, enable: 1 } },
  { command_id: "odattr", key: null, params: { enable: "1" } },
];

// `formatChangeLines` output for CHANGES — fields sorted per change, group
// row shows `mdattr/area=1`, the flat row carries no key (byte-exact).
const CODE_LINES = "- mdattr/area=1: enable=1, s=85\n- odattr: enable=1";

/** Proposal turn: narration, then the terminal `approval` event. */
function mockStreamApproval() {
  vi.mocked(streamAsk).mockImplementation((_query, onEvent) => {
    onEvent({ type: "status", code: "thinking" });
    onEvent({ type: "token", text: "I propose this plan. " });
    onEvent({ type: "approval", plan_id: PLAN_ID, changes: CHANGES, expires_in_seconds: 600 });
    return Promise.resolve(null);
  });
}

/**
 * Resume stream for a decision (the `resolve_approval` command's shape):
 * the status cue (`executing` / `rejecting`), the answer tokens, `done`.
 */
function mockResolve(decision: "approve" | "reject", pieces: string[]) {
  const answer = pieces.join("");
  vi.mocked(resolveApproval).mockImplementation((_planId, _d, onEvent) => {
    onEvent({ type: "status", code: decision === "approve" ? "executing" : "rejecting" });
    for (const piece of pieces) {
      onEvent({ type: "token", text: piece });
    }
    onEvent({ type: "done", text: answer });
    return Promise.resolve(null);
  });
}

const composerBox = () =>
  screen.getByPlaceholderText(/Type your question|Gib hier deine Frage ein/);

// No @testing-library/jest-dom in this setup — plain DOM property checks.
const btn = (name: string) =>
  screen.getByRole("button", { name }) as HTMLButtonElement;

/** Type into the composer and press Enter (the native `submit` path). */
async function submit(question: string) {
  const box = screen.getByPlaceholderText(/Type your question/);
  await act(async () => {
    fireEvent.change(box, { target: { value: question } });
    fireEvent.keyDown(box, { key: "Enter" });
    // Flush the turn's microtasks (the `finally` state updates) inside act.
    await Promise.resolve();
  });
}

const bubbleCount = () => document.querySelectorAll(".bubble").length;

describe("App (test_main.py ports, plan step 22)", () => {
  // NOTE:
  //  1. No `vi.restoreAllMocks()` — nothing to restore (these mocks are
  //     created in the factory below), and `mockReset()` already wipes the
  //     implementation and call history.
  //  2. BLOCK BODY in the `beforeEach` below — a concise body returning
  //     `mockReset()`'s return value (the mock function itself, in vitest 5)
  //     gets registered by the runner as a after-test cleanup callback, and
  //     vitest then invokes the mock with ZERO arguments after every test,
  //     throwing `onEvent is not a function` and failing the test.
  beforeEach(() => {
    vi.mocked(streamAsk).mockReset();
    vi.mocked(resolveApproval).mockReset();
  });
  afterEach(() => cleanup());

  // test_renders_empty_state
  it("renders the empty state (title, composer, toggle, New chat, no bubbles)", () => {
    render(<App />);
    expect(screen.getByRole("heading", { level: 1, name: /INSTAR Wiki/ })).toBeTruthy();
    expect(screen.getByPlaceholderText(/Type your question/)).toBeTruthy();
    expect(screen.getByRole("radiogroup", { name: EN.interface_language })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "English" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "German" })).toBeTruthy();
    expect(screen.getByRole("button", { name: /New chat/ })).toBeTruthy();
    // The three suggestion pills, localized.
    for (const suggestion of EN.suggestions) {
      expect(screen.getByRole("button", { name: suggestion })).toBeTruthy();
    }
    // No chat messages yet.
    expect(bubbleCount()).toBe(0);
  });

  // test_chat_turn_streams_the_answer
  it("streams a turn and reassembles every token into the answer", async () => {
    mockStreamOk();
    render(<App />);
    const question = "How do I configure the INSTAR MQTT broker?";
    await submit(question);

    const answer = await screen.findByText("Answer part one. part two.");
    expect(answer).toBeTruthy();
    // The user bubble is exactly the question sent.
    expect(screen.getByText(question)).toBeTruthy();
    // Both bubbles are in the thread (user + assistant, like the two
    // Streamlit chat messages).
    expect(bubbleCount()).toBe(2);
    // The cue has collapsed to its terminal done state, exactly where it
    // renders in the Streamlit port (between the bubbles).
    expect(screen.getByText(EN.thought)).toBeTruthy();
    expect(screen.queryByText(EN.search)).toBeNull();
  });

  // test_error_path_is_handled
  it("handles the error path without fabricating an assistant message", async () => {
    mockStreamError();
    render(<App />);
    await submit("hi");

    // The error cue carries the exact localized prefix + payload…
    const cue = await screen.findByText(`${EN.error_prefix}boom: simulated failure`);
    expect(cue).toBeTruthy();
    // …and the failed turn produced exactly one bubble (the user's) —
    // no assistant message was created (§3.2).
    expect(bubbleCount()).toBe(1);
    expect(screen.getByText("hi")).toBeTruthy();
  });

  // test_new_chat_clears_history
  it("New chat clears the history", async () => {
    mockStreamOk();
    render(<App />);
    await submit("first question");

    expect(await screen.findByText("Answer part one. part two.")).toBeTruthy();
    expect(bubbleCount()).toBe(2);

    fireEvent.click(screen.getByRole("button", { name: /New chat/ }));

    // Thread cleared; the empty state (suggestion pills) is back.
    expect(bubbleCount()).toBe(0);
    expect(screen.getByRole("button", { name: EN.suggestions[0] })).toBeTruthy();
    expect(screen.queryAllByText("Answer part one. part two.").length).toBe(0);
  });

  // Bonus (not in test_main.py, pins the Phase 5 i18n wiring): the
  // interface-language toggle actually switches the whole copy to German.
  it("the interface-language toggle switches the interface copy to German", () => {
    render(<App />);
    fireEvent.click(screen.getByRole("radio", { name: "German" }));
    expect(
      screen.getByRole("radio", { name: "German", checked: true }),
    ).toBeTruthy();
    expect(screen.getByPlaceholderText(/Gib hier deine Frage ein/)).toBeTruthy();
    expect(screen.getByRole("radiogroup", { name: DE.interface_language })).toBeTruthy();
    expect(screen.getByRole("button", { name: /Neuer Chat/ })).toBeTruthy();
    expect(screen.getByRole("button", { name: DE.suggestions[0] })).toBeTruthy();
    // The English copy is gone.
    expect(screen.queryByPlaceholderText(/Type your question/)).toBeNull();
  });
});

describe("approval panel (Phase 8, Step 5)", () => {
  beforeEach(() => {
    vi.mocked(streamAsk).mockReset();
    vi.mocked(resolveApproval).mockReset();
  });
  afterEach(() => cleanup());

  it("shows the panel when the approval event arrives, and locks the composer", async () => {
    mockStreamApproval();
    render(<App />);
    await submit("Turn on motion detection for area 1");

    // The panel renders in the Python order: title, hint, code, expires…
    const panel = await screen.findByRole("group", { name: EN.approval_title });
    expect(panel.textContent).toContain(CODE_LINES);
    expect(
      screen.getByText(EN.expires.replace("{seconds}", "600")),
    ).toBeTruthy();
    // …the "ready" cue replaced the shimmer…
    expect(screen.getByText(EN.approval_ready)).toBeTruthy();
    // …the proposal narration survived as the assistant message…
    expect(screen.getByText("I propose this plan.")).toBeTruthy();
    // …and both decision buttons are live and enabled.
    expect(btn(EN.approve).disabled).toBe(false);
    expect(btn(EN.reject).disabled).toBe(false);
    // The composer stays locked while the plan awaits a decision.
    expect((composerBox() as HTMLTextAreaElement).disabled).toBe(true);
  });

  it("approve path: consumes the decision once, narrates the resume, freezes the panel", async () => {
    mockStreamApproval();
    mockResolve("approve", ["Applied: ", "motion detection is on."]);
    render(<App />);
    await submit("Turn on motion detection for area 1");

    await screen.findByRole("group", { name: EN.approval_title });
    fireEvent.click(screen.getByRole("button", { name: EN.approve }));

    // The resume narration streamed into its own bubble…
    expect(await screen.findByText("Applied: motion detection is on.")).toBeTruthy();
    // …the decision went to the exact parked plan, exactly once…
    expect(resolveApproval).toHaveBeenCalledTimes(1);
    expect(resolveApproval).toHaveBeenCalledWith(
      PLAN_ID,
      "approve",
      expect.any(Function),
    );
    // …the executing caption appeared, both buttons froze…
    expect(document.querySelector(".approval-caption--decided")?.textContent).toBe(EN.executing);
    expect(btn(EN.approve).disabled).toBe(true);
    expect(btn(EN.reject).disabled).toBe(true);
    // …and the composer unlocked again (the plan is decided).
    expect((composerBox() as HTMLTextAreaElement).disabled).toBe(false);
    // User + proposal + resume = exactly three bubbles.
    expect(bubbleCount()).toBe(3);
  });

  it("reject path: decides once with 'reject' and shows the rejecting caption", async () => {
    mockStreamApproval();
    mockResolve("reject", ["Rejected — ", "nothing was written."]);
    render(<App />);
    await submit("Turn on motion detection for area 1");

    await screen.findByRole("group", { name: EN.approval_title });
    fireEvent.click(screen.getByRole("button", { name: EN.reject }));

    expect(await screen.findByText("Rejected — nothing was written.")).toBeTruthy();
    expect(resolveApproval).toHaveBeenCalledTimes(1);
    expect(resolveApproval).toHaveBeenCalledWith(
      PLAN_ID,
      "reject",
      expect.any(Function),
    );
    expect(document.querySelector(".approval-caption--decided")?.textContent).toBe(EN.rejecting);
    expect(btn(EN.approve).disabled).toBe(true);
    expect((composerBox() as HTMLTextAreaElement).disabled).toBe(false);
  });

  it("New chat clears a pending approval panel and unlocks the composer", async () => {
    mockStreamApproval();
    render(<App />);
    await submit("Turn on motion detection for area 1");

    // Panel present, composer locked…
    expect(await screen.findByRole("group", { name: EN.approval_title })).toBeTruthy();
    expect((composerBox() as HTMLTextAreaElement).disabled).toBe(true);

    fireEvent.click(screen.getByRole("button", { name: /New chat/ }));

    // …everything about the plan is gone, and asking is possible again.
    expect(screen.queryByRole("group", { name: EN.approval_title })).toBeNull();
    expect(bubbleCount()).toBe(0);
    expect((composerBox() as HTMLTextAreaElement).disabled).toBe(false);
  });
});
