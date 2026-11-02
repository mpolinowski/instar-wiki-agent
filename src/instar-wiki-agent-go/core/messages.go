package core

// The OpenAI-chat message format (the wire shape Ollama's /v1 API uses),
// mirroring the LangChain AIMessage/HumanMessage/SystemMessage/ToolMessage
// the Python graph accumulates.

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// FunctionCall is the `function` block of a tool call. The wire shape must
// be nested (not flat), or the echoed assistant message is rejected by the
// model API. Arguments stay a raw JSON-object string — streamed deltas are
// concatenated as strings and parsed only once the message is fully
// assembled (plan §7 risk 3).
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // raw JSON string
}

// ToolCall is one tool call requested by an assistant message (OpenAI
// wire shape).
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type,omitempty"` // "function"
	Function FunctionCall `json:"function"`
}

// Message is one accumulated state message (LangGraph AgentState.messages).
// Tool messages echo the tool_call_id they respond to — exactly how
// tool_node appends them in agent.py.
type Message struct {
	Role Role `json:"role"`

	// Pointer so a plain assistant tool-call decision (text optional)
	// serializes without a "content" key, same as the Rust/Python ports.
	Content *string `json:"content,omitempty"`

	// Assistant: the tool calls it requested (empty ⇒ no calls).
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`

	// Tool: the call it answers + the tool name (Python ToolMessage).
	ToolCallID string `json:"tool_call_id,omitempty"`
	Name       string `json:"name,omitempty"`
}

// WantsTools is the conditional edge of route_after_agent: does this
// message carry tool calls (loop back to the tool step) or are we done?
func (m Message) WantsTools() bool { return len(m.ToolCalls) > 0 }

// Text returns the message's text ("" when absent).
func (m Message) Text() string {
	if m.Content == nil {
		return ""
	}
	return *m.Content
}

func strPtr(s string) *string { return &s }

// SystemMessage builds a system message.
func SystemMessage(content string) Message {
	return Message{Role: RoleSystem, Content: strPtr(content)}
}

// UserMessage builds a user message.
func UserMessage(content string) Message { return Message{Role: RoleUser, Content: strPtr(content)} }

// AssistantMessage builds an assistant text message.
func AssistantMessage(content string) Message {
	return Message{Role: RoleAssistant, Content: strPtr(content)}
}

// AssistantToolMessage builds an assistant message carrying tool calls
// (possibly with no text at all).
func AssistantToolMessage(calls []ToolCall) Message {
	return Message{Role: RoleAssistant, ToolCalls: calls}
}

// ToolMessage builds the tool result echoing one tool_call_id (parity §4.4).
func ToolMessage(name, toolCallID, content string) Message {
	return Message{Role: RoleTool, Content: strPtr(content), ToolCallID: toolCallID, Name: name}
}
