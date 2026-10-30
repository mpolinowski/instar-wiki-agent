/**
 * The reply-lifecycle cue (plan step 18, §3.2 lifecycle):
 *
 *   thinking → searching → thought   (answer streamed)
 *   thinking → searching → error     ("Something went wrong: …")
 *   thinking → searching → no-response ("The agent returned no answer.")
 *
 * While the first two states are live the label shimmers (the Streamlit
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

const TONE_ICON: Record<CueTone, string> = {
  thinking: "psychology",
  search: "search",
  // Resume-path cues (approval decision in flight / declined) — the wording
  // is the `main.py` verbatim `executing` / `rejecting` (Step 5).
  executing: "sync",
  rejecting: "block",
  // The turn paused on a camera plan: steady (not shimmering), awaiting a
  // decision — Streamlit's `approval_ready` complete state.
  approval: "task_alt",
  thought: "check",
  error: "error",
  "no-response": "chat_bubble",
};

export interface StatusCueProps {
  tone: CueTone;
  text: string;
}

export function StatusCue({ tone, text }: StatusCueProps) {
  const cls =
    tone === "thinking" || tone === "search" || tone === "executing" || tone === "rejecting"
      ? "cue cue--active"
      : tone === "error"
        ? "cue cue--error"
        : "cue cue--done";
  return (
    <div className={cls} role="status">
      <span className="material-symbols-rounded" aria-hidden>
        {TONE_ICON[tone]}
      </span>
      <span className="cue-label">{text}</span>
    </div>
  );
}
