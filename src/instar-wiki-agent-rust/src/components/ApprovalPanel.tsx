import type { Lang } from "../i18n";
import { t } from "../i18n";
import { formatChangeLines } from "../approvalFormat";

/**
 * The pending camera plan (Phase 8, Step 5) — the React port of
 * `main.py::_render_approval_panel`, 1:1 in structure and copy:
 *
 *   **approval_title**
 *   approval_hint
 *   <code>format_change_lines(changes)</code>
 *   expires (with `{seconds}` filled)
 *   [ thumbs_up  approve ] [ thumbs_down  reject ]   ← disabled once decided
 *   executing / rejecting   ← caption, shown once the user has decided
 *
 * Nothing is written until a decision reaches `resolveApproval` (Step 4) —
 * the buttons are disabled while that call is in flight, so a plan is
 * decided at most once.
 */

export type Decision = "approve" | "reject";

/** The payload of the terminal `approval` event (agent.ts `AgentEvent`). */
export interface ApprovalPlan {
  plan_id: string;
  changes: unknown[];
  expires_in_seconds: number;
}

interface ApprovalPanelProps {
  plan: ApprovalPlan;
  lang: Lang;
  /** `null` until the user clicks; frozen on the chosen decision after. */
  decision: Decision | null;
  onDecide: (decision: Decision) => void;
}

export function ApprovalPanel({
  plan,
  lang,
  decision,
  onDecide,
}: ApprovalPanelProps) {
  const s = t(lang);
  const locked = decision !== null;
  const lines = formatChangeLines(plan.changes);

  return (
    <div className="approval" role="group" aria-label={s.approval_title}>
      <div className="approval-title">{s.approval_title}</div>
      <div className="approval-caption">{s.approval_hint}</div>
      <pre className="approval-code">{lines.join("\n")}</pre>
      <div className="approval-caption">
        {s.expires.replace("{seconds}", String(plan.expires_in_seconds))}
      </div>
      <div className="approval-actions">
        <button
          type="button"
          className="approval-btn approval-btn--primary"
          disabled={locked}
          onClick={() => onDecide("approve")}
        >
          <span className="material-symbols-rounded" aria-hidden>
            thumbs_up
          </span>
          {s.approve}
        </button>
        <button
          type="button"
          className="approval-btn approval-btn--secondary"
          disabled={locked}
          onClick={() => onDecide("reject")}
        >
          <span className="material-symbols-rounded" aria-hidden>
            thumbs_down
          </span>
          {s.reject}
        </button>
      </div>
      {decision !== null && (
        <div className="approval-caption approval-caption--decided" role="status">
          {decision === "approve" ? s.executing : s.rejecting}
        </div>
      )}
    </div>
  );
}
