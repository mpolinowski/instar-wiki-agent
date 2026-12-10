// Package core — LLM client for local Ollama (OpenAI-compatible /v1 API).
//
// Phase 2 implements the two call shapes the engine needs: Complete
// (non-streaming, for the evaluator) and Stream (SSE, for the agent step).
// No SDK — stdlib net/http against {base}/chat/completions, wire shapes
// kept byte-comparable with the Python app's LangChain payloads (A/B
// parity run) and with the Rust track's client (same error strings).
package core

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// CompleteTimeout caps a non-streaming call — parity with LangChain's
// ChatOpenAI default request_timeout (600 s). Streaming has NO hard
// deadline (a long answer is not a timeout); the caller's context only.
const CompleteTimeout = 600 * time.Second

// ---------------------------------------------------------------------------
// Errors — the exact Rust-client strings (A/B parity compares error text).
// ---------------------------------------------------------------------------

// UnreachableError: the endpoint could not be reached at all
// (connection refused, DNS, timeout).
type UnreachableError struct {
	BaseURL string
	Reason  string
}

func (e *UnreachableError) Error() string {
	return "Ollama unreachable at " + e.BaseURL + ": " + e.Reason
}

// APIError: the endpoint answered, but with an error status or an
// unparseable/unusable body.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return "LLM API error: HTTP " + strconv.Itoa(e.Status) + ": " + e.Body
}

// ---------------------------------------------------------------------------
// Request
// ---------------------------------------------------------------------------

// LlmOptions are the per-call knobs. The floats are pointers on purpose:
// wire parity with the Python app is per-call, not one-size-fits-all —
// the evaluator client sends temperature 0.0 and NO top_p, the chat
// client sends 0.6 + 0.95. A nil field is omitted from the JSON body.
type LlmOptions struct {
	Temperature *float64
	TopP        *float64
	Tools       []map[string]any // wire schemas (tools.go / EvaluatorToolSchema)
	ToolChoice  string           // e.g. "required" — the evaluator (plan D3)
}

type chatRequest struct {
	Model       string           `json:"model"`
	Messages    []Message        `json:"messages"`
	Temperature *float64         `json:"temperature,omitempty"`
	TopP        *float64         `json:"top_p,omitempty"`
	Tools       []map[string]any `json:"tools,omitempty"`
	ToolChoice  string           `json:"tool_choice,omitempty"`
	Stream      bool             `json:"stream"`
}

// LlmClient is the thin Ollama client. BaseURL already carries the /v1
// suffix (config), the endpoint path is appended here.
type LlmClient struct {
	BaseURL string
	Model   string
	APIKey  string
	HTTP    *http.Client // no client-wide timeout — streaming must not be cut
}

// NewLlmClient builds a client for the given endpoint + model + key.
// A nil http.Client falls back to http.DefaultClient.
func NewLlmClient(baseURL, apiKey string) *LlmClient {
	return &LlmClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Model:   DefaultModel,
		APIKey:  apiKey,
		HTTP:    http.DefaultClient,
	}
}

// NewLlmClientWithModel — test helper (and explicit-model construction).
func NewLlmClientWithModel(baseURL, apiKey, model string) *LlmClient {
	c := NewLlmClient(baseURL, apiKey)
	c.Model = model
	return c
}

func (c *LlmClient) do(ctx context.Context, messages []Message, opts LlmOptions, stream bool) (*http.Response, error) {
	if c.HTTP == nil {
		c.HTTP = http.DefaultClient
	}
	body := chatRequest{
		Model:       c.Model,
		Messages:    messages,
		Temperature: opts.Temperature,
		TopP:        opts.TopP,
		Tools:       opts.Tools,
		ToolChoice:  opts.ToolChoice,
		Stream:      stream,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, &APIError{Status: 200, Body: "request marshal: " + err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", strings.NewReader(string(payload)))
	if err != nil {
		return nil, &UnreachableError{BaseURL: c.BaseURL, Reason: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, &UnreachableError{BaseURL: c.BaseURL, Reason: err.Error()}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := readAllLossy(resp.Body)
		resp.Body.Close()
		return nil, &APIError{Status: resp.StatusCode, Body: errBody}
	}
	return resp, nil
}

// Complete runs one non-streaming chat/completions call and returns the
// assistant message (text and/or tool calls). Parity notes: 200-with-malformed
// body and missing choices[0].message are typed APIError (never a panic),
// mirroring the Rust client's error strings.
func (c *LlmClient) Complete(ctx context.Context, messages []Message, opts LlmOptions) (Message, error) {
	ctx, cancel := context.WithTimeout(ctx, CompleteTimeout)
	defer cancel()
	resp, err := c.do(ctx, messages, opts, false)
	if err != nil {
		return Message{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return Message{}, &APIError{Status: 200, Body: "read body: " + err.Error()}
	}
	var cr chatResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return Message{}, &APIError{Status: 200, Body: "invalid completion body: " + err.Error()}
	}
	if len(cr.Choices) == 0 || cr.Choices[0].Message == nil {
		return Message{}, &APIError{Status: 200, Body: "missing choices[0].message"}
	}
	return cr.Choices[0].Message.message(), nil
}

// chatResponse is the non-streaming reply. Content is deferred (RawMessage)
// because Ollama may return it as a string, null, or an array of typed
// parts — normalized by message() below (parity with Rust's `_content_to_text`
// handling).
type chatResponse struct {
	Choices []choice `json:"choices"`
}

type choice struct {
	Message *wrappedMessage `json:"message"`
}

type wrappedMessage struct {
	Role      string           `json:"role"`
	Content   *json.RawMessage `json:"content"`
	ToolCalls []rawToolCall    `json:"tool_calls"`
}

func (w wrappedMessage) message() Message {
	var content *string
	if w.Content != nil {
		var text string
		if err := json.Unmarshal(*w.Content, &text); err == nil {
			content = &text
		} else {
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if err := json.Unmarshal(*w.Content, &parts); err == nil {
				joined := ""
				for _, p := range parts {
					joined += p.Text
				}
				content = &joined
			}
		}
	}
	msg := Message{Role: Role(w.Role), Content: content}
	for _, tc := range w.ToolCalls {
		if tc.ID == "" || tc.Function.Name == "" {
			continue
		}
		args := tc.Function.Arguments
		if args == "" {
			args = "{}"
		}
		msg.ToolCalls = append(msg.ToolCalls, ToolCall{
			ID:   tc.ID,
			Type: "function",
			Function: FunctionCall{
				Name:      tc.Function.Name,
				Arguments: args,
			},
		})
	}
	return msg
}

type rawToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ---------------------------------------------------------------------------
// Streaming (SSE)
// ---------------------------------------------------------------------------

// Stream runs one streaming chat/completions call and invokes emit for
// each assembled delta chunk until the stream ends ([DONE] or EOF).
// There is deliberately no hard deadline here — a long answer is not a
// timeout; cancellation goes through the caller's context. A connection
// that DROPS mid-stream is a typed Unreachable error (parity with the
// Rust client's "stream interrupted" path), never a silent stop.
func (c *LlmClient) Stream(ctx context.Context, messages []Message, opts LlmOptions, emit func(StreamChunk)) error {
	resp, err := c.do(ctx, messages, opts, true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	for {
		line, rerr := reader.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if chunk, hasPayload, derr := parseSSELine(trimmed); hasPayload {
			if derr != nil {
				return derr
			}
			if chunk != nil {
				emit(*chunk)
			}
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if rerr != io.EOF {
				return &UnreachableError{BaseURL: c.BaseURL, Reason: "stream interrupted: " + rerr.Error()}
			}
			// EOF: the (optionally trailing, newline-less) line above was
			// already processed — the stream is simply over.
			return nil
		}
	}
}

// parseSSELine classifies one SSE line. Returns (chunk, hasPayload, err):
// hasPayload=false for comments/empty lines/[DONE]; a non-nil *chunk is the
// caller's signal to emit. Tolerates CRLF and `: keep-alive` comments,
// matching the Rust client's parser semantics (plan §5 step 5).
func parseSSELine(line string) (*StreamChunk, bool, error) {
	line = strings.TrimRight(line, " \r")
	if line == "" || strings.HasPrefix(line, ":") {
		return nil, false, nil
	}
	payload, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return nil, false, nil
	}
	payload = strings.TrimSpace(payload)
	if payload == "[DONE]" {
		return nil, false, nil
	}
	var sc sseChunk
	if err := json.Unmarshal([]byte(payload), &sc); err != nil {
		return nil, true, &APIError{Status: 200, Body: "invalid SSE data: " + err.Error()}
	}
	// Ollama surfaces mid-stream failures as an error OBJECT inside a data
	// line — typed error, not a silent empty chunk.
	if sc.Error != nil {
		msg := sc.Error.Message
		if msg == "" {
			msg = payload
		}
		return nil, true, &APIError{Status: 200, Body: "stream error: " + msg}
	}
	chunk := StreamChunk{}
	var finish *string
	for i := range sc.Choices {
		ch := &sc.Choices[i]
		if finish == nil {
			finish = ch.FinishReason
		}
		chunk.DeltaText += NormalizeContent(ch.Delta.Content)
		for _, tc := range ch.Delta.ToolCalls {
			// Arguments are RAW JSON fragments that must be concatenated as
			// strings downstream — never re-parsed here.
			chunk.DeltaCalls = append(chunk.DeltaCalls, ToolCallFragment{
				Index:             tc.Index,
				ID:                tc.ID,
				Name:              tc.Function.Name,
				ArgumentsFragment: tc.Function.Arguments,
			})
		}
	}
	if finish != nil {
		chunk.FinishReason = *finish
	}
	return &chunk, true, nil
}

// sseChunk is one `data:` payload of an SSE stream (delta shape). Content
// is deferred: string | null | array-of-parts, normalized on the way out.
type sseChunk struct {
	Error   *sseError   `json:"error"`
	Choices []sseChoice `json:"choices"`
}

type sseError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

type sseChoice struct {
	Delta        sseDelta `json:"delta"`
	FinishReason *string  `json:"finish_reason"`
}

type sseDelta struct {
	Role      string              `json:"role"`
	Content   *json.RawMessage    `json:"content"`
	ToolCalls []rawStreamToolCall `json:"tool_calls"`
}

type rawStreamToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// NormalizeContent turns content (string | array-of-text-parts | null) into
// plain text — the same normalization on the streaming and non-streaming
// paths (Ollama's content-block layout, see agent.py L924).
func NormalizeContent(raw *json.RawMessage) string {
	if raw == nil {
		return ""
	}
	var text string
	if err := json.Unmarshal(*raw, &text); err == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(*raw, &parts); err == nil {
		joined := ""
		for _, p := range parts {
			joined += p.Text
		}
		return joined
	}
	return ""
}

// ---------------------------------------------------------------------------
// Stream chunk shapes (the emit contract of Stream; consumed in Phase 3)
// ---------------------------------------------------------------------------

// StreamChunk is one assembled SSE delta: the optional text fragment and
// the tool_call fragments. Reassembly (concatenating arguments across
// chunks by index) is the AGENT LOOP's job — the client passes fragments
// through untouched (plan risk: fragmented tool_call arguments).
type StreamChunk struct {
	// DeltaText is the text fragment of this delta ("" when the delta
	// carried no text).
	DeltaText string
	// DeltaCalls are the raw tool_call fragments in this delta.
	DeltaCalls []ToolCallFragment
	// FinishReason is "stop" / "tool_calls" / … once the server sends it
	// ("" until then).
	FinishReason string
}

// ToolCallFragment — one (possibly partial) tool call inside a delta.
// ArgumentsFragment is a raw JSON string fragment: for one call the server
// may split the arguments across several deltas sharing the same Index.
type ToolCallFragment struct {
	Index             int
	ID                string
	Name              string
	ArgumentsFragment string
}

// ---------------------------------------------------------------------------
// Embeddings (Phase 9 — the codebase RAG query vector)
// ---------------------------------------------------------------------------

// Embed sends one input to the embeddings endpoint and returns the vector
// (parity: the Rust client's embed — wire body {model, input} with input as
// a PLAIN STRING, Bearer auth, data[0].embedding out). Error shapes mirror
// the Rust client: transport failure → UnreachableError; non-2xx → APIError
// carrying the raw body; 200-with-unparseable-body, missing data[0].embedding,
// or an all-non-numeric vector → typed APIError, never a panic.
func (c *LlmClient) Embed(ctx context.Context, model, input string) ([]float64, error) {
	if c.HTTP == nil {
		c.HTTP = http.DefaultClient
	}
	payload, err := json.Marshal(map[string]any{"model": model, "input": input})
	if err != nil {
		return nil, &APIError{Status: 200, Body: "request marshal: " + err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/embeddings", strings.NewReader(string(payload)))
	if err != nil {
		return nil, &UnreachableError{BaseURL: c.BaseURL, Reason: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, &UnreachableError{BaseURL: c.BaseURL, Reason: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := readAllLossy(resp.Body)
		return nil, &APIError{Status: resp.StatusCode, Body: errBody}
	}
	raw, err := readAllLossy(resp.Body)
	if err != nil {
		return nil, &APIError{Status: 200, Body: err.Error()}
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, &APIError{Status: 200, Body: err.Error()}
	}
	vec, ok := embedVector(parsed)
	if !ok {
		return nil, &APIError{Status: 200, Body: "missing data[0].embedding"}
	}
	if len(vec) == 0 {
		return nil, &APIError{Status: 200, Body: "empty embedding vector"}
	}
	return vec, nil
}

// embedVector walks data[0].embedding the way Rust's pointer("/data/0/embedding")
// navigation does: any missing or mis-typed level is a failure, and only the
// numeric entries of the array are kept (Rust filter_map parity).
func embedVector(parsed any) ([]float64, bool) {
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, false
	}
	data, ok := obj["data"].([]any)
	if !ok || len(data) == 0 {
		return nil, false
	}
	first, ok := data[0].(map[string]any)
	if !ok {
		return nil, false
	}
	emb, ok := first["embedding"].([]any)
	if !ok {
		return nil, false
	}
	vec := make([]float64, 0, len(emb))
	for _, entry := range emb {
		if f, ok := entry.(float64); ok {
			vec = append(vec, f)
		}
	}
	return vec, true
}

// notImplemented — a readable marker for surfaces that are frozen now and
// implemented in a later phase (tools.go / agent.go also lean on it).
func notImplemented(what string) error {
	return &notImplementedError{what: what}
}

type notImplementedError struct{ what string }

func (e *notImplementedError) Error() string { return "not implemented yet: " + e.what }
