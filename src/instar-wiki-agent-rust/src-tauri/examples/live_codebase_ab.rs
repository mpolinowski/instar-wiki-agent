//! Live A/B — Rust half (not part of `cargo test`).
//!
//! Runs the SAME question the Python half (`tests/live_codebase_ab.py`) runs,
//! against the local Ollama, and prints a machine-diffable transcript:
//!   * the deterministic tool layer (stage 1 top-k + the top hit's full
//!     function), and
//!   * one full end-to-end `core::run_stream` turn (status cues + final answer).
//!
//! `tests/run_codebase_ab.sh` captures both halves and diffs the top-k /
//! top-function blocks to prove parity. Usage:
//!   (LLM_BASE_URL / LLM_MODEL etc. exported from the repo .env)
//!   cargo run --example live_codebase_ab
use instar_wiki_agent_rust_lib::core::codebase;
use instar_wiki_agent_rust_lib::core::config::Settings;
use instar_wiki_agent_rust_lib::core::llm::LlmClient;
use instar_wiki_agent_rust_lib::core::{Agent, AgentEvent, AgentState, VecSink};

/// The A/B question — must match `tests/live_codebase_ab.py` EXACTLY.
const QUERY: &str = "how are object detection events queued and processed by the worker";

#[tokio::main]
async fn main() {
    let settings = Settings::load().expect("settings load from the environment");

    // ── deterministic tool layer: the rigorously comparable part ────────────
    // stage 1: rank the annotated source against the query.
    let hits = codebase::search_code(&settings, QUERY, 5).await.expect("search_code");
    // stage 2: read the FULL block behind the top hit.
    let top = &hits[0];
    let top_source = top["source"].as_str().expect("top has a source").to_owned();
    let top_chunk = top["chunk_index"].as_i64().expect("top has a chunk_index");
    let top_fn =
        codebase::get_code_context(&settings, &top_source, top_chunk).expect("get_code_context");

    // `.as_str()` so the source prints as a bare path (parity with the Python
    // half) rather than a JSON string (which would add quotes to every value).
    let topk: Vec<String> = hits
        .iter()
        .map(|h| format!("{}#{}", h["source"].as_str().unwrap_or("?"), h["chunk_index"]))
        .collect();
    println!("RS_TOPK: {}", topk.join(", "));
    println!("RS_TOP: {top_source}#{top_chunk}");
    println!("RS_TOPFN_BEGIN ({} bytes)", top_fn.len());
    println!("{top_fn}");
    println!("RS_TOPFN_END");

    // ── one full end-to-end turn, for the record (nondeterministic) ─────────
    // Build the client from the SAME settings both languages load, so the
    // chat + embedding calls both land on the same Ollama base URL.
    let client = LlmClient::new(settings.llm.base_url.clone(), settings.llm.model.clone());
    let agent = Agent::with_settings(client, settings);
    let mut sink = VecSink::default();
    agent
        .run_stream(AgentState::new(QUERY), &mut sink)
        .await
        .expect("run_stream finishes");

    let statuses: Vec<String> = sink
        .events
        .iter()
        .filter_map(|e| match e {
            AgentEvent::Status { code } => Some(format!("{code:?}")),
            _ => None,
        })
        .collect();
    println!("RS_TURN_STATUS_CUES: {}", statuses.join(" -> "));
    for event in &sink.events {
        match event {
            AgentEvent::Token { text } => print!("{text}"),
            AgentEvent::Status { .. } => {}
            AgentEvent::Approval { plan_id, .. } => {
                println!("\nRS_TURN_APPROVAL: {plan_id}");
            }
            AgentEvent::Done { text } => {
                println!("\nRS_TURN_FINAL: {text}");
            }
            other => println!("\nRS_TURN_EVENT: {other:?}"),
        }
    }
    println!();
    println!("LIVE_AB_OK");
}
