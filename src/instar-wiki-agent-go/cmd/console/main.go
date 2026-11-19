// Command console is the Phase 3 exit harness: one REAL Ollama query,
// end-to-end, printing the exact event log the UI would receive.
//
// Usage:
//
//	go run ./cmd/console "How do I configure MQTT?"
//	go run ./cmd/console "Wie richte ich MQTT ein?"
//
// The LLM endpoint / model and the camera come from a FRESH Settings load
// (Phase 8, spec §Step 2) — LLM_BASE_URL / LLM_API_KEY / LLM_MODEL are the
// knobs, exactly as on the Python side. A broken .env fails with Python's
// verbatim get_settings() message; we never fall back to a silent default.
// The wiki search/scrape endpoints stay the production ones — the harness
// exercises the real tool paths.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"instar-wiki-agent-go/core"
)

func main() {
	query := "How do I configure MQTT?"
	if len(os.Args) > 1 {
		query = strings.Join(os.Args[1:], " ")
	}
	// Phase 8 (spec §Step 2): a FRESH Settings per run — the LLM endpoint /
	// model and the camera come from here. A broken .env fails with Python's
	// verbatim get_settings() message; we never fall back to a silent default.
	s, err := core.LoadSettings()
	if err != nil {
		var ce *core.ConfigError
		if errors.As(err, &ce) {
			err = errors.New(ce.Message)
		}
		fmt.Fprintf(os.Stderr, "console: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("query: %q\nllm:   %s (model %s)\n\n", query, s.LLM.BaseURL, s.LLM.Model)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	agent := core.NewAgent(core.NewLlmClientWithModel(s.LLM.BaseURL, s.LLM.APIKey, s.LLM.Model))
	agent.Settings = s
	agent.RunStream(ctx, query, func(e core.AgentEvent) {
		switch e.Kind {
		case core.EventStatus:
			fmt.Printf("status %s\n", e.Code)
		case core.EventToken:
			fmt.Printf("token  %q\n", e.Text)
		case core.EventDone:
			fmt.Printf("done   %q\n", e.Text)
		case core.EventError:
			fmt.Printf("error  %q\n", e.Text)
		default:
			fmt.Printf("%v\n", e)
		}
	})
	fmt.Println("\n=== end of event log ===")
}
