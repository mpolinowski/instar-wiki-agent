import { Channel, invoke } from "@tauri-apps/api/core";

/** The status codes the agent emits — exact wire strings from `agent.py`, frozen. */
export const AGENT_STATUS = ["thinking", "search", "executing", "rejecting"] as const;
export type AgentStatus = (typeof AGENT_STATUS)[number];

/**
 * 1:1 mirror of the Python `stream_query` / `resume_query` `(kind, payload)`
 * tuples — the frozen IPC contract (rust_migration.md §4.1 rule 3, Phase 1 step 4):
 *
 *   status* → token+ → done      (success)
 *   status* → token+ → approval  (a camera plan awaits a decision — Step 4
 *                                 resolves it with `resolveApproval`)
 *   status* → error              (failure; UI must not fabricate an answer)
 */
export type AgentEvent =
  | { type: "status"; code: AgentStatus }
  | { type: "token"; text: string }
  | { type: "done"; text: string }
  // Terminal (Step 3): a camera plan awaits the user's decision. Nothing has
  // been written; resolve it with `resolveApproval` (Step 4). Localized by
  // the approval panel (Step 5).
  | { type: "approval"; plan_id: string; changes: unknown[]; expires_in_seconds: number }
  | { type: "error"; text: string };

export type AgentEventListener = (event: AgentEvent) => void;

/**
 * Start one agent turn. Events fire on `onEvent` as Rust produces them
 * (status cues, then streamed tokens, then the terminal done/error event).
 * The returned promise settles when the Rust command returns.
 */
export function streamAsk(query: string, onEvent: AgentEventListener): Promise<unknown> {
  const channel = new Channel<AgentEvent>();
  channel.onmessage = (ev) => onEvent(ev);
  return invoke("stream_ask", { query, channel });
}

/**
 * Decide a paused camera plan (Step 4). `decision` is `"approve"` or
 * `"reject"`; `plan_id` comes from the `approval` event's payload.
 *
 * Events use the same protocol as a turn: `status` (`executing` |
 * `rejecting`) → `token*` → terminal `done` — or `approval` again, when the
 * model proposes a NEW plan while narrating. An invalid decision or an
 * unknown `plan_id` arrives as the terminal `error` event (nothing is
 * written either way; only `resolve_approval` can reach the device write).
 */
export function resolveApproval(planId: string, decision: "approve" | "reject", onEvent: AgentEventListener): Promise<unknown> {
  const channel = new Channel<AgentEvent>();
  channel.onmessage = (ev) => onEvent(ev);
  return invoke("resolve_approval", { planId, decision, channel });
}
