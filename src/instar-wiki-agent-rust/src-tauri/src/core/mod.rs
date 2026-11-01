//! The Tauri-free agent core (port of `src/instar_wiki_agent/agent.py`).
//!
//! Design rule (rust_migration.md §4.1): **none of these modules import
//! `tauri`** — the engine is pure Rust (tokio + reqwest + scraper) so it can
//! be unit-tested against a mock LLM server, and the Tauri layer stays a thin
//! shell of `#[tauri::command]` wrappers over [`agent::run_stream`].

pub mod agent;
pub mod approvals;
pub mod camera;
pub mod codebase;
pub mod commands;
pub mod config;
pub mod events;
pub mod llm;
pub mod messages;
pub mod tools;

pub use agent::{Agent, AgentState, Evaluation, EventSink, VecSink};
pub use approvals::PendingPlan;
pub use events::{AgentEvent, StatusKind};
pub use llm::{CompleteResult, CompleteToolCall, LlmClient, LlmError, SseStream, StreamChunk};
pub use messages::{Message, Role, ToolCall, ToolCallFunction};
pub use tools::{ScrapeTool, SearchTool};
