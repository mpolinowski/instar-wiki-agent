//! OpenAI-chat-format messages (the wire shape Ollama's `/v1` API uses),
//! mirroring LangChain's `AIMessage`/`HumanMessage`/`SystemMessage`/
//! `ToolMessage` that the Python graph accumulates.

use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Role {
    System,
    User,
    Assistant,
    Tool,
}

/// `function` block of a tool call (OpenAI wire shape — must be nested, not
/// top-level, or the echoed message is rejected by the model API).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ToolCallFunction {
    pub name: String,
    /// Raw JSON-object string (parsed once the stream is fully assembled).
    /// `String` (not `Option`) so a partially assembled call serializes as `{}`.
    pub arguments: String,
}

impl Default for ToolCallFunction {
    fn default() -> Self {
        Self { name: String::new(), arguments: "{}".into() }
    }
}

/// One requested tool call on an assistant message (OpenAI wire shape).
///
/// `arguments` is kept as a JSON *string* exactly as Ollama sends it in
/// streamed deltas — reassembly means concatenating strings across deltas and
/// parsing once at the end. This is the single most subtle bit of the port
/// (plan §6 risk 2), and keeping the string here at the message level mirrors
/// the wire format rather than pre-parsed values.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ToolCall {
    pub id: String,
    #[serde(rename = "type", default)]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub call_type: Option<String>,
    #[serde(default)]
    pub function: ToolCallFunction,
}

/// One message of the accumulated state (LangGraph `AgentState.messages`
/// equivalent). Tool messages echo the `tool_call_id` they respond to —
/// exactly how `tool_node` appends them in `agent.py`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Message {
    pub role: Role,
    /// `None` for plain assistant tool-call decisions (text is optional).
    pub content: Option<String>,
    // Assistant:
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_calls: Option<Vec<ToolCall>>,
    // Tool:
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_call_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
}

impl Message {
    pub fn system(content: impl Into<String>) -> Self {
        Self::simple(Role::System, content)
    }

    pub fn user(content: impl Into<String>) -> Self {
        Self::simple(Role::User, content)
    }

    pub fn assistant(content: impl Into<String>) -> Self {
        Self::simple(Role::Assistant, content)
    }

    /// An assistant message carrying tool calls (possibly with no text).
    pub fn assistant_tool_calls(calls: Vec<ToolCall>) -> Self {
        Self {
            role: Role::Assistant,
            content: None,
            tool_calls: Some(calls),
            tool_call_id: None,
            name: None,
        }
    }

    /// The tool result message echoing one `tool_call_id` (parity rule §4.3).
    pub fn tool(name: impl Into<String>, tool_call_id: impl Into<String>, content: impl Into<String>) -> Self {
        Self {
            role: Role::Tool,
            content: Some(content.into()),
            tool_calls: None,
            tool_call_id: Some(tool_call_id.into()),
            name: Some(name.into()),
        }
    }

    #[must_use]
    fn simple(role: Role, content: impl Into<String>) -> Self {
        Self {
            role,
            content: Some(content.into()),
            tool_calls: None,
            tool_call_id: None,
            name: None,
        }
    }

    /// The conditional edge in `route_after_agent`: does this message carry
    /// tool calls (loop back) or are we done?
    #[must_use]
    pub fn wants_tools(&self) -> bool {
        self.tool_calls
            .as_ref()
            .is_some_and(|calls| !calls.is_empty())
    }

    #[must_use]
    pub fn text(&self) -> &str {
        self.content.as_deref().unwrap_or("")
    }
}
