//! A/B parity driver (Phase 6, step 23 — rust_migration.md §4.3).
//!
//! Runs ONE question through the real Rust engine — real Ollama, real
//! production wiki search — and prints the event stream to stdout as
//! one JSON object per line, exactly the wire form the UI receives over
//! the Tauri Channel. `tests/ab_parity.py` consumes that stream and
//! compares it side-by-side with the Python `stream_query` output.
//!
//! Usage:
//!   ab_parity "<question>"
//!
//! Exit status: 0 if the terminal event was `done` (a failed turn is
//! reported by the terminal *event*, exactly like the Python generator —
//! the exit code is the harness's convenience signal).
//!
//! Deliberately not a Tauri app and not a `#[test]`: it needs to talk to
//! the live endpoints, and the transcript must be diffable by a script.

use instar_wiki_agent_rust_lib::core::{Agent, AgentEvent, AgentState, EventSink, LlmClient};

/// Prints each event as one JSON line (the wire form) and remembers the
/// terminal event, so `main` can map it to an exit status.
struct PrintSink {
    /// `"done"` or `"error"` once the terminal event has been emitted.
    terminal: Option<String>,
}

impl Default for PrintSink {
    fn default() -> Self {
        Self { terminal: None }
    }
}

impl EventSink for PrintSink {
    fn send(&mut self, event: AgentEvent) -> Result<(), String> {
        println!("{}", serde_json::to_string(&event).map_err(|e| e.to_string())?);
        if let Some(code) = match &event {
            AgentEvent::Done { .. } => Some("done"),
            AgentEvent::Error { .. } => Some("error"),
            _ => None,
        } {
            self.terminal = Some(code.to_string());
        }
        Ok(())
    }
}

#[tokio::main]
async fn main() {
    let question = match std::env::args().skip(1).next() {
        Some(q) if !q.trim().is_empty() => q,
        _ => {
            eprintln!("usage: ab_parity \"<question>\"");
            std::process::exit(2);
        }
    };

    let agent = Agent::new(LlmClient::default());
    let state = AgentState::new(question);

    let mut sink = PrintSink::default();
    // `run_stream` returns `Ok(())` even for a failed turn — the failure
    // travels as the terminal `error` EVENT (Python generator parity),
    // so the sink's remembered terminal is what we grade on.
    if let Err(e) = agent.run_stream(state, &mut sink).await {
        eprintln!("ab_parity: engine aborted: {e}");
    }

    match sink.terminal.as_deref() {
        Some("done") => {}
        other => {
            eprintln!("ab_parity: terminal event was {other:?} (expected done)");
            std::process::exit(1);
        }
    }
}
