import { useEffect, useRef, useState } from "react";
import { streamAsk, type AgentEvent } from "./agent";
import { t, type Lang } from "./i18n";
import { Header } from "./components/Header";
import { MessageBubble } from "./components/MessageBubble";
import { StatusCue, type CueTone } from "./components/StatusCue";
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

interface Turn {
  user: string;
  /** "" until tokens arrive — a failed/no-answer turn keeps it "" (§3.2). */
  assistant: string;
  cue: Cue;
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

  async function runAsk(rawQuery: string) {
    const q = rawQuery.trim();
    if (!q || busyRef.current) return;
    busyRef.current = true;

    const s = t(lang);
    const idx = turns.length; // this turn will be the last, for its whole life
    setActive(true);
    setTurns((ts) => [
      ...ts,
      { user: q, assistant: "", cue: { tone: "thinking", text: s.thinking } },
    ]);

    let text = "";
    let failed: string | null = null;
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
      } else if (!text) {
        // Terminal `done` with no tokens at all.
        patchTurn(idx, (turn) =>
          turn.assistant === ""
            ? { ...turn, cue: { tone: "no-response", text: s.no_response } }
            : turn,
        );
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
                    streaming={isLive}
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
          disabled={active}
        />
      </div>
    </div>
  );
}

export default App;
