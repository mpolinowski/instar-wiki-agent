// Command codebase_ab is the Phase 9 (Step 2) A/B driver: it runs the SAME
// question the Python and Rust halves run —
//
//	"how are object detection events queued and processed by the worker"
//
// — through the Go codebase RAG layer and ONE full agent turn, printing a
// machine-diffable transcript in the same block form as the other two halves:
//
//	GO_TOPK: source#chunk, ...          (stage 1, order matters)
//	GO_TOP: source#chunk
//	GO_TOPFN_BEGIN (N bytes) ... GO_TOPFN_END   (stage 2, whole block)
//	GO_TURN_STATUS_CUES: a -> b -> ...
//	GO_TURN_FINAL: <answer>
//	LIVE_AB_OK
//
// tests/run_codebase_ab_go.sh captures this and diffs the deterministic
// blocks against the Python half to prove parity. The deterministic layer is
// what must be byte-equal; the agent turn is recorded but not diffed (the
// model is nondeterministic).
//
// Config comes from a FRESH core.LoadSettings() (same as cmd/ab_parity):
// LLM_BASE_URL / LLM_API_KEY / LLM_MODEL and the CODE_* codebase knobs are
// read from the repo .env, so a broken .env fails with Python's verbatim
// get_settings() message and a non-zero exit. The embedding endpoint must be
// live (localhost:11434 serving qwen3-embedding:0.6b by default).
//
// Usage:
//
//	codebase_ab ["<question>"]   # defaults to the pinned A/B query
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"instar-wiki-agent-go/core"
)

// The A/B question — must match tests/live_codebase_ab.py (PY) and
// examples/live_codebase_ab.rs (RS) EXACTLY. An argv override exists only so
// the runner script can prove the three halves agree by construction.
const defaultQuery = "how are object detection events queued and processed by the worker"

func main() {
	query := defaultQuery
	if len(os.Args) > 1 && strings.TrimSpace(os.Args[1]) != "" {
		query = os.Args[1]
	}

	// Fresh Settings per run, same contract as cmd/ab_parity: a broken .env
	// fails with Python's verbatim message; never a silent default.
	s, err := core.LoadSettings()
	if err != nil {
		var ce *core.ConfigError
		if errors.As(err, &ce) {
			err = errors.New(ce.Message)
		}
		fmt.Fprintf(os.Stderr, "codebase_ab: %v\n", err)
		os.Exit(1)
	}

	// ── deterministic tool layer: the rigorously comparable part ───────────
	ctx := context.Background()
	rows, err := core.SearchCodebase(ctx, s, query, 5)
	if err != nil {
		fmt.Fprintf(os.Stderr, "codebase_ab: search_codebase failed: %v\n", err)
		os.Exit(1)
	}
	if len(rows) == 0 {
		fmt.Fprintln(os.Stderr, "codebase_ab: search returned no hits (empty index?)")
		os.Exit(1)
	}

	topk := make([]string, 0, len(rows))
	for _, r := range rows {
		topk = append(topk, fmt.Sprintf("%s#%d", r.Source, r.ChunkIndex))
	}
	fmt.Printf("GO_TOPK: %s\n", strings.Join(topk, ", "))
	fmt.Printf("GO_TOP: %s#%d\n", rows[0].Source, rows[0].ChunkIndex)

	topFn, err := core.GetCodeContext(s, rows[0].Source, rows[0].ChunkIndex)
	if err != nil {
		fmt.Fprintf(os.Stderr, "codebase_ab: get_code_context failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("GO_TOPFN_BEGIN (%d bytes)\n", len(topFn))
	// Println, not Print: Python's `print(top_fn)` appends the trailing
	// newline, and the block extractor keys on GO_TOPFN_END being its own line.
	fmt.Println(topFn)
	fmt.Println("GO_TOPFN_END")

	// ── one full end-to-end turn, for the record (nondeterministic) ───────
	agent := core.NewAgent(core.NewLlmClientWithModel(s.LLM.BaseURL, s.LLM.APIKey, s.LLM.Model))
	agent.Settings = s

	var cues []string
	final := ""
	terminal := ""
	emitFn := func(e core.AgentEvent) {
		switch e.Kind {
		case core.EventStatus:
			cues = append(cues, e.Code)
		case core.EventToken:
			// tokens fold into the done payload; recorded via final only
		case core.EventDone:
			final = e.Text
			terminal = e.Kind
		case core.EventError:
			fmt.Printf("GO_TURN_ERROR: %s\n", e.Text)
			terminal = e.Kind
		case core.EventApproval:
			// cannot happen: the pinned question's path has no camera tool
			fmt.Fprintf(os.Stderr, "codebase_ab: unexpected approval event\n")
			terminal = e.Kind
		}
	}

	runErr := agent.RunStream(ctx, query, emitFn)
	if runErr != nil && terminal == "" {
		fmt.Fprintf(os.Stderr, "codebase_ab: %v\n", runErr)
		os.Exit(1)
	}

	fmt.Printf("GO_TURN_STATUS_CUES: %s\n", strings.Join(cues, " -> "))
	fmt.Printf("GO_TURN_FINAL: %s\n", final)
	fmt.Println()
	fmt.Println("LIVE_AB_OK")

	if terminal != core.EventDone {
		fmt.Fprintf(os.Stderr, "codebase_ab: terminal event was %q (expected done)\n", terminal)
		os.Exit(1)
	}
}
