package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// newLLMServer stands up an in-process Ollama double that records the last
// request (body + relevant headers) and replies with the scripted payload.
type llmServer struct {
	srv       *httptest.Server
	lastBody  string
	lastAuth  string
	lastModel string
	lastTopP  any // nil when the key was absent
}

func newLLMServer(t *testing.T, status int, contentType, payload string) *llmServer {
	t.Helper()
	s := &llmServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %q, want /chat/completions", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		s.lastBody = string(b)
		s.lastAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		s.lastModel, _ = body["model"].(string)
		s.lastTopP = body["top_p"] // nil ⇒ key absent
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		io.WriteString(w, payload)
	}))
	return s
}

const evt = "text/event-stream"

func floatPtr(f float64) *float64 { return &f }

// ---------------------------------------------------------------------------
// Complete (non-streaming — the evaluator call shape)
// ---------------------------------------------------------------------------

func TestComplete_ParsesContent_SendsEvaluatorWire(t *testing.T) {
	s := newLLMServer(t, 200, "application/json",
		`{"choices":[{"message":{"role":"assistant","content":"Hello world"}}]}`)
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	c.Model = "qwen3.8:latest"
	msg, err := c.Complete(context.Background(),
		[]Message{UserMessage("hi")},
		LlmOptions{Temperature: floatPtr(0.0)}) // evaluator: temp 0.0, NO top_p
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got, want := msg.Text(), "Hello world"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
	if msg.Role != RoleAssistant {
		t.Errorf("role = %q, want assistant", msg.Role)
	}

	// Wire pins (parity: the Python evaluator client sends temperature 0.0
	// and does NOT send top_p / max_tokens):
	wantBody := `{"model":"qwen3.8:latest","messages":[{"role":"user","content":"hi"}],"temperature":0,"stream":false}`
	if s.lastBody != wantBody {
		t.Errorf("request body drift:\n got:  %s\nwant: %s", s.lastBody, wantBody)
	}
	if s.lastTopP != nil {
		t.Errorf("top_p must be ABSENT from the evaluator request, got %v", s.lastTopP)
	}
	if s.lastAuth != "Bearer ollama" {
		t.Errorf("authorization = %q, want %q", s.lastAuth, "Bearer ollama")
	}
}

func TestComplete_SendsChatTemperatureAndTopP(t *testing.T) {
	s := newLLMServer(t, 200, "application/json",
		`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	_, err := c.Complete(context.Background(),
		[]Message{UserMessage("hi")},
		LlmOptions{Temperature: floatPtr(0.6), TopP: floatPtr(0.95)})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	// The chat client sends BOTH values (parity: agent.py `client`):
	if !strings.Contains(s.lastBody, `"temperature":0.6`) {
		t.Errorf("body missing temperature 0.6: %s", s.lastBody)
	}
	if !strings.Contains(s.lastBody, `"top_p":0.95`) {
		t.Errorf("body missing top_p 0.95: %s", s.lastBody)
	}
}

func TestComplete_ContentAsArrayJoinsTextParts(t *testing.T) {
	s := newLLMServer(t, 200, "application/json",
		`{"choices":[{"message":{"role":"assistant","content":[{"type":"text","text":"German"},{"type":"text","text":" answer"}]}}]}`)
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	msg, err := c.Complete(context.Background(),
		[]Message{UserMessage("hi")}, LlmOptions{})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got, want := msg.Text(), "German answer"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}

func TestComplete_ParsesToolCalls_ForwardsToolsAndToolChoice(t *testing.T) {
	tool := EvaluatorToolSchema()
	s := newLLMServer(t, 200, "application/json",
		`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_42","type":"function","function":{"name":"set_language","arguments":"{\"language\": \"German language\"}"}}]}}]}`)
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	msg, err := c.Complete(context.Background(),
		[]Message{SystemMessage(EvaluatorSystemPrompt), UserMessage("Wie richte ich MQTT ein?")},
		LlmOptions{
			Temperature: floatPtr(0.0),
			Tools:       []map[string]any{tool},
			ToolChoice:  "required",
		})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(msg.ToolCalls) != 1 {
		t.Fatalf("tool_calls = %d, want 1", len(msg.ToolCalls))
	}
	c0 := msg.ToolCalls[0]
	if c0.ID != "call_42" || c0.Function.Name != "set_language" {
		t.Errorf("tool call = %+v, want id call_42 / name set_language", c0)
	}
	if c0.Function.Arguments != `{"language": "German language"}` {
		t.Errorf("arguments = %q", c0.Function.Arguments)
	}

	// Request-body pins (plan D3: tool_choice "required" IS sent):
	if !strings.Contains(s.lastBody, `"tool_choice":"required"`) {
		t.Errorf("body missing tool_choice: %s", s.lastBody)
	}
	if !strings.Contains(s.lastBody, `"name":"set_language"`) {
		t.Errorf("body missing the set_language tool schema: %s", s.lastBody)
	}
	if !strings.Contains(s.lastBody, `"stream":false`) {
		t.Errorf("body must pin stream:false: %s", s.lastBody)
	}
}

func TestComplete_ToolCallWithoutArgumentsDefaultsToEmptyObject(t *testing.T) {
	s := newLLMServer(t, 200, "application/json",
		`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","function":{"name":"search_instar_wiki"}}]}}]}`)
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	msg, err := c.Complete(context.Background(), []Message{UserMessage("hi")}, LlmOptions{})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Arguments != "{}" {
		t.Errorf("arguments = %+v, want default {}", msg.ToolCalls)
	}
}

func TestComplete_APIErrorSurfacesStatusAndBody(t *testing.T) {
	s := newLLMServer(t, 400, "application/json",
		`{"error":{"message":"model qwen3.8:latest not found"}}`)
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	_, err := c.Complete(context.Background(), []Message{UserMessage("hi")}, LlmOptions{})
	var api *APIError
	if !errors.As(err, &api) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if api.Status != 400 {
		t.Errorf("status = %d, want 400", api.Status)
	}
	if !strings.Contains(api.Body, "model qwen3.8:latest not found") {
		t.Errorf("body = %q", api.Body)
	}
	want := "LLM API error: HTTP 400: "
	if !strings.HasPrefix(err.Error(), want) {
		t.Errorf("err text = %q, want prefix %q", err.Error(), want)
	}
}

func TestComplete_UnreachableWhenConnectionRefused(t *testing.T) {
	// 127.0.0.1 port 1 (discard) is closed → clean Unreachable, no panic.
	c := NewLlmClient("http://127.0.0.1:1/v1", "ollama")
	_, err := c.Complete(context.Background(), []Message{UserMessage("hi")}, LlmOptions{})
	var un *UnreachableError
	if !errors.As(err, &un) {
		t.Fatalf("err = %v, want *UnreachableError", err)
	}
	if un.BaseURL != "http://127.0.0.1:1/v1" {
		t.Errorf("base_url = %q", un.BaseURL)
	}
	if !strings.HasPrefix(err.Error(), "Ollama unreachable at http://127.0.0.1:1/v1") {
		t.Errorf("err text = %q", err.Error())
	}
}

func TestComplete_MalformedBodyAndMissingMessage(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		snippet string
	}{
		{"malformed JSON", `{not json`, "invalid completion body"},
		{"empty choices", `{"choices":[]}`, "missing choices[0].message"},
		{"no message key", `{"choices":[{"index":0}]}`, "missing choices[0].message"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newLLMServer(t, 200, "application/json", tc.body)
			defer s.srv.Close()
			c := NewLlmClient(s.srv.URL, "ollama")
			_, err := c.Complete(context.Background(), []Message{UserMessage("hi")}, LlmOptions{})
			if err == nil {
				t.Fatalf("want an error, got none (body %s)", tc.body)
			}
			if !strings.Contains(err.Error(), tc.snippet) {
				t.Errorf("err = %q, want %q", err.Error(), tc.snippet)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Stream (SSE — the agent call shape)
// ---------------------------------------------------------------------------

func collectChunks(t *testing.T, c *LlmClient) []StreamChunk {
	t.Helper()
	var out []StreamChunk
	err := c.Stream(context.Background(), []Message{UserMessage("hi")}, LlmOptions{}, func(ch StreamChunk) {
		out = append(out, ch)
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	return out
}

func TestStream_ReassemblesTextAndStopsOnDone(t *testing.T) {
	body := "data: " + `{"choices":[{"delta":{"role":"assistant","content":"Hel"},"index":0}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"content":"lo"},"index":0}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"content":" world"},"index":0,"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	s := newLLMServer(t, 200, evt, body)
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	chunks := collectChunks(t, c)
	texts := make([]string, 0, len(chunks))
	for _, ch := range chunks {
		texts = append(texts, ch.DeltaText)
	}
	if want := []string{"Hel", "lo", " world"}; !reflect.DeepEqual(texts, want) {
		t.Errorf("texts = %q, want %q", texts, want)
	}
	// finish_reason surfaces once, on the chunk that carries it:
	if chunks[2].FinishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop", chunks[2].FinishReason)
	}
}

func TestStream_ToolCallArgumentFragmentsPassThrough(t *testing.T) {
	body := "data: " + `{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"search_instar_wiki","arguments":"{\"quer"}}]},"finish_reason":null}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"y\": \"mqtt\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	s := newLLMServer(t, 200, evt, body)
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	chunks := collectChunks(t, c)
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(chunks))
	}
	f0, f1 := chunks[0].DeltaCalls[0], chunks[1].DeltaCalls[0]
	if f0.ID != "call_9" || f0.Name != "search_instar_wiki" || f0.Index != 0 {
		t.Errorf("fragment 0 = %+v", f0)
	}
	if f0.ArgumentsFragment != `{"quer` {
		t.Errorf("fragment 0 args = %q, want raw fragment", f0.ArgumentsFragment)
	}
	if f1.ArgumentsFragment != `y": "mqtt"}` {
		t.Errorf("fragment 1 args = %q, want raw fragment", f1.ArgumentsFragment)
	}
	if chunks[1].FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", chunks[1].FinishReason)
	}
}

func TestStream_ToleratesCommentsCRLFAndTrailingLine(t *testing.T) {
	body := ": keepalive\r\n\r\n" +
		"data: " + `{"choices":[{"delta":{"content":"A"}}]}` + "\r\n\n" +
		": another\r\n" +
		"data: " + `{"choices":[{"delta":{"content":"B"}}]}` + "\r\n\r\n" +
		// trailing data line WITHOUT a final newline and without [DONE]:
		"data: " + `{"choices":[{"delta":{"content":"C"}}]}`
	s := newLLMServer(t, 200, evt, body)
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	chunks := collectChunks(t, c)
	texts := make([]string, 0, len(chunks))
	for _, ch := range chunks {
		texts = append(texts, ch.DeltaText)
	}
	if want := []string{"A", "B", "C"}; !reflect.DeepEqual(texts, want) {
		t.Errorf("texts = %q, want %q", texts, want)
	}
}

func TestStream_DataPayloadSplitAcrossChunksStillParses(t *testing.T) {
	// The SSE *line* arrives across two TCP writes — bufio buffers, so the
	// JSON must still parse (Rust's chunk-boundary tolerance).
	s := &llmServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", evt)
		w.WriteHeader(200)
		flusher := w.(http.Flusher)
		io.WriteString(w, "data: {\"choices\":[{\"del")
		flusher.Flush()
		io.WriteString(w, "ta\":{\"content\":\"split\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	chunks := collectChunks(t, c)
	if len(chunks) != 1 || chunks[0].DeltaText != "split" {
		t.Errorf("chunks = %+v, want one chunk with text split", chunks)
	}
}

func TestStream_MalformedDataLineIsTypedError(t *testing.T) {
	s := newLLMServer(t, 200, evt, "data: {not json}\n\ndata: [DONE]\n\n")
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	err := c.Stream(context.Background(), []Message{UserMessage("hi")}, LlmOptions{}, func(StreamChunk) {})
	var api *APIError
	if !errors.As(err, &api) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if !strings.Contains(api.Body, "invalid SSE data") {
		t.Errorf("body = %q, want 'invalid SSE data'", api.Body)
	}
}

func TestStream_MidStreamErrorObjectIsTypedError(t *testing.T) {
	// Ollama can fail a stream AFTER emitting chunks — the error rides in
	// a data line as an OBJECT. Must be a typed error, never a silent stop.
	s := newLLMServer(t, 200, evt,
		"data: {\"choices\":[{\"delta\":{\"content\":\"so far\"}}]}\n\n"+
			"data: {\"error\":{\"message\":\"context length exceeded\",\"type\":\"api_error\"}}\n\n")
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	seen := []string{}
	err := c.Stream(context.Background(), []Message{UserMessage("hi")}, LlmOptions{}, func(ch StreamChunk) {
		seen = append(seen, ch.DeltaText)
	})
	var api *APIError
	if !errors.As(err, &api) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if !strings.Contains(api.Body, "context length exceeded") {
		t.Errorf("body = %q, want the server error message", api.Body)
	}
	if !reflect.DeepEqual(seen, []string{"so far"}) {
		t.Errorf("chunks before error = %q", seen)
	}
}

func TestStream_ContentAsArrayJoinsParts(t *testing.T) {
	s := newLLMServer(t, 200, evt,
		"data: {\"choices\":[{\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"Hallo\"},{\"type\":\"text\",\"text\":\" Welt\"}]}}]}\n\ndata: [DONE]\n\n")
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	chunks := collectChunks(t, c)
	if len(chunks) != 1 || chunks[0].DeltaText != "Hallo Welt" {
		t.Errorf("chunks = %+v, want one chunk with joined text", chunks)
	}
}

func TestStream_SendsStreamingWire(t *testing.T) {
	s := newLLMServer(t, 200, evt, "data: [DONE]\n\n")
	defer s.srv.Close()

	c := NewLlmClient(s.srv.URL, "ollama")
	if err := c.Stream(context.Background(), []Message{UserMessage("hi")}, LlmOptions{}, func(StreamChunk) {}); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if !strings.Contains(s.lastBody, `"stream":true`) {
		t.Errorf("body must pin stream:true: %s", s.lastBody)
	}
	// The chat client sends both sampling knobs; a nil top_p must NOT appear:
	if strings.Contains(s.lastBody, `"top_p"`) {
		t.Errorf("top_p must be absent when not set: %s", s.lastBody)
	}
}
