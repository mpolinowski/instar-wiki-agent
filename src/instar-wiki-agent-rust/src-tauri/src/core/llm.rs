//! Minimal OpenAI-compatible client for local Ollama (plan §4.2: replaces both
//! the plain `ChatOpenAI` path and the `with_structured_output` path).
//!
//! Phase 2 implements `complete` (non-streaming, for the evaluator) and
//! `stream` (SSE, for the agent step); Phase 1 freezes the shapes + errors.

use thiserror::Error;

use crate::core::config::{API_KEY, BASE_URL, MODEL};

/// Transport-level failure of an LLM call (surfaced as an `error` event).
#[derive(Debug, Error, PartialEq, Eq)]
pub enum LlmError {
    /// The request could not be made at all (connection refused, timeout).
    #[error("Ollama unreachable at {base_url}: {reason}")]
    Unreachable { base_url: String, reason: String },

    /// The server answered but the body is not what we can consume.
    #[error("LLM API error: HTTP {status}: {body}")]
    Api { status: u16, body: String },
}

/// One streamed `choices[0].delta` (the JSON object of an SSE `data:` line).
#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamDelta {
    pub role: Option<String>,
    /// Usually a string; kept `Value` to survive non-string edge cases.
    pub content: Option<serde_json::Value>,
    /// Tool-call fragments arriving with an `index` (plan §6 risk 2).
    pub tool_calls: Option<Vec<StreamToolCall>>,
}

#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamToolCall {
    pub index: Option<u32>,
    pub id: Option<String>,
    pub r#type: Option<String>,
    pub function: Option<StreamToolCallFunction>,
}

#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamToolCallFunction {
    pub name: Option<String>,
    /// A JSON *string fragment* — concatenated across deltas (risk 2).
    pub arguments: Option<String>,
}

/// One `data:` line of an SSE stream.
#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamChunk {
    pub choices: Vec<StreamChoice>,
}

#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamChoice {
    pub delta: StreamDelta,
    pub finish_reason: Option<String>,
}

/// Bound to the local Ollama endpoint (config in `config.rs`, kept identical
/// to `agent.py` so request payloads compare in the A/B parity run).
#[derive(Debug, Clone)]
pub struct LlmClient {
    pub base_url: String,
    pub model: String,
    /// Shared HTTP client (connection pool kept per app instance).
    pub http: reqwest::Client,
}

impl Default for LlmClient {
    fn default() -> Self {
        Self::new(BASE_URL, MODEL)
    }
}

impl LlmClient {
    #[must_use]
    pub fn new(base_url: impl Into<String>, model: impl Into<String>) -> Self {
        Self {
            base_url: base_url.into(),
            model: model.into(),
            http: reqwest::Client::new(),
        }
    }

    #[must_use]
    pub fn bearer(&self) -> String {
        format!("Bearer {API_KEY}")
    }
}
