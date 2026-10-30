import { useEffect, useRef, useState } from "react";
import { resolveApproval, streamAsk, type AgentEvent } from "./agent";
import { t, type Lang } from "./i18n";
import { Header } from "./components/Header";
import { MessageBubble } from "./components/MessageBubble";
import { StatusCue, type CueTone } from "./components/StatusCue";
import {
  ApprovalPanel,
  type ApprovalPlan,
  type Decision,
} from "./components/ApprovalPanel";
import { Composer } from "./components/Composer";
import { SuggestionPills } from "./components/SuggestionPills";
import "./theme.css";

/**
 * Phase 5 (plan steps 16–20): the conversational UI.
 *
 * One *turn* owns the whole reply lifecycle (§3.2), so the status cue always
 * renders in its Streamlit position — between the user bubble and the answer,
 * inside one assistant message:
 *
 *   user bubble
 *   [shimmer cue]  Thinking… → Searching the wiki… → (collapses to) Thought
 *   answer (streams token-by-token)     — or, on failure: an error cue and
 *   NOTHING else. A failed turn never creates an assistant message.
 */

interface Cue {
  tone: CueTone;
  text: string;
}

/** One pending camera plan (the terminal `approval` payload) + its decision. */
interface PendingApproval {
  plan: ApprovalPlan;
  /** `null` until the user clicks; frozen on the chosen decision after. */
  decision: Decision | null;
}

interface Turn {
  user: string;
  /** Narration before the pause — "" if the run paused before the model spoke. */
  assistant: string;
  /** Narration after the decision (the resumed run); "" until one is made. */
  resume: string;
  cue: Cue;
  /** Present when this turn paused on a camera plan (Step 4). */
  approval?: PendingApproval;
}

/**
 * Dev-only verification hook (Phase 4 carry-over, gated on `?e2e=1`):
 * auto-fires one query on load and mirrors each IPC event to the local
 * capture endpoint so a headless run is assertable. Invisible in normal use;
 * the URL never carries the param outside this dev machine.
 */
const e2e = new URLSearchParams(window.location.search).get("e2e");
const CAPTURE_URL = "http://127.0.0.1:9457/event";

function captureEvent(ev: AgentEvent) {
  if (!e2e) return; // no instrumentation in normal use
  void fetch(CAPTURE_URL, { method: "POST", body: JSON.stringify(ev) }).catch(
    () => {}, // a dead capture hook must never touch the app
  );
}

function App() {
  const [lang, setLang] = useState<Lang>("en");
  const [turns, setTurns] = useState<Turn[]>([]);
  const [active, setActive] = useState(false);
  const [draft, setDraft] = useState("");
  const threadRef = useRef<HTMLDivElement>(null);
  const busyRef = useRef(false); // synchronous double-submit guard
  const firedRef = useRef(false);

  const strings = t(lang);
  const lastUserIdx = turns.length - 1;

  // Keep the thread pinned to the latest content.
  useEffect(() => {
    const el = threadRef.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [turns, active]);

  /** Patch one turn by its index (stable while it is the newest one). */
  function patchTurn(idx: number, patch: (turn: Turn) => Turn) {
    setTurns((ts) => ts.map((t, i) => (i === idx ? patch(t) : t)));
  }

  /** True while any turn holds a plan the user has not yet decided. */
  const hasPendingPlan = (ts: readonly Turn[]) =>
    ts.some((t) => t.approval !== undefined && t.approval.decision === null);

  async function runAsk(rawQuery: string) {
    const q = rawQuery.trim();
    if (!q || busyRef.current || hasPendingPlan(turns)) return;
    busyRef.current = true;

    const s = t(lang);
    const idx = turns.length; // this turn will be the last, for its whole life
    setActive(true);
    setTurns((ts) => [
      ...ts,
      {
        user: q,
        assistant: "",
        resume: "",
        cue: { tone: "thinking", text: s.thinking },
      },
    ]);

    let failed: string | null = null;
    let paused = false; // the turn ended parked on a camera plan
    try {
      await streamAsk(q, (ev: AgentEvent) => {
        captureEvent(ev);
        if (ev.type === "status") {
          // All four wire codes → localized cue label (exact wire codes, agent.ts)
          const label =
            ev.code === "thinking"
              ? s.thinking
              : ev.code === "search"
                ? s.search
                : ev.code === "executing"
                  ? s.executing
                  : s.rejecting;
          patchTurn(idx, (t) => ({ ...t, cue: { tone: ev.code, text: label } }));
        } else if (ev.type === "token") {
          patchTurn(idx, (t) => ({
            ...t,
            // First token: the shimmering cue collapses to the done state.
            cue:
              t.cue.tone === "thought"
                ? t.cue
                : { tone: "thought", text: s.thought },
            assistant: t.assistant + ev.text,
          }));
        } else if (ev.type === "approval") {
          // Terminal: the run is parked on a camera plan — nothing written yet.
          // Keep any narration as the proposal message, park the plan for the
          // decision, and set the "ready" cue (Step 5, `_render_approval_panel`).
          paused = true;
          patchTurn(idx, (t) => ({
            ...t,
            cue: { tone: "approval", text: s.approval_ready },
            approval: {
              plan: {
                plan_id: ev.plan_id,
                changes: ev.changes,
                expires_in_seconds: ev.expires_in_seconds,
              },
              decision: null,
            },
          }));
        } else if (ev.type === "error") {
          // Terminal. The `finally` below turns it into the error cue and the
          // assistant bubble is never rendered (assistant stays "").
          failed = ev.text;
        }
        // "done": nothing to do — its full text is the token concat by design.
      });
    } catch (err) {
      // Command-level rejection (Busy/Transport) — the same "no answer" shape.
      failed = String(err);
    } finally {
      if (failed !== null) {
        patchTurn(idx, (t) => ({
          ...t,
          cue: { tone: "error", text: `${s.error_prefix}${failed}` },
        }));
      } else if (!paused) {
        // Terminal `done` with no tokens at all (and not a parked plan).
        patchTurn(idx, (turn) =>
          turn.assistant === ""
            ? { ...turn, cue: { tone: "no-response", text: s.no_response } }
            : turn,
        );
      }
      // A parked plan keeps the composer locked via `hasPendingPlan` below;
      // `active` is released either way so the panel can accept a decision.
      setActive(false);
      busyRef.current = false;
    }
  }

  /**
   * Decide a paused plan (Step 4 `resolveApproval`), then stream the resumed
   * run. Mirrors `main.py::_render_approval_panel`'s decision path:
   * freeze the buttons + caption, consume the decision exactly once, stream
   * the resume narration as the turn's `resume` message, and handle the
   * re-proposal (`approval` again) by parking the fresh plan.
   */
  async function decideTurn(idx: number, decision: Decision) {
    const s = t(lang);
    if (busyRef.current) return;
    const plan = turns[idx]?.approval?.plan;
    if (!plan) return;
    busyRef.current = true;

    // Freeze the buttons and surface the executing/rejecting caption.
    patchTurn(idx, (t) =>
      t.approval ? { ...t, approval: { ...t.approval, decision } } : t,
    );
    // The resume's first status cue will be `executing` / `rejecting`.
    patchTurn(idx, (t) => ({
      ...t,
      cue: {
        tone: decision === "approve" ? "executing" : "rejecting",
        text: decision === "approve" ? s.executing : s.rejecting,
      },
    }));
    setActive(true);

    let failed: string | null = null;
    let replan: PendingApproval | null = null;
    try {
      await resolveApproval(plan.plan_id, decision, (ev: AgentEvent) => {
        captureEvent(ev);
        if (ev.type === "status") {
          const label =
            ev.code === "thinking"
              ? s.thinking
              : ev.code === "search"
                ? s.search
                : ev.code === "executing"
                  ? s.executing
                  : s.rejecting;
          patchTurn(idx, (t) => ({ ...t, cue: { tone: ev.code, text: label } }));
        } else if (ev.type === "token") {
          patchTurn(idx, (t) => ({
            ...t,
            cue:
              t.cue.tone === "thought"
                ? t.cue
                : { tone: "thought", text: s.thought },
            resume: t.resume + ev.text,
          }));
        } else if (ev.type === "approval") {
          // The resumed run paused again on a NEW plan (the model re-proposed
          // after the decision): park the replacement for the next decision.
          replan = {
            plan: {
              plan_id: ev.plan_id,
              changes: ev.changes,
              expires_in_seconds: ev.expires_in_seconds,
            },
            decision: null,
          };
          patchTurn(idx, (t) => ({
            ...t,
            cue: { tone: "approval", text: s.approval_ready },
            approval: replan!,
          }));
        } else if (ev.type === "error") {
          failed = ev.text;
        }
        // "done": nothing to do.
      });
    } catch (err) {
      failed = String(err);
    } finally {
      if (failed !== null) {
        patchTurn(idx, (t) => ({
          ...t,
          cue: { tone: "error", text: `${s.error_prefix}${failed}` },
        }));
      }
      setActive(false);
      busyRef.current = false;
    }
  }

  function newChat() {
    if (busyRef.current) return; // never interrupt an in-flight stream
    setTurns([]);
    setDraft("");
  }

  // e2e hook — auto-fire exactly once (StrictMode double-effect safe).
  useEffect(() => {
    if (!e2e || firedRef.current) return;
    firedRef.current = true;
    void runAsk(t("en").suggestions[0]);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const empty = turns.length === 0;

  return (
    <div className="app">
      <div className="app-inner">
        <Header
          strings={strings}
          lang={lang}
          onLangChange={setLang}
          onNewChat={newChat}
        />

        <div className="thread" ref={threadRef}>
          {empty && !active && (
            <SuggestionPills
              title={strings.try_asking}
              suggestions={strings.suggestions}
              onPick={(s) => void runAsk(s)}
            />
          )}

          {turns.map((turn, i) => {
            const isLive = active && i === lastUserIdx;
            return (
              <div key={i} className="turn">
                <div className="row-user">
                  <div className="bubble">{turn.user}</div>
                </div>
                <StatusCue tone={turn.cue.tone} text={turn.cue.text} />
                {turn.assistant !== "" && (
                  <MessageBubble
                    role="assistant"
                    content={turn.assistant}
                    streaming={isLive && !turn.approval}
                  />
                )}
                {turn.approval && (
                  <ApprovalPanel
                    plan={turn.approval.plan}
                    lang={lang}
                    decision={turn.approval.decision}
                    onDecide={(d) => void decideTurn(i, d)}
                  />
                )}
                {turn.resume !== "" && (
                  <MessageBubble
                    role="assistant"
                    content={turn.resume}
                    streaming={isLive && turn.approval?.decision != null}
                  />
                )}
              </div>
            );
          })}
        </div>

        <Composer
          placeholder={strings.placeholder}
          value={draft}
          onChange={setDraft}
          onSubmit={() => {
            void runAsk(draft);
            setDraft("");
          }}
          disabled={active || hasPendingPlan(turns)}
        />
      </div>
    </div>
  );
}

export default App;
