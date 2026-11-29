package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// PendingPlan — one validated camera plan waiting for the user's decision.
// The port of Python's state["pending_plan"] graph field: in the Python app
// it lives in the graph state (tool_node writes it, approval_node reads it,
// every non-approved branch clears it); here it lives in this one package
// store, because Go's turn is a single RunStream:
//
//   - proposeDeviceChanges RETURNS a validated plan; RunStream folds the
//     LAST valid one of the turn and, at the terminal (the model stopped
//     calling tools), parks it and emits the "approval" event;
//   - Step 4's ResolveApproval is the only consumer: TakePlan removes the
//     plan (single-consumption — an approval may approve exactly the plan
//     it was issued for) and ForgetPlan clears every rejection/expiry path.
type PendingPlan struct {
	PlanID      string
	Changes     []Change
	ChangesJSON json.RawMessage // the exact "plan": {"changes": ...} bytes
	CreatedAt   float64         // parity: time.time()

	// Step 4 — the parked conversation, so resume_query can CONTINUE it
	// without re-running the evaluator: the full transcript exactly as the
	// model saw it at the terminal turn (system prompt included — it stays
	// the first message, never regenerated), and the pair that decided it
	// (the resume search endpoint is derived from this, not the evaluator).
	Messages []Message
	Pair     string
}

var (
	plansMu sync.Mutex
	plans   = map[string]PendingPlan{}
)

// ParkPlan stores a validated plan under its id. Overwrite semantics are
// deliberate: the same rule as Python's tool_node (a later valid propose
// supersedes an earlier one).
func ParkPlan(p PendingPlan) {
	plansMu.Lock()
	defer plansMu.Unlock()
	plans[p.PlanID] = p
}

// PeekPlan reports the parked plan WITHOUT removing it — the approval gate
// inspects before deciding; TakePlan is the only reading that consumes.
func PeekPlan(planID string) (PendingPlan, bool) {
	plansMu.Lock()
	defer plansMu.Unlock()
	p, ok := plans[planID]
	return p, ok
}

// TakePlan removes and returns the parked plan — exactly one decision may
// consume it (Step 4: the Resume gate takes FIRST; approve → ExecutePlan,
// reject/expire → the plan is already gone; the agent re-narrates either
// way. No path puts a consumed plan back).
func TakePlan(planID string) (PendingPlan, bool) {
	plansMu.Lock()
	defer plansMu.Unlock()
	p, ok := plans[planID]
	if ok {
		delete(plans, planID)
	}
	return p, ok
}

// ForgetPlan drops a parked plan by id — the per-slot clear (parity:
// approval_node sets state["pending_plan"] = None on every branch that does
// not execute; a plan taken by TakePlan is already gone, so this covers the
// "clear without deciding" paths).
func ForgetPlan(planID string) {
	plansMu.Lock()
	defer plansMu.Unlock()
	delete(plans, planID)
}

// ClearPlans empties the whole store. The Go/Rust choice for a decision
// against an id nothing is parked under: a resolved id must not strand
// other stale entries, so the miss clears EVERYTHING (Python's single-slot
// state gets exactly this from approval_node's pending_plan=None branches;
// Go's map would not unless we do it explicitly).
func ClearPlans() {
	plansMu.Lock()
	defer plansMu.Unlock()
	plans = map[string]PendingPlan{}
}

// changesJSON renders []Change exactly the way Python plans serialize:
// an array of {"command_id", "key", "params"} objects in plan order,
// "key" ALWAYS present (group commands carry the normalized key string,
// flat commands null) and params in sorted lexicographic field order —
// the shape commands.py's validate_changes returns. Serialized ONCE:
// the same bytes go into the success payload, the parked plan, and the
// approval event (no re-serial drift between the model's answer and what
// the UI approves on later).
func changesJSON(changes []Change) json.RawMessage {
	items := make([]any, len(changes))
	for i, c := range changes {
		params := jsonObject{}
		keys := make([]string, 0, len(c.Params))
		for k := range c.Params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			params = append(params, jsonField{key: k, val: c.Params[k]})
		}
		var keyVal any
		if c.Key != nil {
			keyVal = *c.Key
		}
		items[i] = jsonObject{
			{key: "command_id", val: c.CommandID},
			{key: "key", val: keyVal},
			{key: "params", val: params},
		}
	}
	return json.RawMessage(dumpsCompact(items, false))
}

// pyJSONDecodeError renders a Go json decoding failure in CPython's
// json.JSONDecodeError text — the propose tool interpolates it verbatim into
// "changes_json is not valid JSON: {exc}". Only that prefix is byte-pinned
// (the mirror test asserts `"not valid JSON" in error`; the parity harness
// checks the prefix appears in the Python source). The error text after it
// is engine-specific: Go's and CPython's JSON parsers flag the same
// malformed input at different offsets and with different phrases, so the
// line/column/char here are computed from the input + Go's byte offset using
// CPython's own formula (below) and will usually, but not always, match the
// live Python engine. Documented deviation, not a parity break.
func pyJSONDecodeError(raw string, err error) string {
	var syn *json.SyntaxError
	if !errors.As(err, &syn) {
		return err.Error()
	}
	return fmt.Sprintf("%s: %s", pySyntaxMessage(syn.Error()), pyLineColumnChar(raw, int(syn.Offset)))
}

// pyLineColumnChar reproduces CPython's
// `line {doc.count('\n',0,pos)+1} column {pos-doc.rfind('\n',0,pos)} (char {pos})`
// for a 0-based position `pos` in `s`. CPython's `char` is a code-point
// offset while Go's Offset is byte-based, so multi-byte input shifts char —
// a documented deviation (unreachable for the ASCII garbage this tool actually
// sees, and unpinned).
func pyLineColumnChar(s string, pos int) string {
	if pos > len(s) {
		pos = len(s)
	}
	line := 1 + strings.Count(s[:pos], "\n")
	col := pos - strings.LastIndex(s[:pos], "\n") // rfind→-1 ⇒ col=pos+1 at start
	return fmt.Sprintf("line %d column %d (char %d)", line, col, pos)
}

// pySyntaxMessage maps Go's SyntaxError text to CPython's phrasing for the
// failure classes a model actually trips over. Go names the offending
// character in the message, so the match is a substring, not an exact string.
func pySyntaxMessage(goMsg string) string {
	switch {
	case strings.Contains(goMsg, "after top-level value"):
		return "Extra data"
	case strings.Contains(goMsg, "invalid number"):
		return "Invalid number literal"
	case strings.Contains(goMsg, "invalid character"),
		strings.Contains(goMsg, "unexpected end of JSON input"):
		// bad first char, mid-literal, "looking for value", and truncated
		// input all surface as CPython's "Expecting value". CPython calls a
		// truncated ARRAY "Expecting ',' delimiter"; Go can't tell them
		// apart, so we emit "Expecting value" — documented phrase deviation,
		// position still correct.
		return "Expecting value"
	}
	return goMsg
}
