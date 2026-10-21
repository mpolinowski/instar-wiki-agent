//! The UI event protocol — a 1:1 mirror of Python `stream_query` (plan §3.1.7,
//! rule 3 in §4.1). Wire form (serde JSON over the Tauri Channel):
//!
//! ```text
//! {"type":"status","code":"thinking" | "search"}
//! {"type":"token","text":"…"}
//! {"type":"done","text":"…"}     terminal, success
//! {"type":"error","text":"…"}    terminal, failure
//! ```

use serde::{Deserialize, Serialize};

/// A progress code carried by [`AgentEvent::Status`]. Kept as the exact
/// strings the Python app emits (`"thinking"`, `"search"`); the UI localizes.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum StatusKind {
    Thinking,
    Search,
}

impl Default for StatusKind {
    fn default() -> Self {
        Self::Thinking
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum AgentEvent {
    /// Transient progress hint; the UI shows the latest until tokens start.
    Status { code: StatusKind },
    /// An incremental piece of the final answer (append as it arrives).
    Token { text: String },
    /// Terminal: the run finished; payload is the full answer text.
    Done { text: String },
    /// Terminal: the run failed; payload is the error description.
    Error { text: String },
}

impl AgentEvent {
    /// True when this event ends the turn (done or error).
    #[must_use]
    pub fn is_terminal(&self) -> bool {
        matches!(self, Self::Done { .. } | Self::Error { .. })
    }

    /// True when the event carries visible answer text (token or done).
    #[must_use]
    pub fn carries_text(&self) -> bool {
        matches!(self, Self::Token { .. } | Self::Done { .. })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn serde_roundtrip_matches_wire_shape() {
        let json = r#"{"type":"status","code":"thinking"}"#;
        let ev: AgentEvent = serde_json::from_str(json).expect("parse");
        assert_eq!(ev, AgentEvent::Status { code: StatusKind::Thinking });

        let token = AgentEvent::Token { text: "Hi ".into() };
        assert_eq!(
            serde_json::to_string(&token).expect("serialize"),
            r#"{"type":"token","text":"Hi "}"#
        );

        let done = AgentEvent::Done { text: "x".into() };
        assert!(done.is_terminal() && done.carries_text());
        let err = AgentEvent::Error { text: "x".into() };
        assert!(err.is_terminal() && !err.carries_text()); // error text is a description, not the answer
        assert!(!AgentEvent::Status { code: StatusKind::Search }.carries_text());
    }
}
