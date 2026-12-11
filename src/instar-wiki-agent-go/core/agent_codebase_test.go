package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Agent-level codebase tool tests (Phase 9, step 2).
//
// Two contracts are pinned here, both anchored on the Python reference:
//
//  1. the WRAPPER envelope — search_codebase without an index answers with
//     the compact {"ok": false, "error": ...} JSON (mirrors
//     tests/test_codebase.py::test_search_codebase_tool_returns_structured_error_without_index);
//  2. the FULL TWO-STEP TURN — evaluator → search_codebase tool call →
//     final answer — with the event sequence, the tool-call echo, and the
//     EXACT model-visible tool output bytes on the turn-2 wire.
//
// The SSE stream and the success envelope below were generated with inline
// python3 (json.dumps defaults / ensure_ascii=False, indent=2) and pasted in
// verbatim — never typed by eye.
// ---------------------------------------------------------------------------

// TestAgentSearchCodebaseToolWithoutIndexReturnsStructuredError mirrors
// tests/test_codebase.py:348 — a missing index must surface as VALID JSON the
// agent can read, not a raw exception. The envelope is json.dumps' default
// rendering (ensure_ascii=True, separators ", " / ": ").
func TestAgentSearchCodebaseToolWithoutIndexReturnsStructuredError(t *testing.T) {
	settings := &Settings{}
	settings.Codebase.DBDir = filepath.Join(t.TempDir(), "no-such-db")
	settings.Codebase.Collection = "object_detection"
	settings.Codebase.EmbeddingModel = "qwen3-embedding:0.6b" // mirrors Python's _fake_settings
	settings.LLM.BaseURL = ""                                 // must never be contacted: the index gate fires first

	a := &Agent{Settings: settings}
	out := a.searchCodebaseTool(t.Context(), map[string]any{
		"query": "how are jobs queued",
		"limit": float64(3), // the JSON wire path yields float64, like decodeToolArgs
	})

	// The exact shape-1 error string (model in SINGLE QUOTES), wrapped in the
	// compact envelope. Same construction as TestSearchCodebaseReportsAMissingIndex.
	wantErr := "Codebase index not found at " + settings.Codebase.DBDir +
		". Build it with the mcp-server-for-code-vector-ingestion tools: " +
		"annotate_apply(repo) then ingest_repository(repo) " +
		"(needs Ollama with the model 'qwen3-embedding:0.6b')."
	want := fmt.Sprintf(`{"ok": false, "error": %s}`, jsonQuoteASCII(wantErr))
	if out != want {
		t.Fatalf("envelope drift:\n got: %s\nwant: %s", out, want)
	}

	// Mirror the Python test's own assertions: the payload parses, ok is False,
	// and the error names the ingestion server.
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("tool output must be valid JSON for the agent: %v", err)
	}
	if payload["ok"] != false {
		t.Errorf("payload[ok] = %v, want false", payload["ok"])
	}
	if !strings.Contains(payload["error"].(string), "mcp-server-for-code-vector-ingestion") {
		t.Errorf("payload[error] = %v, want it to name mcp-server-for-code-vector-ingestion", payload["error"])
	}
}

// jsonQuoteASCII renders s as a JSON string the way json.dumps would with
// ensure_ascii=True — the only quoting dumpsCompact applies to error strings.
func jsonQuoteASCII(s string) string {
	return dumpsCompact(s, true)
}

// s_cb_search — the model asking for search_codebase, arguments split across
// deltas exactly like the wiki search fixture (python3-generated).
const s_cb_search = `data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"role": "assistant", "content": null}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "id": "call_cb1", "type": "function", "function": {"name": "search_codebase", "arguments": ""}}]}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": "{\"query\": \"how are jobs que"}}]}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": "ued\", \"limit\": 2}"}}]}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}]}

data: [DONE]`

// cbSuccessEnvelope — the EXACT bytes the turn-2 tool message must carry:
// json.dumps({"ok": true, "results": rows}, ensure_ascii=False, indent=2),
// rows in Python key order {source, chunk_index, start_index, snippet}.
const cbSuccessEnvelope = `{
  "ok": true,
  "results": [
    {
      "source": "object-detection/worker.py",
      "chunk_index": 0,
      "start_index": 0,
      "snippet": "def top_function(x):"
    },
    {
      "source": "object-detection/worker.py",
      "chunk_index": 1,
      "start_index": 7,
      "snippet": "def helper():"
    }
  ]
}`

// TestEngineSearchCodebaseTwoStepTurn drives the full ReAct loop against the
// scripted LLM: evaluator → search_codebase tool call (args split across
// deltas) → final answer. It pins the event sequence, the embeddings wire,
// and the turn-2 wire: the assistant tool-call echo and the byte-exact tool
// output the model reads.
func TestEngineSearchCodebaseTwoStepTurn(t *testing.T) {
	s := newScriptedLLM(t)
	s.queue("json", e)          // evaluator: model_schema("English language")
	s.queue("sse", s_cb_search) // model asks for search_codebase (args split across deltas)
	s.queue("sse", s_text2)     // final answer

	a := newEngineAgent(t, s)

	// Codebase world: a flat index with two chunks whose vectors make the
	// ranking hand-computable. The query double returns [1,0,0]: chunk 0 is
	// aligned (cos 1), chunk 1 orthogonal (0) — limit 2 keeps both, in order.
	dbDir := filepath.Join(t.TempDir(), "db")
	dir := filepath.Join(dbDir, "object_detection")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir db: %v", err)
	}
	chunks := []codebaseChunk{
		{Source: strPtr("object-detection/worker.py"), ChunkIndex: intPtr(0), StartIndex: intPtr(0), Snippet: "def top_function(x):"},
		{Source: strPtr("object-detection/worker.py"), ChunkIndex: intPtr(1), StartIndex: intPtr(7), Snippet: "def helper():"},
	}
	vectors := [][]float32{{1, 0, 0}, {0, 1, 0}}
	raw, err := json.Marshal(map[string]any{
		"format":  "instar.codeindex",
		"chunks":  chunks,
		"vectors": vectors,
	})
	if err != nil {
		t.Fatalf("marshal index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "code_index.json"), raw, 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}

	// The embeddings double: fixed-body newHTTPDouble, same pattern as
	// TestSearchCodebaseRanksByCosineSimilarity. EmbeddingBaseURL stays empty:
	// embedQuery must fall back to settings.LLM.BaseURL.
	embBody := `{"data": [{"embedding": [1, 0, 0]}]}`
	embRec, embURL := newHTTPDouble(t, embBody, 200)

	settings := &Settings{}
	settings.Codebase.DBDir = dbDir
	settings.Codebase.Collection = "object_detection"
	settings.Codebase.EmbeddingModel = "qwen3-embedding:0.6b"
	settings.LLM.BaseURL = embURL + "/v1"
	a.Settings = settings

	ev := runEvents(t, a, "how are jobs queued?")
	// Same chunk rule as the wiki search test: the three argument fragments
	// each carry tool_calls and no text → THREE "search" events.
	checkSeq(t, evSeq(ev), []evTriple{
		{EventStatus, StatusThinking, ""},
		{EventStatus, StatusSearch, ""},
		{EventStatus, StatusSearch, ""},
		{EventStatus, StatusSearch, ""},
		{EventToken, "", "First "},
		{EventToken, "", "World!"},
		{EventDone, "", "First World!"},
	})
	if s.callCount != 3 {
		t.Fatalf("callCount = %d, want exactly 3 (evaluator + two agent turns)", s.callCount)
	}

	// The EMBEDDINGS wire: exactly one POST to <base>/embeddings — the query
	// was embedded even though the loop never touched the wiki search.
	if embRec.hits != 1 || embRec.method != "POST" || embRec.path != "/v1/embeddings" {
		t.Fatalf("embeddings request mismatch: hits=%d method=%s path=%s", embRec.hits, embRec.method, embRec.path)
	}

	// The AGENT wire of turn 2: the assistant tool call echoed verbatim and
	// the EXACT envelope bytes in the tool message.
	c2 := s.wire(t, 2)
	msgs := wireMessages(t, c2)
	if len(msgs) != 4 {
		t.Fatalf("turn-2 messages len = %d, want 4 (system+user+assistant+tool)", len(msgs))
	}
	assist := msgs[2]
	if assist["role"] != "assistant" {
		t.Fatalf("msg[2].role = %v", assist["role"])
	}
	if _, present := assist["content"]; present {
		t.Errorf("a tool-call decision must serialize WITHOUT a content key: %v", assist)
	}
	if got := dig(t, c2, "messages", 2, "tool_calls", 0, "id"); got != "call_cb1" {
		t.Errorf("tool_call id = %v, want call_cb1 (echoed)", got)
	}
	if got := dig(t, c2, "messages", 2, "tool_calls", 0, "function", "name"); got != "search_codebase" {
		t.Errorf("tool_call name = %v", got)
	}
	const wantArgs = `{"query": "how are jobs queued", "limit": 2}`
	if got := dig(t, c2, "messages", 2, "tool_calls", 0, "function", "arguments"); got != wantArgs {
		t.Errorf("reassembled arguments = %v, want %q (delta fragments concatenated)", got, wantArgs)
	}
	tool := msgs[3]
	if tool["role"] != "tool" || tool["tool_call_id"] != "call_cb1" {
		t.Fatalf("tool echo = %v (want role=tool, tool_call_id=call_cb1)", tool)
	}
	if tool["name"] != "search_codebase" {
		t.Errorf("tool name = %v", tool["name"])
	}
	if got := tool["content"]; got != cbSuccessEnvelope {
		t.Fatalf("tool output drift (byte parity vs Python json.dumps):\n got: %v\nwant: %s", got, cbSuccessEnvelope)
	}
}
