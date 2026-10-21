//! Manual end-to-end smoke test against local Ollama (not part of `cargo test`).
//!
//! Runs ONE real query through the full engine — evaluator
//! (language decision → derived endpoints) and the ReAct loop
//! (search → scrape → answer) — and prints the wire events exactly as
//! a Tauri Channel would carry them.
//!
//! Usage:
//!   cargo run --example ask
//!   cargo run --example ask "Wie richte ich den MQTT-Broker ein?"

use instar_wiki_agent_rust_lib::core::{Agent, AgentEvent, AgentState, EventSink, LlmClient};

/// Prints every event on the wire — the Tauri Channel's job, done by hand.
struct PrintSink;

impl EventSink for PrintSink {
    fn send(&mut self, event: AgentEvent) -> Result<(), String> {
        println!("{}", serde_json::to_string(&event).expect("our own events always serialize"));
        Ok(())
    }
}

#[tokio::main]
async fn main() {
    let query = std::env::args()
        .nth(1)
        .unwrap_or_else(|| "What does the MQTT broker do?".to_owned());
    println!("> {query}\n");

    let agent = Agent::new(LlmClient::default());
    let mut sink = PrintSink;
    // `run_stream` is `Ok(())` even on a failed turn: the failure arrives as
    // the terminal `error` event, exactly like the Python generator.
    agent
        .run_stream(AgentState::new(query), &mut sink)
        .await
        .expect("engine never panics on tool/model failures");

    println!("\nE2E_OK");
}
