//! The UI event protocol — a 1:1 mirror of Python `stream_query` (plan §3.1.7,
//! rule 3 in §4.1). Wire form (serde JSON over the Tauri Channel):
//!
//! ```text
//! {"type":"status","code":"thinking" | "search" | "executing" | "rejecting"}
//! {"type":"token","text":"…"}
//! {"type":"done","text":"…"}                  terminal, success
//! {"type":"approval","plan_id":"…","changes":[…],"expires_in_seconds":600}
//!                                            terminal — a camera plan awaits
//!                                            the user's decision (Step 4's
//!                                            `resolve_approval` resumes it)
//! {"type":"error","text":"…"}                 terminal, failure
//! ```

use serde::{Deserialize, Serialize};
use serde_json::Value;

/// A progress code carried by [`AgentEvent::Status`]. Kept as the exact
/// strings the Python app emits (`"thinking"`, `"search"`, and the
/// resume-path `"executing"` / `"rejecting"` from `resume_query`);
/// the UI localizes.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum StatusKind {
    Thinking,
    Search,
    /// `resume_query`'s cue for an `approve` decision — the device write is
    /// in flight (or about to be reported back).
    Executing,
    /// `resume_query`'s cue for a `reject` decision — nothing is being
    /// written; the model is narrating the rejection.
    Rejecting,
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
    /// Terminal: the turn ended with a validated camera plan awaiting the
    /// user's decision. Nothing has been written (parity: Python's
    /// `("approval", payload)` from `stream_query` / the LangGraph
    /// interrupt; the payload shape — `plan_id`, `changes`,
    /// `expires_in_seconds` — is the frozen IPC contract, Step 4's
    /// `resolve_approval` consumes this `plan_id`).
    Approval {
        plan_id: String,
        changes: Value,
        expires_in_seconds: i64,
    },
    /// Terminal: the run failed; payload is the error description.
    Error { text: String },
}

impl AgentEvent {
    /// True when this event ends the turn (done, approval or error).
    #[must_use]
    pub fn is_terminal(&self) -> bool {
        matches!(self, Self::Done { .. } | Self::Approval { .. } | Self::Error { .. })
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

        // The approval wire shape is the frozen IPC contract (Step 4 keys
        // off plan_id; Step 5 renders `changes`).
        let approval = AgentEvent::Approval {
            plan_id: "abcdef123456".into(),
            changes: serde_json::json!([{"command_id": "odattr", "params": {"enable": "1"}}]),
            expires_in_seconds: 600,
        };
        let wire = serde_json::to_string(&approval).expect("serialize");
        assert_eq!(
            wire,
            r#"{"type":"approval","plan_id":"abcdef123456","changes":[{"command_id":"odattr","params":{"enable":"1"}}],"expires_in_seconds":600}"#
        );
        assert!(approval.is_terminal() && !approval.carries_text());
    }
}
