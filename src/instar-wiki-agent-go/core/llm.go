package core

import (
	"context"
	"net/http"
	"strconv"
)

// LLM errors split the way the Rust client did (and the way the UI needs
// them): Unreachable = the endpoint cannot be reached at all (Ollama down),
// APIError = the endpoint answered with an error status or a non-JSON body.
// Both carry readable text suitable for the "error" event.

// UnreachableError — connection failed (refused, DNS, timeout).
type UnreachableError struct {
	BaseURL string
	Reason  string
}

func (e UnreachableError) Error() string {
	return "Ollama endpoint not reachable at " + e.BaseURL + ": " + e.Reason
}

// APIError — Ollama answered with an error status/body.
type APIError struct {
	Status int
	Body   string
}

func (e APIError) Error() string {
	return "Ollama returned HTTP " + strconv.Itoa(e.Status) + ": " + e.Body
}

// ToolSchema is one OpenAI function-calling entry, as sent in the
// "tools" array of chat/completions (name + description + parameter
// schema). Descriptions are the verbatim Python @tool docstrings.
type ToolSchema struct {
	Type     string `json:"type"` // always "function"
	Function struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Parameters  any    `json:"parameters"`
	} `json:"function"`
}

// LlmOptions is the shape of one chat/completions request beyond messages.
type LlmOptions struct {
	Model       string       `json:"model"`
	Temperature float64      `json:"temperature"`
	TopP        float64      `json:"top_p"`
	Stream      bool         `json:"stream"`
	Tools       []ToolSchema `json:"tools,omitempty"`
	ToolChoice  string       `json:"tool_choice,omitempty"` // e.g. "required" (the evaluator)
}

// StreamChunk is one assembled SSE delta: the optional text fragment and
// the tool_call argument fragments (concatenated as raw strings — parsed
// only when the message is complete, per plan §7 risk 3).
type StreamChunk struct {
	DeltaText    string
	DeltaCalls   []ToolCallFragment
	FinishReason string
}

// ToolCallFragment — one (possibly partial) tool call inside a delta.
// Arguments arrive as string fragments across deltas for a single index.
type ToolCallFragment struct {
	Index             int
	ID                string
	Name              string
	ArgumentsFragment string
}

// LlmClient is the thin Ollama (OpenAI-compatible) client the engine uses
// for both call shapes: Complete (evaluator, non-streaming) and Stream
// (agent step). No framework — stdlib net/http against /v1/chat/completions.
type LlmClient struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
}

// NewLlmClient builds a client for the given endpoint and key.
// A nil http.Client falls back to http.DefaultClient.
func NewLlmClient(baseURL, apiKey string) *LlmClient {
	return &LlmClient{BaseURL: baseURL, APIKey: apiKey, HTTP: http.DefaultClient}
}

// Complete runs one non-streaming chat/completions call and returns the
// single assistant message (text and/or tool calls).
func (c *LlmClient) Complete(ctx context.Context, messages []Message, opts LlmOptions) (Message, error) {
	return Message{}, notImplemented("Complete lands in Phase 2")
}

// Stream runs one streaming chat/completions call, invoking emit for each
// assembled delta chunk until the stream ends.
func (c *LlmClient) Stream(ctx context.Context, messages []Message, opts LlmOptions, emit func(StreamChunk)) error {
	return notImplemented("Stream lands in Phase 2")
}

// Embed sends one input to the embeddings endpoint (Phase 9) and returns
// the vector.
func (c *LlmClient) Embed(ctx context.Context, model, input string) ([]float64, error) {
	return nil, notImplemented("Embed lands in Phase 9")
}

func notImplemented(what string) error {
	return &notImplementedError{what: what}
}

type notImplementedError struct{ what string }

func (e *notImplementedError) Error() string { return "not implemented yet: " + e.what }
