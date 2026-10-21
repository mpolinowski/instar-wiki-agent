//! The ReAct loop, hand-rolled (Phase 1 decision, rust_migration.md §9.1) —
//! the Python graph uses exactly: 3 node calls, 1 conditional edge, message
//! accumulation, node-tagged streaming (plan §3.1.5).
//!
//! ```text
//! evaluator ──▶ loop { agent-step; if tool_calls { tool-step; continue } break }
//! ```
//!
//! Phase 3 implements `run_stream` (events.rs protocol) and the evaluator;
//! Phase 1 freezes the state shape and the sender boundary the Tauri shell
//! (commands.rs) will plug its `Channel` into.

use crate::core::events::AgentEvent;
use crate::core::llm::LlmClient;
use crate::core::messages::Message;
use crate::core::tools::SearchTool;

/// Event sink the engine pushes to as it runs. Sync on purpose: the Tauri
/// `Channel` send and a test `Vec`/`mpsc` send are both sync. A `None -> err`
/// return aborts the run (e.g. the UI closed its end of the channel).
pub trait EventSink: Send {
    fn send(&mut self, event: AgentEvent) -> Result<(), String>;
}

/// A sink into a `Vec` — used by core unit tests to assert the exact event
/// sequence (plan §3.1.7 / Phase 6 step 21).
#[derive(Default)]
pub struct VecSink {
    pub events: Vec<AgentEvent>,
}

impl EventSink for VecSink {
    fn send(&mut self, event: AgentEvent) -> Result<(), String> {
        self.events.push(event);
        Ok(())
    }
}

/// The shared graph state — LangGraph's `graph_schema` + message accumulation
/// in one struct (phase 3 mutates `messages` as the loop progresses).
#[derive(Debug, Clone)]
pub struct AgentState {
    /// The raw user question (kept for the evaluator + prompt parity).
    pub query: String,
    /// Accumulated LangChain-style messages (parity with `state["messages"]`).
    pub messages: Vec<Message>,
    /// The evaluator's language decision (single source of truth, §4.3).
    pub german: bool,
    /// Per-invocation tool binding: the search endpoints the evaluator picked.
    pub search: SearchTool,
}

impl AgentState {
    /// The initial state for one turn (parity with `_initial_state`):
    /// the raw query plus the user message.
    #[must_use]
    pub fn new(query: impl Into<String>) -> Self {
        let query = query.into();
        Self {
            messages: vec![Message::user(query.clone())],
            query,
            german: false,
            search: SearchTool::new("", ""),
        }
    }
}

/// The agent engine (all agent logic, Tauri-free).
pub struct Agent {
    pub llm: LlmClient,
}

impl Agent {
    #[must_use]
    pub fn new(llm: LlmClient) -> Self {
        Self { llm }
    }

    /// Entry point for one `stream_query(query)` turn: yields the full event
    /// protocol — `status*` → `token*` → `done` | `error` — exactly like the
    /// Python API (plan §3.1.7). Phase 3 implements it.
    pub async fn run_stream<S: EventSink>(&self, state: AgentState, sink: &mut S) -> Result<(), String> {
        let _ = (state, sink);
        unimplemented!("Phase 3: evaluator → ReAct loop → tools, per plan §3.1")
    }
}
