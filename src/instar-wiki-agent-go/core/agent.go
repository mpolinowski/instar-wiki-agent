package core

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// wikiPair is one language's baked endpoints (§4.4): the page base for
// building full hit URLs and the Elasticsearch endpoint for searching. The
// pair is DERIVED from the evaluator's language decision — the model never
// picks or sees them (never in a tool argument).
type wikiPair struct {
	Base string
	API  string
}

// Agent is the engine: the language evaluator plus the ReAct loop over the
// two wiki tools. It never imports the Wails runtime (design rule 1), so it
// is fully unit-testable against scripted HTTP servers.
type Agent struct {
	LLM    *LlmClient
	EN     wikiPair
	DE     wikiPair
	Scrape ScrapeTool
}

// NewAgent builds the production engine: both language pairs bound from the
// frozen constants; the per-run pair choice is the evaluator's decision.
func NewAgent(llm *LlmClient) *Agent {
	return &Agent{
		LLM:    llm,
		EN:     wikiPair{Base: WikiBaseEN, API: SearchAPIEN},
		DE:     wikiPair{Base: WikiBaseDE, API: SearchAPIDE},
		Scrape: NewScrapeTool(),
	}
}

// floatPtr — LlmOptions knobs are pointers: nil means omitted from the wire
// body (D9).
func floatPtr(v float64) *float64 { return &v }

// SystemPrompt assembles the turn's system prompt for the decided language
// (parity with _system_prompt): BASE + " Always answer in {language}." + the
// "\n" that precedes the next segment. The CAMERA segment + command
// reference land in Phase 8 and the CODEBASE_RULES tail in Phase 9 — each
// with its tools, so the prompt grows with the feature set, exactly as
// Python's does. parity_test.go pins this prefix byte-exact against the
// live Python _system_prompt.
func (a *Agent) SystemPrompt(language string) string {
	lang := "English"
	if language == LanguageGerman {
		lang = "German"
	}
	return BaseSystemPrompt + " Always answer in " + lang + ".\n"
}

// RunStream executes one full turn, emitting AgentEvents in the exact
// Python stream_query order: one "status thinking" first, then — per agent
// turn — "status search" on tool-decision chunks and "token" events as
// answer text arrives (Python's _iter_answer_events, where a mixed chunk
// counts as TEXT). Terminal event: "done" with the full answer, or "error"
// with the failure text (parity: Python yields ("error", str(exc)) on any
// exception, including an exhausted language evaluator — never silent).
func (a *Agent) RunStream(ctx context.Context, query string, emit func(AgentEvent)) error {
	emit(StatusEvent(StatusThinking))

	language, wikiBase, wikiAPI, err := a.runEvaluator(ctx, query)
	if err != nil {
		// pair is unknowable here — the evaluator that resolves it just
		// failed — so this error event carries no pair (deliberate; the
		// evaluator success path below is the only one that sets it).
		emit(ErrorEvent(err.Error()))
		return nil
	}
	// pair follows the language decision — resolved once per run at the
	// evaluator boundary, never chosen by the LLM.
	pair := "EN"
	if language == LanguageGerman {
		pair = "DE"
	}
	prompt := a.SystemPrompt(language)
	search := NewSearchTool(wikiAPI, wikiBase) // per-run, from the decision (§4.4)
	tools := []map[string]any{search.Schema(), a.Scrape.Schema()}
	messages := []Message{SystemMessage(prompt), UserMessage(query)}

	// The ReAct loop — parity with route_after_agent: tool_calls on the
	// last AIMessage ⇒ back to the tool step; otherwise END. Python has no
	// iteration cap; neither do we.
	full := ""
	for {
		turn, streamErr := a.streamTurn(ctx, messages, tools, func(ch StreamChunk) {
			// The event rule, ported from _iter_answer_events:
			//   tool-decision chunk AND no text  → ("status", "search")
			//   text chunk (incl. mixed)          → ("token", text)
			if ch.DeltaText == "" && len(ch.DeltaCalls) > 0 {
				emit(StatusEvent(StatusSearch))
			} else if ch.DeltaText != "" {
				full += ch.DeltaText
				emit(TokenEvent(ch.DeltaText))
			}
		})
		if streamErr != nil {
			// Pair IS known at this point (the evaluator succeeded, the model
			// stream failed) — surface it so the UI can pair-suffix the error.
			emit(AgentEvent{Kind: EventError, Text: streamErr.Error(), Pair: pair})
			return nil
		}

		if !turn.WantsTools() {
			break // route_after_agent → END
		}

		// tool_node: ONE ToolMessage per call, echoing the tool_call_id
		// (and name) so the model can link results to calls. Tool errors
		// are fed back as text; the loop keeps going.
		messages = append(messages, turn)
		for _, call := range turn.ToolCalls {
			messages = append(messages, ToolMessage(
				call.Function.Name,
				call.ID,
				a.dispatch(search, call.Function.Name, call.Function.Arguments),
			))
		}
	}

	emit(AgentEvent{Kind: EventDone, Text: full, Pair: pair})
	return nil
}

// streamTurn is ONE streamed model call (parity with agent_node's
// bind_tools(...).stream(messages) + _aggregate): text fragments
// concatenate in arrival order; tool_call fragments merge per index and
// the arguments fragments string-concatenate (the wire can split a JSON
// object across deltas — plan §7 risk 3).
func (a *Agent) streamTurn(ctx context.Context, messages []Message, tools []map[string]any, emit func(StreamChunk)) (Message, error) {
	type callAccum struct {
		id   string
		name string
		args string
	}
	var text string
	parts := map[int]*callAccum{}
	var order []int

	streamErr := a.LLM.Stream(ctx, messages, LlmOptions{
		Temperature: floatPtr(Temperature),
		TopP:        floatPtr(TopP),
		Tools:       tools,
	}, func(ch StreamChunk) {
		text += ch.DeltaText
		for _, c := range ch.DeltaCalls {
			p, ok := parts[c.Index]
			if !ok {
				p = &callAccum{}
				parts[c.Index] = p
				order = append(order, c.Index)
			}
			p.id += c.ID
			p.name += c.Name
			p.args += c.ArgumentsFragment
		}
		if emit != nil {
			emit(ch)
		}
	})
	if streamErr != nil {
		return Message{}, streamErr
	}

	m := Message{Role: RoleAssistant}
	if text != "" {
		m.Content = strPtr(text)
	}
	if len(order) > 0 {
		sort.Ints(order)
		for _, i := range order {
			p := parts[i]
			m.ToolCalls = append(m.ToolCalls, ToolCall{
				ID:   p.id,
				Type: "function",
				Function: FunctionCall{
					Name:      p.name,
					Arguments: p.args,
				},
			})
		}
	}
	return m, nil
}

// dispatch is the port of tool_node's per-call handling: decode the raw
// arguments into a map (empty string ⇒ {}, as the LLM client already
// defaults), run the named tool, and produce the EXACT model-visible
// failure text when something is off:
//
//   - "Tool not found: {name}" — unknown name, loop keeps going
//   - "Tool call failed: {exc}" — a tool-level failure handed back to the
//     model instead of crashing the turn
func (a *Agent) dispatch(search SearchTool, name, argsRaw string) string {
	args, err := decodeToolArgs(argsRaw)
	if err != nil {
		return "Tool call failed: " + err.Error()
	}
	switch name {
	case "search_instar_wiki":
		out, runErr := search.Run(args)
		if runErr != nil {
			return "Tool call failed: " + runErr.Error()
		}
		return out
	case "scrape_wiki_page":
		out, runErr := a.Scrape.Run(args)
		if runErr != nil {
			return "Tool call failed: " + runErr.Error()
		}
		return out
	default:
		return "Tool not found: " + name
	}
}

// decodeToolArgs parses one tool call's arguments. Ollama's wire hands the
// arguments as a JSON string; an empty object is the client's documented
// default (Phase 2 parity test).
func decodeToolArgs(raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("invalid tool arguments: %v", err)
	}
	return m, nil
}

// Run is the non-streaming wrapper (parity with Python's run_query): it
// collects the stream's terminal event into an answer string or a failure.
func (a *Agent) Run(ctx context.Context, query string) (string, error) {
	final, runErr, ok := collect(func(query string, emit func(AgentEvent)) error {
		return a.RunStream(ctx, query, emit)
	}, query)
	if !ok {
		return "", runErr
	}
	return final, nil
}

// collect folds a RunStream into (final answer text, error). Terminal
// events end the fold: done → answer, error → failure text, approval →
// (Phase 8) the parked plan.
func collect(run func(string, func(AgentEvent)) error, query string) (string, error, bool) {
	var parts []string
	var terminal AgentEvent
	run(query, func(e AgentEvent) {
		switch e.Kind {
		case EventToken:
			parts = append(parts, e.Text)
		case EventDone, EventApproval, EventError:
			if e.Kind == EventDone {
				// ("done", text) carries the FULL answer (Python joins all
				// tokens) — the token parts were only for progressive UI.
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
