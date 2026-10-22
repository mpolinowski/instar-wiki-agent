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
import { streamAsk } from "./agent";
import { t } from "./i18n";

/** The fake transport — stand-in for the Rust `stream_ask` command. */
vi.mock("./agent", () => ({
  streamAsk: vi.fn(),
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
