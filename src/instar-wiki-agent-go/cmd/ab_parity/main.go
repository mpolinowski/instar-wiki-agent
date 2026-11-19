// Command ab_parity is the Phase 6 (step 22) A/B driver: it runs ONE question
// through the real Go engine — real Ollama, real production wiki search — and
// prints the event stream to stdout as one compact JSON object per line, in
// the SAME canonical wire form as the Rust track's `ab_parity` bin
// ({"type":"status","code":"thinking"}, {"type":"token","text":"…"}, …).
//
// tests/ab_parity.go (the harness) consumes that stream and compares it
// side-by-side with the Python `stream_query` output. Emitting the `type/
// code/text` shape (rather than core.AgentEvent's `kind/…`) is deliberate:
// it keeps the harness checker identical on both tracks and the saved
// transcript diffable line-for-line.
//
// Unlike `cmd/console` (a human-readable Phase 3 log), this binary is for the
// harness: stdout is machine-only (JSON lines + nothing else), diagnostics go
// to stderr, and the exit code is a convenience signal — 0 if the terminal
// event was `done`, otherwise 1 (the failing turn is graded on its terminal
// EVENT, exactly like the Python generator; a harness timeout is the
// harness's job, so there is no hard deadline here — a long answer is not a
// timeout).
//
// Usage:
//
//	ab_parity "<question>"
//
// The LLM endpoint / model and the camera come from a FRESH Settings load
// (Phase 8, spec §Step 2) — LoadSettings reads .env then the environment, so
// LLM_BASE_URL / LLM_API_KEY / INSTAR_DEVICE_* are the knobs, exactly as on the
// Python side. A broken .env fails with Python's verbatim get_settings()
// message; we never fall back to a silent default. The wiki search/scrape
// endpoints stay the production ones — the harness exercises the real tool
// paths.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"instar-wiki-agent-go/core"
)

// wireEvent is the canonical on-the-wire event: the `type` discriminator plus
// `code` (a status cue) and/or `text` (token/done/error payload), matching
// the Rust driver and the Python side's normalized form byte-for-byte in shape.
type wireEvent struct {
	Type string `json:"type"`
	Code string `json:"code,omitempty"`
	Text string `json:"text,omitempty"`
}

// emit prints one event as a single JSON line. Marshal escapes (incl. HTML
// chars) freely — the harness parses it back with json.loads, so the visible
// text round-trips exactly.
func emit(e core.AgentEvent) {
	b, err := json.Marshal(wireEvent{Type: e.Kind, Code: e.Code, Text: e.Text})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ab_parity: marshal event: %v\n", err)
		fmt.Fprintf(os.Stdout, "%s\n", `{"type":"error","text":"event marshal failed"}`)
		return
	}
	fmt.Fprintln(os.Stdout, string(b))
}

func main() {
	query := ""
	for _, a := range os.Args[1:] {
		if len(strings.TrimSpace(a)) > 0 {
			query = strings.Join(os.Args[1:], " ")
			break
		}
	}
	if strings.TrimSpace(query) == "" {
		fmt.Fprintln(os.Stderr, `usage: ab_parity "<question>"`)
		os.Exit(2)
	}

	// Phase 8 (spec §Step 2): a FRESH Settings per run — LLM endpoint / model
	// and camera come from here, not from ad-hoc env reads. A broken .env fails
	// with Python's verbatim get_settings() message; we never fall back to a
	// silent default. The harness grades on the TERMINAL event, so a config
	// failure is reported as one (an error event on stdout) + a non-zero exit.
	s, err := core.LoadSettings()
	if err != nil {
		var ce *core.ConfigError
		if errors.As(err, &ce) {
			err = errors.New(ce.Message)
		}
		fmt.Fprintf(os.Stderr, "ab_parity: %v\n", err)
		fmt.Fprintln(os.Stdout, `{"type":"error","text":"config error"}`)
		os.Exit(1)
	}
	agent := core.NewAgent(core.NewLlmClientWithModel(s.LLM.BaseURL, s.LLM.APIKey, s.LLM.Model))
	agent.Settings = s

	terminal := "" // "" | "done" | "error" | "approval"
	emitFn := func(e core.AgentEvent) {
		emit(e)
		switch e.Kind {
		case core.EventDone, core.EventError, core.EventApproval:
			terminal = e.Kind
		}
	}

	// No hard deadline: a long answer is not a timeout (parity with the Rust
	// driver; the harness applies the wall-clock budget).
	runErr := agent.RunStream(context.Background(), query, emitFn)
	if runErr != nil && terminal == "" {
		// Defensive: the engine normally reports failure as the terminal
		// *event* (a nil return); if it ever surfaces as a Go error instead,
		// surface it the same way so the harness still sees a real terminal.
		emitFn(core.ErrorEvent(runErr.Error()))
	}

	if terminal == core.EventDone {
		return
	}
	fmt.Fprintf(os.Stderr, "ab_parity: terminal event was %q (expected done)\n", terminal)
	os.Exit(1)
}
