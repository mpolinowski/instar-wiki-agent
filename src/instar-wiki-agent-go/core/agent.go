package core

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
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
	// Settings — per-call runtime settings (Phase 8): nil means "no camera
	// configured", exactly like a Settings with Device.BaseURL == nil. The
	// shell loads a FRESH Settings per call before NewAgent, never at boot.
	Settings *Settings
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
// (parity with _system_prompt):
//
//	BASE + " Always answer in {language}.\n"
//	   + CAMERA_SYSTEM_RULES + "\n"        (the camera rules + allowed-commands list)
//	   + CODEBASE_RULES                    (the codebase RAG tool rules)
//
// No settings are consulted — every segment is static text, so a zero-value
// Agent still assembles the correct prompt. parity_test.go pins this
// byte-exact against the live Python reference.
func (a *Agent) SystemPrompt(language string) string {
	lang := "English"
	if language == LanguageGerman {
		lang = "German"
	}
	return BaseSystemPrompt + " Always answer in " + lang + ".\n" +
		CameraSystemRules + "\n" + CommandReference() + CodebaseRules
}

// investigateDevice — read-only camera inspection (parity:
// agent.py::investigate_device). The device only ever gets a GET of the
// registry's fixed cmd parameter — this tool cannot change a setting.
//
// Byte contract (pinned against the live Python reference):
//   - branch 1 (unknown id) / 2 (no camera) / 3 (read failed):
//     json.dumps defaults — ensure_ascii=TRUE, NOT sliced, key order
//     {"ok", "error"} / {"ok", "error"} / {"ok", "command_id", "error"};
//   - branch 4 (group) / 5 (flat): ensure_ascii=False, sliced to
//     settings.MaxResponseLength CODEPOINTS of the dumped string, key order
//     {"ok", "command_id", "key_field"|"fields", ...};
//   - group keys sorted the way Python sorts them: non-digit keys first
//     (alphabetically), then digit keys ascending as integers — so "2"
//     precedes "10".
//
// Documented deviations (see go_migration_report.md, Step 2):
//   - a missing command_id returns the spec-approved text
//     "Tool call failed: missing 'command_id' argument" instead of
//     Python's pydantic ValidationError body;
//   - group-key sorting checks ASCII digits only; Python's str.isdigit()
//     accepts Unicode digits (e.g. "²") whose int() then raises — here an
//     all-ASCII-digit key that does not parse as int is simply
//     non-numeric, never a failure path.
func (a *Agent) investigateDevice(args map[string]any) string {
	commandID, isString := args["command_id"].(string)
	if !isString {
		return "Tool call failed: missing 'command_id' argument"
	}
	command, known := CommandsByID[commandID]
	if !known {
		return dumpsCompact(jsonObject{
			{key: "ok", val: false},
			{key: "error", val: "Unknown command id. Available: " +
				strings.Join(sortedCommandIDs(), ", ")},
		}, true)
	}
	if a.Settings == nil || !a.Settings.Device.Configured() {
		// Python: `if not settings.device.configured`
		return dumpsCompact(jsonObject{
			{key: "ok", val: false},
			{key: "error", val: NoCameraMessage},
		}, true)
	}
	body, err := ReadCommand(a.Settings, commandID)
	if err != nil {
		// Branch 3: the exception string, verbatim, not truncated.
		return dumpsCompact(jsonObject{
			{key: "ok", val: false},
			{key: "command_id", val: commandID},
			{key: "error", val: err.Error()},
		}, true)
	}
	payload := jsonObject{
		{key: "ok", val: true},
		{key: "command_id", val: commandID},
	}
	if command.Scope == "group" {
		payload = append(payload,
			jsonField{key: "key_field", val: *command.KeyField},
			jsonField{key: "groups", val: sortedInvestigateGroups(body)},
		)
	} else {
		fields := jsonObject{}
		for _, f := range parseFlatOrdered(body) {
			// `cmd`/`response` are protocol lines, not fields of the command.
			if f.key == "cmd" || f.key == "response" {
				continue
			}
			fields = append(fields, f)
		}
		payload = append(payload, jsonField{key: "fields", val: fields})
	}
	// ensure_ascii=False, then slice the dumped string by CODEPOINTS.
	max := DefaultMaxResponseLength
	if a.Settings != nil && a.Settings.MaxResponseLength > 0 {
		max = a.Settings.MaxResponseLength
	}
	dumped := []rune(dumpsCompact(payload, false))
	if len(dumped) > max {
		dumped = dumped[:max]
	}
	return string(dumped)
}

// proposeDeviceChanges — approval-gated planning (parity with Python's
// propose_device_changes, agent.py): validate a PROPOSED plan without
// writing it. Branch order and payloads are byte-exact with the source:
//
//  1. no camera      → {"ok": false, "error": <NoCameraMessage>}
//  2. bad changes_json → {"ok": false, "error": "changes_json is not valid JSON: <CPython text>"}
//  3. validation     → {"ok": false, "error": <validate_changes message, verbatim>}
//  4. success        → {"ok": true, "status": "awaiting_user_approval",
//     "plan": {"plan_id", "changes", "created_at"},
//     "message": "No device changes have been made. ..."}
//
// ensure_ascii=True on the failure branches, False on success — exactly as
// in the Python json.dumps calls. The second return is the validated plan;
// nil on every branch but success, and it is RunStream (the port of
// tool_node) that folds the LAST valid plan of the turn and parks it at the
// terminal — Python's approval_node does the same at the END edge.
func (a *Agent) proposeDeviceChanges(args map[string]any) (string, *PendingPlan) {
	if a.Settings == nil || !a.Settings.Device.Configured() {
		// Python: `if not settings.device.configured`.
		return dumpsCompact(jsonObject{
			{key: "ok", val: false},
			{key: "error", val: NoCameraMessage},
		}, true), nil
	}
	raw, isString := args["changes_json"].(string)
	if !isString {
		// Documented deviation: Python's @tool raises a pydantic body here;
		// the model-facing text follows the investigate_device convention
		// ("Tool call failed: missing 'command_id' argument").
		return "Tool call failed: missing 'changes_json' argument", nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return dumpsCompact(jsonObject{
			{key: "ok", val: false},
			{key: "error", val: "changes_json is not valid JSON: " + pyJSONDecodeError(raw, err)},
		}, true), nil
	}
	changes, err := ValidateChanges(decoded)
	if err != nil {
		return dumpsCompact(jsonObject{
			{key: "ok", val: false},
			{key: "error", val: err.Error()},
		}, true), nil
	}
	planID := NewPlanID()
	createdAt := float64(time.Now().UnixNano()) / 1e9 // parity: time.time()
	// Serialize ONCE and reuse: the same "changes" bytes must reach the
	// model's plan, the parked plan and the approval event (no drift).
	changesBytes := changesJSON(changes)
	out := dumpsCompact(jsonObject{
		{key: "ok", val: true},
		{key: "status", val: "awaiting_user_approval"},
		{key: "plan", val: jsonObject{
			{key: "plan_id", val: planID},
			{key: "changes", val: json.RawMessage(changesBytes)},
			{key: "created_at", val: createdAt},
		}},
		{key: "message", val: "No device changes have been made. The user must review and " +
			"approve this plan before anything is written to the camera."},
	}, false)
	return out, &PendingPlan{
		PlanID:      planID,
		Changes:     changes,
		ChangesJSON: changesBytes,
		CreatedAt:   createdAt,
	}
}

// investigateGroupEntry — one parsed group with its pre-computed
// Python-style sort key: (isDigit, intValue, keyString).
type investigateGroupEntry struct {
	key      string
	numeric  bool
	numericV int64
	fields   jsonObject
}

// sortedInvestigateGroups — parse_group + Python's exact sort:
// non-digit keys first (string order), then digit keys ascending as ints
// (so "2" precedes "10").
func sortedInvestigateGroups(body string) []any {
	entries := []investigateGroupEntry{}
	for _, g := range parseGroupOrdered(body) {
		e := investigateGroupEntry{key: g.key, fields: g.val.(jsonObject)}
		if isAllDigits(g.key) {
			if v, convErr := strconv.ParseInt(g.key, 10, 64); convErr == nil {
				e.numeric, e.numericV = true, v
			}
		}
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].numeric != entries[j].numeric {
			return !entries[i].numeric // non-digit keys first
		}
		if entries[i].numeric && entries[i].numericV != entries[j].numericV {
			return entries[i].numericV < entries[j].numericV
		}
		return entries[i].key < entries[j].key
	})
	groups := make([]any, 0, len(entries))
	for _, e := range entries {
		obj := jsonObject{{key: "key", val: e.key}}
		obj = append(obj, e.fields...) // {"key": k, **fields}
		groups = append(groups, obj)
	}
	return groups
}

// searchCodebaseTool — the agent wrapper around codebase.SearchCodebase
// (parity: agent.py's search_codebase). Branch contract, pinned against the
// live Python reference:
//   - CodebaseError  -> json.dumps defaults (ensure_ascii=TRUE) envelope
//     {"ok": false, "error": ...};
//   - no hits         -> PLAIN STRING "No code sections found for: {query}"
//     (not JSON — Python returns the f-string as-is);
//   - hits            -> json.dumps({"ok": true, "results": hits},
//     ensure_ascii=False, indent=2) via dumpsLikePython (which needs the
//     codebaseSearchEnvelope struct — jsonObject's unexported fields
//     render as {} under Go's encoder).
//
// Anything that is NOT a CodebaseError (e.g. an embedding transport failure)
// propagates to tool_node's catch-all as "Tool call failed: {exc}", exactly
// like Python catching only codebase.CodebaseError here.
//
// Documented deviation: a missing 'query' argument returns the
// spec-approved text "Tool call failed: missing 'query' argument" instead
// of Python's pydantic ValidationError body (same pattern as
// investigateDevice's missing command_id).
// codebaseSearchEnvelope is the model-visible success payload of
// search_codebase: Python's json.dumps({"ok": True, "results": hits},
// ensure_ascii=False, indent=2). It is an EXPORTED struct because
// dumpsLikePython renders through Go's encoding/json, which ignores
// unexported fields — a jsonObject envelope would render as "[{}, {}]".
// Field order (ok, results) and CodebaseRow's tag order reproduce Python's
// dict insertion order.
type codebaseSearchEnvelope struct {
	Ok      bool          `json:"ok"`
	Results []CodebaseRow `json:"results"`
}

func (a *Agent) searchCodebaseTool(ctx context.Context, args map[string]any) string {
	query, isString := args["query"].(string)
	if !isString {
		return "Tool call failed: missing 'query' argument"
	}
	limit := 5
	switch v := args["limit"].(type) {
	case float64: // the JSON wire path (decodeToolArgs) always yields float64
		limit = int(v)
	case int: // defensive: in-Go callers may build arg maps with int literals
		limit = v
	}
	if a.Settings == nil {
		// Defensive only: production always binds Settings (app.go,
		// cmd/console, cmd/ab_parity), so this branch is unreachable there.
		return "Tool call failed: codebase tools are unavailable (no settings)"
	}
	hits, err := SearchCodebase(ctx, a.Settings, query, limit)
	if err != nil {
		if codebaseErr, ok := err.(*CodebaseError); ok {
			return dumpsCompact(jsonObject{
				{key: "ok", val: false},
				{key: "error", val: codebaseErr.Error()},
			}, true)
		}
		return "Tool call failed: " + err.Error()
	}
	if len(hits) == 0 {
		return "No code sections found for: " + query
	}
	out, encErr := dumpsLikePython(codebaseSearchEnvelope{Ok: true, Results: hits})
	if encErr != nil {
		return "Tool call failed: " + encErr.Error()
	}
	return out
}

// getCodeContextTool — the agent wrapper around codebase.GetCodeContext
// (parity: agent.py's get_code_context). The success branch returns the
// context text AS-IS (no envelope — Python returns the string verbatim);
// only a CodebaseError becomes the compact {"ok": false, "error": ...}
// envelope (json.dumps defaults). Other errors propagate raw, like Python.
//
// Documented deviation: a missing 'source' argument returns
// "Tool call failed: missing 'source' argument" (the spec-approved
// missing-arg pattern) instead of Python's pydantic ValidationError body.
func (a *Agent) getCodeContextTool(args map[string]any) string {
	source, isString := args["source"].(string)
	if !isString {
		return "Tool call failed: missing 'source' argument"
	}
	chunkIndex := 0
	switch v := args["chunk_index"].(type) {
	case float64: // the JSON wire path (decodeToolArgs) always yields float64
		chunkIndex = int(v)
	case int: // defensive: in-Go callers may build arg maps with int literals
		chunkIndex = v
	}
	if a.Settings == nil {
		// Defensive only — see searchCodebaseTool.
		return "Tool call failed: codebase tools are unavailable (no settings)"
	}
	text, err := GetCodeContext(a.Settings, source, chunkIndex)
	if err != nil {
		if codebaseErr, ok := err.(*CodebaseError); ok {
			return dumpsCompact(jsonObject{
				{key: "ok", val: false},
				{key: "error", val: codebaseErr.Error()},
			}, true)
		}
		return "Tool call failed: " + err.Error()
	}
	return text
}

// SearchCodebaseSchema — the model-visible schema, byte-exact with the
// Python @tool search_codebase (converted via langchain_core's
// convert_to_openai_tool, verified in the live .venv).
func SearchCodebaseSchema() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "search_codebase",
			"description": "Search the annotated object-detection source code by meaning (stage 1).\n" +
				"\n" +
				"Takes a natural-language or keyword question about the code and returns\n" +
				"the top matching code sections, each with: source (file path),\n" +
				"chunk_index, and a short snippet. If you need the full implementation,\n" +
				"call get_code_context with the same source + chunk_index (stage 2).",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type": "string",
					},
					"limit": map[string]any{
						"type":    "integer",
						"default": 5,
					},
				},
				"required": []string{"query"},
			},
		},
	}
}

// GetCodeContextSchema — the model-visible schema, byte-exact with the
// Python @tool get_code_context (converted via langchain_core's
// convert_to_openai_tool, verified in the live .venv).
func GetCodeContextSchema() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "get_code_context",
			"description": "Read the FULL code behind one search_codebase result (stage 2).\n" +
				"\n" +
				"Returns the complete function/class enclosing the matched chunk (or a\n" +
				"character window when the chunk is not inside a def), instead of only\n" +
				"the short snippet. Pass back the source + chunk_index exactly as\n" +
				"search_codebase returned them.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type": "string",
					},
					"chunk_index": map[string]any{
						"type":    "integer",
						"default": 0,
					},
				},
				"required": []string{"source"},
			},
		},
	}
}

// InvestigateSchema — the model-visible schema, byte-exact with the
// Python @tool (converted via langchain_core's convert_to_openai_tool,
// verified in the live .venv).
func InvestigateSchema() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "investigate_device",
			"description": "Read the current value of one camera setting (read-only, safe).\n" +
				"\n" +
				"``command_id`` must be one of the command ids listed in the system\n" +
				"prompt. Group-scoped commands (mdattr, coverattr, sdaction, ftpaction,\n" +
				"scheduleex) are returned per group; flat commands return their fields.\n" +
				"This tool can never change a setting.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command_id": map[string]any{
						"type": "string",
					},
				},
				"required": []string{"command_id"},
			},
		},
	}
}

// ProposeSchema — the model-visible schema, byte-exact with the Python
// @tool (docstring verbatim from agent.py's propose_device_changes,
// including the truncated "P...96 chars" scheduleex example; verified with
// langchain_core's convert_to_openai_tool in the live .venv — parity).
// Appended LAST to the tools list, matching Python's _tools_for order.
func ProposeSchema() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "propose_device_changes",
			"description": `Validate a proposed camera configuration plan WITHOUT writing it.

Input: a JSON string of an array of change objects:
  {"command_id": "<id>", "key"?: <area|type|ename>, "params": {field: value}}
- flat commands (e.g. odattr, alarmattr) have no "key".
  e.g. {"command_id": "odattr", "params": {"enable": "1"}}
- group commands must include "key":
  {"command_id": "mdattr", "key": 1, "params": {"enable": "1", "s": "85"}}
  {"command_id": "scheduleex", "key": "planrec", "params": {"week0": "P...96 chars"}}
- each command appears AT MOST ONCE per key in a plan: to change several
  fields of one command, bundle them all into that entry's "params".
  e.g. {"command_id": "alarmattr", "params": {"linkperson": "1", "armed": "1"}}

This tool NEVER writes to the camera. It returns the validated plan and
the program pauses; the user must press "Approve" (or "Reject") before
anything is written to the camera.`,
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"changes_json": map[string]any{
						"type": "string",
					},
				},
				"required": []string{"changes_json"},
			},
		},
	}
}

// isAllDigits — non-empty, every rune '0'..'9'. (Python's str.isdigit()
// is wider; see the divergence note on investigateDevice.)
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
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

	language, _, _, err := a.runEvaluator(ctx, query) // endpoints: runLoop re-derives them from the pair (same binding)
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
	a.runLoop(ctx, pair, []Message{SystemMessage(a.SystemPrompt(language)), UserMessage(query)}, emit)
	return nil
}

// runLoop is the shared ReAct loop over a SEEDED transcript (Step 4:
// RunStream seeds [system, user query] after the evaluator; Resume seeds the
// parked transcript — system prompt and all prior turns included — the
// model never re-decides the language mid-conversation). Pair resolves the
// wiki endpoints (parity: evaluator_node binds them once per language);
// the tool ORDER must match Python's _tools_for for the tools this build
// implements: search, scrape, search_codebase, get_code_context,
// investigate_device, propose_device_changes.
//
// The loop is parity with route_after_agent: tool_calls on the last
// AIMessage ⇒ tool step; otherwise END, where a pending plan takes the
// approval edge (park + "approval" terminal event) and a clean stop yields
// "done" with the FULL answer of THIS call — a resume therefore reports
// only its own continuation text (parity: resume_query starts a fresh
// `full`). No iteration cap; Python has none either.
func (a *Agent) runLoop(ctx context.Context, pair string, seed []Message, emit func(AgentEvent)) {
	wiki := a.EN
	if pair == "DE" {
		wiki = a.DE
	}
	search := NewSearchTool(wiki.API, wiki.Base)
	tools := []map[string]any{
		search.Schema(),
		a.Scrape.Schema(),
		SearchCodebaseSchema(),
		GetCodeContextSchema(),
		InvestigateSchema(),
		ProposeSchema(),
	}
	messages := append([]Message(nil), seed...)

	full := ""
	activePlan := (*PendingPlan)(nil) // tool_node: plan carries across turns, last valid wins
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
			// Pair IS known at this point — surface it so the UI can
			// pair-suffix the error.
			emit(AgentEvent{Kind: EventError, Text: streamErr.Error(), Pair: pair})
			return
		}

		messages = append(messages, turn)
		if !turn.WantsTools() {
			break // route_after_agent → END (the final turn is IN the transcript)
		}

		// tool_node: ONE ToolMessage per call, echoing the tool_call_id
		// (and name) so the model can link results to calls. Tool errors
		// are fed back as text; the loop keeps going.
		for _, call := range turn.ToolCalls {
			// tool_node: the ToolMessage is the model's view (Python folds
			// the plan into graph state separately — invisible to the model
			// beyond the payload text it does see).
			out, plan := a.dispatch(ctx, search, call.Function.Name, call.Function.Arguments)
			if plan != nil {
				activePlan = plan // last VALID propose of the turn wins
			}
			messages = append(messages, ToolMessage(call.Function.Name, call.ID, out))
		}
	}

	// route_after_agent: no tool_calls AND a pending plan ⇒ approval, not
	// END. Park it (with the FINAL transcript — the resume continues from
	// here, system prompt included) and emit the "approval" terminal event
	// (the UI pause) instead of "done".
	if activePlan != nil {
		activePlan.Messages = messages
		activePlan.Pair = pair
		ParkPlan(*activePlan)
		emit(AgentEvent{
			Kind:             EventApproval,
			PlanID:           activePlan.PlanID,
			Changes:          activePlan.ChangesJSON,
			ExpiresInSeconds: a.planExpiresIn(),
			Pair:             pair, // Pair last — events_test.go pins the field order
		})
		return
	}

	emit(AgentEvent{Kind: EventDone, Text: full, Pair: pair})
}

// planExpiresIn — the approval payload's validity window and the resume
// expiry budget, one source (parity: settings.max_plan_age_seconds).
func (a *Agent) planExpiresIn() int {
	if a.Settings != nil && a.Settings.MaxPlanAgeSeconds > 0 {
		return a.Settings.MaxPlanAgeSeconds
	}
	return DefaultMaxPlanAgeSeconds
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
func (a *Agent) dispatch(ctx context.Context, search SearchTool, name, argsRaw string) (string, *PendingPlan) {
	args, err := decodeToolArgs(argsRaw)
	if err != nil {
		return "Tool call failed: " + err.Error(), nil
	}
	switch name {
	case "search_instar_wiki":
		out, runErr := search.Run(args)
		if runErr != nil {
			return "Tool call failed: " + runErr.Error(), nil
		}
		return out, nil
	case "scrape_wiki_page":
		out, runErr := a.Scrape.Run(args)
		if runErr != nil {
			return "Tool call failed: " + runErr.Error(), nil
		}
		return out, nil
	case "search_codebase":
		return a.searchCodebaseTool(ctx, args), nil
	case "get_code_context":
		return a.getCodeContextTool(args), nil
	case "investigate_device":
		// All failure modes are DATA (json payload with ok: false), so
		// there is no error channel here — exactly like Python's tool.
		return a.investigateDevice(args), nil
	case "propose_device_changes":
		// Failure branches are likewise pure data; the success branch
		// additionally yields the validated plan, which RunStream folds
		// (last valid wins) and parks at the terminal approval edge.
		return a.proposeDeviceChanges(args)
	default:
		return "Tool not found: " + name, nil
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
