/**
 * The reply-lifecycle cue (plan step 18, §3.2 lifecycle):
 *
 *   thinking → searching → thought   (answer streamed)
 *   thinking → searching → error     ("Something went wrong: …")
 *   thinking → searching → no-response ("The agent returned no answer.")
 *
 * While the live states are in flight the label shimmers (the Streamlit
 * `:shimmer[label]` analog); the terminal states rest still.
 */

export type CueTone =
  | "thinking"
  | "search"
  | "executing"
  | "rejecting"
  | "approval"
  | "thought"
  | "error"
  | "no-response";

// Native emoji / text-glyph icons — no external webfont, so these render in
// the offline shell. Text glyphs (✓ ⚠) inherit the cue's color;
// emoji render in their own colors. (Streamlit original names kept in the
// comments: psychology, search, sync, block, task_alt, check, error,
// chat_bubble.)
const TONE_ICON: Record<CueTone, string> = {
  thinking: "🧠",
  search: "🔍",
  // Resume-path cues (approval decision in flight / declined) — the wording
  // is the `main.py` verbatim `executing` / `rejecting` (Phase 8 Step 5).
  executing: "🔄",
  rejecting: "🚫",
  // The turn paused on a camera plan: steady (not shimmering), awaiting a
  // decision — Streamlit's `approval_ready` complete state.
  approval: "📋",
  thought: "✓",
  error: "⚠",
  "no-response": "💬",
};

export interface StatusCueProps {
  tone: CueTone;
  text: string;
}

export function StatusCue({tone, text}: StatusCueProps) {
  const cls =
    tone === "thinking" ||
    tone === "search" ||
    tone === "executing" ||
    tone === "rejecting"
      ? "cue cue--active"
      : tone === "error"
        ? "cue cue--error"
        : "cue cue--done";
  return (
    <div className={cls} role="status">
      <span className="icon" aria-hidden>
        {TONE_ICON[tone]}
      </span>
      <span className="cue-label">{text}</span>
    </div>
  );
}
