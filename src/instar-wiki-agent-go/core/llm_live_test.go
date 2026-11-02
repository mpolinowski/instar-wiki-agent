package core

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// TestLiveSmokeAgainstRealOllama proves the client against the REAL local
// endpoint (the parity doubles are fast but not the wire). Skips cleanly
// when Ollama is not running — same policy as TestPythonParity with the venv.
func TestLiveSmokeAgainstRealOllama(t *testing.T) {
	base := DefaultBaseURL
	probe, err := http.Get(base + "/models")
	if err != nil {
		t.Skipf("Ollama not reachable at %s — live smoke skipped: %v", base, err)
	}
	if probe.StatusCode >= 300 {
		probe.Body.Close()
		t.Skipf("Ollama at %s returned HTTP %d — skipped", base, probe.StatusCode)
	}
	probe.Body.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	c := NewLlmClient(base, DefaultAPIKey)

	// 1. Non-streaming (the evaluator shape): must answer without tools.
	msg, err := c.Complete(ctx,
		[]Message{SystemMessage("Reply with exactly the word: pong"), UserMessage("ping")},
		LlmOptions{Temperature: floatPtr(0.0)})
	if err != nil {
		t.Fatalf("live Complete: %v", err)
	}
	if msg.Text() == "" {
		t.Fatalf("live Complete returned no text at all")
	}
	t.Logf("live Complete: %q", msg.Text())

	// 2. Streaming (the agent shape): must deliver at least one text chunk.
	got := 0
	err = c.Stream(ctx,
		[]Message{SystemMessage("Reply with exactly: one two three"), UserMessage("count")},
		LlmOptions{Temperature: floatPtr(0.6), TopP: floatPtr(0.95)},
		func(ch StreamChunk) {
			got += len(ch.DeltaText)
		})
	if err != nil {
		t.Fatalf("live Stream: %v", err)
	}
	if got == 0 {
		t.Fatalf("live Stream delivered no text (chunks seen = 0 bytes)")
	}
	t.Logf("live Stream: %d text bytes", got)
}
