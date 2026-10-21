import { useEffect, useRef, useState } from "react";
import { streamAsk, type AgentEvent } from "./agent";

/**
 * Phase 4 probe (plan step 15) — the real UI lands in Phase 5.
 *
 * This page does exactly what the exit criterion asks: it sends a query and
 * prints the raw IPC events (console + on-screen). There is no styling
 * system, no i18n, no streaming markdown — deliberately.
 *
 * Headless verification hook: with `?e2e=1&q=…` in the URL it auto-sends the
 * query once on load and POSTs every event to the local capture endpoint so
 * the shell → Rust → Ollama → shell round-trip can be asserted from the
 * terminal. The `CAPTURE_URL` is only reachable on this dev machine.
 */
const CAPTURE_URL = "http://127.0.0.1:9457/event";

function App() {
  const [events, setEvents] = useState<AgentEvent[]>([]);
  const [status, setStatus] = useState("idle");
  const [query, setQuery] = useState("What does the MQTT broker do?");
  const fired = useRef(false);

  function log(raw: AgentEvent) {
    const body = JSON.stringify(raw);
    console.log("[agent]", body);
    setEvents((cur) => [...cur, raw]);
    // fire-and-forget; a dead capture hook must never break the probe
    void fetch(CAPTURE_URL, { method: "POST", body })
      .then((r) => void r.body?.cancel())
      .catch(() => {});
  }

  async function ask(q: string) {
    setEvents([]);
    setStatus("running");
    try {
      const result = await streamAsk(q, log);
      setStatus(`done (command resolved: ${JSON.stringify(result)})`);
    } catch (err) {
      setStatus(`rejected: ${err}`);
    }
  }

  useEffect(() => {
    const params = new URLSearchParams(window.location.search);
    if (fired.current || !params.has("e2e")) return;
    fired.current = true;
    void ask(params.get("q") ?? query);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  return (
    <main style={{ fontFamily: "sans-serif", margin: "2rem auto", maxWidth: 720 }}>
      <h1>INSTAR wiki agent — Phase 4 IPC probe</h1>
      <p>
        Raw events straight off the Tauri channel (same log in the devtools
        console). The real UI replaces this in Phase 5.
      </p>

      <form
        style={{ display: "flex", gap: "0.5rem", marginBottom: "1rem" }}
        onSubmit={(e) => {
          e.preventDefault();
          void ask(query);
        }}
      >
        <input
          style={{ flex: 1, padding: "0.4rem" }}
          value={query}
          disabled={status === "running"}
          onChange={(e) => setQuery(e.currentTarget.value)}
        />
        <button type="submit" disabled={status === "running"}>
          Ask
        </button>
      </form>

      <p>
        <em>{status}</em>
      </p>
      <pre
        style={{
          background: "#111",
          color: "#0f0",
          padding: "0.8rem",
          minHeight: 200,
          overflowX: "auto",
        }}
      >
        {events.map((ev, i) => (
          <div key={i}>{JSON.stringify(ev)}</div>
        ))}
      </pre>
    </main>
  );
}

export default App;
