package core

import (
	"encoding/json"
)

// AgentState is one accumulated run (mirror of the Python graph_schema /
// LangGraph shared state): the query, the evaluator's language decision,
// and the message history. The Phase 8 approval fields (pending plan,
// approval status) land in Step 3 with the gate.
type AgentState struct {
	Query    string
	Language string // "German language" | "English language"
	Messages []Message
}

// Agent is the engine: the evaluator plus the ReAct loop over its tools.
// It holds the LLM client and the per-run tool instances; it never imports
// the Wails runtime (design rule 1), so it unit-tests against a scripted
// HTTP server.
type Agent struct {
	LLM    *LlmClient
	Search SearchTool
	Scrape ScrapeTool
}

// NewAgent builds the engine. The search tool is language-bound: its wiki
// endpoints are baked in server-side (§4.4) — the model sees only query
// and limit. The pair that gets baked in comes from the evaluator decision.
func NewAgent(llm *LlmClient, search SearchTool) *Agent {
	return &Agent{LLM: llm, Search: search, Scrape: ScrapeTool{}}
}

// SystemPrompt assembles the run's system prompt for the decided language.
// Phase 1 shape (pre-camera, pre-codebase): BASE + the language line. The
// CAMERA segment lands in Phase 8 Step 2 (with its command reference) and
// the CODEBASE_RULES tail in Phase 9 Step 2 — each with its tools, since
// both segments name tools the loop must be able to dispatch.
// parity_test.go pins the base segment byte-exact against the Python app.
func (a *Agent) SystemPrompt(language string) string {
	lang := "English"
	if language == "German language" {
		lang = "German"
	}
	return BaseSystemPrompt + " Always answer in " + lang + "."
}

// ToolList is the model-visible tool array of the current feature set, in
// the Python order (search first, then scrape; the camera pair in Phase 8,
// the codebase pair in Phase 9 — Python order throughout).
func (a *Agent) ToolList() []any {
	return []any{a.Search.Schema(), a.Scrape.Schema()}
}

// RunStream executes one full turn against the emit callback, producing the
// exact Python event sequence (plan §4.1 / §3.1). The Phase 1 stub emits a
// single terminal error event with a readable reason; the evaluator + loop
// arrive in Phases 2–3.
func (a *Agent) RunStream(query string, emit func(AgentEvent)) error {
	emit(ErrorEvent("not implemented yet: the evaluator + ReAct loop land in Phase 2–3"))
	return nil
}

// Run is the non-streaming wrapper (parity with Python's run_query):
// collects the stream's answer into one string, or returns the failure
// text. Phase 1 stub: same readable not-implemented path as RunStream.
func (a *Agent) Run(query string) (string, error) {
	final, err, ok := collect(a.RunStream, query)
	if !ok {
		return "", err
	}
	return final, nil
}

// collect folds a RunStream into (final answer text, error). Terminal
// events end the fold: done → answer, approval → (Phase 8: the parked plan
// surfaces as an ApprovalPending-style error), error → failure text.
func collect(run func(string, func(AgentEvent)) error, query string) (string, error, bool) {
	var parts []string
	var terminal AgentEvent
	run(query, func(e AgentEvent) {
		switch e.Kind {
		case EventToken:
			parts = append(parts, e.Text)
		case EventDone, EventApproval, EventError:
			if e.Kind == EventDone {
				parts = []string{e.Text}
			}
			terminal = e
		}
	})
	if terminal.Kind == EventDone {
		return stringJoin(parts), nil, true
	}
	if terminal.Kind == EventError {
		return "", ErrorDetail(terminal.Text), true
	}
	// Phase 8: approval is a distinct outcome, not an error.
	if terminal.Kind == EventApproval {
		raw, _ := json.Marshal(terminal)
		return "", &ApprovalPending{raw}, true
	}
	return "", notImplemented("turn finished without a terminal event"), true
}

func stringJoin(parts []string) string {
	out := ""
	for _, p := range parts {
		out += p
	}
	return out
}

// ErrorDetail is the run-level failure (mirrors a Python turn exception).
type ErrorDetail string

func (e ErrorDetail) Error() string { return string(e) }

// ApprovalPending is Run()'s Phase 8 outcome: the turn ended with a camera
// plan awaiting the user's decision (parity with Python's ApprovalPending).
type ApprovalPending struct{ raw json.RawMessage }

func (e *ApprovalPending) Error() string { return "approval pending: " + string(e.raw) }
