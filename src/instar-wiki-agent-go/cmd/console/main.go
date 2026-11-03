// Command console is the Phase 3 exit harness: one REAL Ollama query,
// end-to-end, printing the exact event log the UI would receive.
//
// Usage:
//
//	go run ./cmd/console "How do I configure MQTT?"
//	go run ./cmd/console "Wie richte ich MQTT ein?"
//
// WIKI_LLM_BASE / WIKI_LLM_API_KEY override the endpoint (defaults to the
// local Ollama). The wiki search/scrape endpoints stay the production
// ones — the harness exercises the real tool paths.
package main

import (
	"context"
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
	base := firstNonEmpty(os.Getenv("WIKI_LLM_BASE"), core.DefaultBaseURL)
	key := firstNonEmpty(os.Getenv("WIKI_LLM_API_KEY"), core.DefaultAPIKey)

	fmt.Printf("query: %q\nllm:   %s (model %s)\n\n", query, base, core.DefaultModel)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	agent := core.NewAgent(core.NewLlmClient(base, key))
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
