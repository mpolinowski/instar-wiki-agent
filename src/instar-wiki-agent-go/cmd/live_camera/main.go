// Command live_camera is the Step-7 live verification driver: it drives the
// FULL production approval flow against the real camera (INSTAR_DEVICE_URL)
// and proves the write path actually MOVES a value.
//
// The Rust track's lesson applies verbatim: its net-zero live_camera_flow.rs
// "passed" only because the value was already at the target state — a false
// positive. This driver is state-INDEPENDENT: it reads the camera first,
// picks a field that can genuinely move, moves it through the model-driven
// propose → approve gate, verifies the move by reading back, restores the
// original value, then REJECTS a fresh plan and verifies the camera did not
// move. Nothing here assumes any particular current camera state.
//
// Usage (from src/instar-wiki-agent-go, env from the repo .env):
//
//	go run ./cmd/live_camera
//
// Exit codes: 0 = all verified · 1 = settings failed · 2 = no camera ·
// 3 = camera read failed · 4 = approved path did not verify ·
// 5 = state mismatch · 6 = the model proposed no plan.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"instar-wiki-agent-go/core"
)

const (
	exitOK            = 0
	exitSettings      = 1
	exitNoCamera      = 2
	exitReadFailed    = 3
	exitNotVerified   = 4
	exitStateMismatch = 5
	exitNoProposal    = 6
)

func main() {
	// Phase 8 (spec §Step 2): a FRESH Settings per run, exactly like the
	// console harness — a broken .env fails with Python's verbatim message.
	s, err := core.LoadSettings()
	if err != nil {
		var ce *core.ConfigError
		if errors.As(err, &ce) {
			err = errors.New(ce.Message)
		}
		fmt.Fprintf(os.Stderr, "live_camera: %v\n", err)
		os.Exit(exitSettings)
	}
	if !s.Device.Configured() {
		fmt.Fprintln(os.Stderr, "live_camera: no camera configured (set INSTAR_DEVICE_URL)")
		os.Exit(exitNoCamera)
	}

	fmt.Printf("camera: %s\nllm:    %s (model %s)\n", *s.Device.BaseURL, s.LLM.BaseURL, s.LLM.Model)

	// One budget for the whole run: five LLM turns (two propose, three
	// re-narrations). A deadline expiry is a real failure, not papered over.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	agent := core.NewAgent(core.NewLlmClientWithModel(s.LLM.BaseURL, s.LLM.APIKey, s.LLM.Model))
	agent.Settings = s

	// 1. BEFORE — the ground the driver starts from; every later check is
	// relative to this read, never to an assumed state.
	before := mustRead(s)
	fmt.Println("\n=== BEFORE (mdattr) ===")
	fmt.Println(before)

	// 2. APPROVE PATH (model-driven): the model proposes, the gate parks,
	// the driver approves — the exact production flow, end to end.
	area, action, _ := pickMovableArea(before)
	query := fmt.Sprintf("Please turn %s motion detection for area %s on the camera.", action, area)
	fmt.Printf("\n=== APPROVE PATH: query %q ===\n", query)
	proposal := runTurn(ctx, agent, query)
	if proposal == nil {
		fmt.Fprintln(os.Stderr, "live_camera: the model proposed no plan (turn ended done/error, not approval)")
		os.Exit(exitNoProposal)
	}
	entries := parsePlan(proposal.changes)
	fmt.Printf("proposal: planID=%s changes=%s\n", proposal.planID, string(proposal.changes))

	approveLog := newEventLog("approve")
	agent.Resume(ctx, proposal.planID, core.DecisionApprove, approveLog.emit)
	fmt.Printf("[approve] %d token(s) streamed\n", approveLog.tokens)

	// 3. Verify the approved write moved the camera — read-back, not trust.
	afterApprove := mustRead(s)
	fmt.Println("\n=== AFTER APPROVE (mdattr) ===")
	fmt.Println(afterApprove)
	if missing := verifyApproved(afterApprove, entries); len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "live_camera: approved changes not reflected: %s\n", strings.Join(missing, ", "))
		os.Exit(exitNotVerified)
	}
	movements := countMovements(before, entries)
	fmt.Printf("VERIFY: all %d approved change(s) reflected by read-back; %d value(s) moved vs BEFORE\n",
		len(entries), movements)
	if movements == 0 {
		// The exact false-positive scenario the Rust track documented: a
		// plan whose "write" changes nothing. Refuse to call that a pass.
		fmt.Fprintln(os.Stderr, "live_camera: the approved plan was net-zero — nothing moved (the Rust live_camera_flow false positive)")
		os.Exit(exitStateMismatch)
	}

	// 4. REVERT — restore the original state through the same production
	// gate (ValidateChanges → ParkPlan → Resume), so the camera is left
	// exactly as found. The revert plan is driver-built, not model-built;
	// that is the only difference from any other plan.
	revert, notes := buildRevert(before, entries)
	if len(notes) > 0 {
		fmt.Printf("REVERT NOTES: %s\n", strings.Join(notes, "; "))
	}
	if len(revert) > 0 {
		approveHandBuilt(ctx, agent, revert, "revert")
		afterRevert := mustRead(s)
		fmt.Println("\n=== AFTER REVERT (mdattr) ===")
		fmt.Println(afterRevert)
		if d := countDiff(before, afterRevert); d != 0 {
			fmt.Fprintf(os.Stderr, "live_camera: revert did not restore the original state (%d differing lines)\n", d)
			os.Exit(exitStateMismatch)
		}
		fmt.Println("REVERT: original state restored (0 differing lines)")
	} else {
		fmt.Println("REVERT: nothing to restore (no BEFORE value observed for the changed fields)")
	}

	// 5. REJECT PATH — a fresh model-proposed plan, rejected: the camera
	// must not move. The before/after reads are the evidence. The query must
	// request a GENUINE change relative to the current (reverted = original)
	// state, or the model correctly proposes nothing and there is no plan to
	// reject. Reusing the approve-path query guarantees a real change.
	beforeReject := mustRead(s)
	rejectQuery := fmt.Sprintf("Please turn %s motion detection for area %s on the camera.", action, area)
	fmt.Printf("\n=== REJECT PATH: query %q ===\n", rejectQuery)
	proposal2 := runTurn(ctx, agent, rejectQuery)
	if proposal2 == nil {
		fmt.Fprintln(os.Stderr, "live_camera: the model proposed no plan for the reject turn")
		os.Exit(exitNoProposal)
	}
	rejectLog := newEventLog("reject")
	agent.Resume(ctx, proposal2.planID, core.DecisionReject, rejectLog.emit)
	afterReject := mustRead(s)
	fmt.Println("\n=== AFTER REJECT (mdattr) ===")
	fmt.Println(afterReject)
	if d := countDiff(beforeReject, afterReject); d != 0 {
		fmt.Fprintf(os.Stderr, "live_camera: reject changed the camera state (%d differing lines)\n", d)
		os.Exit(exitStateMismatch)
	}
	fmt.Printf("REJECT: camera state unchanged (%d lines identical)\n", len(splitLines(beforeReject)))

	fmt.Println("\nLIVE_CHECK_OK")
	os.Exit(exitOK)
}

// ---------------------------------------------------------------------------
// turn plumbing
// ---------------------------------------------------------------------------

// proposal is what a turn's terminal approval event carries.
type proposal struct {
	planID  string
	changes json.RawMessage // the raw changes array bytes, exactly as parked
}

// runTurn runs one real agent turn and captures the approval event, if the
// turn ended on one. A RunStream error is printed, not fatal here — the
// terminal event kind is the evidence the driver branches on.
func runTurn(ctx context.Context, agent *core.Agent, query string) *proposal {
	log := newEventLog("turn")
	var got *proposal
	err := agent.RunStream(ctx, query, func(e core.AgentEvent) {
		if e.Kind == core.EventApproval {
			got = &proposal{planID: e.PlanID, changes: e.Changes}
		}
		log.emit(e)
	})
	if err != nil {
		fmt.Printf("[turn] RunStream error: %v\n", err)
	}
	fmt.Printf("[turn] %d token(s) streamed\n", log.tokens)
	return got
}

// eventLog prints every non-token event of a turn and counts tokens, so the
// transcript shows the flow (statuses, terminal kind, full final text)
// without drowning in token noise.
type eventLog struct {
	label  string
	tokens int
}

func newEventLog(label string) *eventLog { return &eventLog{label: label} }

func (l *eventLog) emit(e core.AgentEvent) {
	switch e.Kind {
	case core.EventStatus:
		fmt.Printf("[%s] status %s\n", l.label, e.Code)
	case core.EventToken:
		l.tokens++
	case core.EventDone:
		fmt.Printf("[%s] done   %q\n", l.label, e.Text)
	case core.EventError:
		fmt.Printf("[%s] error  %q\n", l.label, e.Text)
	case core.EventApproval:
		fmt.Printf("[%s] approval planID=%s changes=%s expires=%ds\n",
			l.label, e.PlanID, string(e.Changes), e.ExpiresInSeconds)
	default:
		fmt.Printf("[%s] %v\n", l.label, e)
	}
}

// approveHandBuilt parks a driver-built plan and approves it — the same
// production gate (ValidateChanges → ParkPlan → Resume → ExecutePlan), so
// the revert exercises the real write path, not a side channel.
func approveHandBuilt(ctx context.Context, agent *core.Agent, entries []planEntry, label string) {
	raw := rawPlan(entries)
	if _, err := core.ValidateChanges(raw); err != nil {
		fmt.Fprintf(os.Stderr, "live_camera: %s plan failed validation: %v\n", label, err)
		os.Exit(exitNotVerified)
	}
	changesBytes, err := json.Marshal(raw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "live_camera: %s plan serialization failed: %v\n", label, err)
		os.Exit(exitSettings)
	}
	planID := core.NewPlanID()
	core.ParkPlan(core.PendingPlan{
		PlanID:      planID,
		CreatedAt:   float64(time.Now().UnixNano()) / 1e9, // parity: time.time()
		ChangesJSON: changesBytes,
		// A minimal parked transcript: resume re-narrates over it, and the
		// driver cares about the camera state, not the narration.
		Messages: []core.Message{core.UserMessage("Live verification: restore the original camera setting.")},
		Pair:     "EN",
	})
	log := newEventLog(label)
	agent.Resume(ctx, planID, core.DecisionApprove, log.emit)
	fmt.Printf("[%s] %d token(s) streamed\n", label, log.tokens)
}

// ---------------------------------------------------------------------------
// plan shape
// ---------------------------------------------------------------------------

// planEntry is one change of a plan: the target command, its group key
// (nil for flat commands), and the canonical field strings — the same
// shape core.ValidateChanges produces, kept driver-side for verification.
type planEntry struct {
	CommandID string
	Key       *string
	Params    map[string]string
}

// parsePlan reads the raw changes array bytes of an approval event.
func parsePlan(changes json.RawMessage) []planEntry {
	var list []map[string]any
	if err := json.Unmarshal(changes, &list); err != nil {
		fmt.Fprintf(os.Stderr, "live_camera: could not parse the proposed plan: %v\n", err)
		os.Exit(exitNotVerified)
	}
	entries := make([]planEntry, 0, len(list))
	for _, m := range list {
		e := planEntry{Params: map[string]string{}}
		e.CommandID, _ = m["command_id"].(string)
		if k, ok := m["key"].(string); ok {
			key := k
			e.Key = &key
		}
		if params, ok := m["params"].(map[string]any); ok {
			for field, val := range params {
				e.Params[field] = fmt.Sprintf("%v", val)
			}
		}
		entries = append(entries, e)
	}
	return entries
}

// rawPlan renders entries back into the raw wire shape ValidateChanges
// consumes ([]any of maps) — the shape the camera tool and the gate use.
func rawPlan(entries []planEntry) []any {
	out := make([]any, 0, len(entries))
	for _, e := range entries {
		m := map[string]any{"command_id": e.CommandID}
		if e.Key != nil {
			m["key"] = *e.Key
		}
		params := map[string]any{}
		for field, value := range e.Params {
			params[field] = value
		}
		m["params"] = params
		out = append(out, m)
	}
	return out
}

// ---------------------------------------------------------------------------
// camera-state verification
// ---------------------------------------------------------------------------

// pickMovableArea reads the current state and picks a field that can
// GENUINELY move: the first area whose enable is "1" (→ turn off) or,
// failing that, the first whose enable is "0" (→ turn on). This is the
// anti-false-positive guard: the driver moves whatever state it finds,
// never assumes one.
func pickMovableArea(body string) (area, action, targetValue string) {
	enableLine := regexp.MustCompile(`^enable\[(\d+)\]="([^"]*)";$`)
	firstOff, firstOn := "", ""
	for _, l := range splitLines(body) {
		m := enableLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		if m[2] == "1" && firstOff == "" {
			firstOff = m[1]
		}
		if m[2] == "0" && firstOn == "" {
			firstOn = m[1]
		}
	}
	if firstOff != "" {
		return firstOff, "off", "0"
	}
	if firstOn != "" {
		return firstOn, "on", "1"
	}
	return "4", "off", "0" // defensive: the camera always has areas
}

// verifyApproved checks every approved change against a freshly read body:
// each field=value must be echoed by the camera as its own line. Read-back,
// not trust.
func verifyApproved(body string, entries []planEntry) []string {
	var missing []string
	for _, e := range entries {
		for _, field := range sortedKeys(e.Params) {
			line := fieldLine(field, e.Key, e.Params[field])
			if !bodyHasLine(body, line) {
				missing = append(missing, line)
			}
		}
	}
	return missing
}

// countMovements counts the approved fields whose BEFORE value differed
// from the value the plan wrote — the movement proof that separates this
// check from the net-zero false positive.
func countMovements(before string, entries []planEntry) int {
	movements := 0
	for _, e := range entries {
		for _, field := range sortedKeys(e.Params) {
			if bv, ok := beforeValueOf(before, field, e.Key); ok && bv != e.Params[field] {
				movements++
			}
		}
	}
	return movements
}

// buildRevert restores the BEFORE value of every field the approved plan
// touched. A field the camera never reported cannot be restored — it is
// reported as a note, not guessed.
func buildRevert(before string, entries []planEntry) ([]planEntry, []string) {
	var notes []string
	out := make([]planEntry, 0, len(entries))
	for _, e := range entries {
		rev := planEntry{CommandID: e.CommandID, Key: e.Key, Params: map[string]string{}}
		for _, field := range sortedKeys(e.Params) {
			if v, ok := beforeValueOf(before, field, e.Key); ok {
				rev.Params[field] = v
			} else {
				notes = append(notes, fmt.Sprintf("field %s was not present before the write — cannot restore it", field))
			}
		}
		if len(rev.Params) > 0 {
			out = append(out, rev)
		}
	}
	return out, notes
}

// beforeValueOf extracts the value the BEFORE body held for one field:
// group-scoped fields key as field[key]="value"; flat fields as field="value";.
func beforeValueOf(body, field string, key *string) (string, bool) {
	prefix := field
	if key != nil {
		prefix = fmt.Sprintf("%s[%s]", field, *key)
	}
	for _, l := range splitLines(body) {
		if strings.HasPrefix(l, prefix+"=") {
			rest := strings.TrimPrefix(l, prefix+"=")
			rest = strings.TrimSuffix(rest, ";")
			rest = strings.Trim(rest, `"`)
			return rest, true
		}
	}
	return "", false
}

// fieldLine builds the exact line the camera echoes for one field value.
func fieldLine(field string, key *string, value string) string {
	if key == nil {
		return fmt.Sprintf("%s=\"%s\";", field, value)
	}
	return fmt.Sprintf("%s[%s]=\"%s\";", field, *key, value)
}

func bodyHasLine(body, line string) bool {
	for _, l := range splitLines(body) {
		if l == line {
			return true
		}
	}
	return false
}

// splitLines trims each line and drops empties — the camera body is a
// stable `key="value";` per-line format.
func splitLines(body string) []string {
	var out []string
	for _, l := range strings.Split(body, "\n") {
		l = strings.TrimSpace(l)
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// countDiff counts the lines that differ between two camera bodies
// (pairwise, plus any length difference) — the evidence the Rust driver
// printed as DIFFERING_LINES.
func countDiff(before, after string) int {
	b, a := splitLines(before), splitLines(after)
	d := len(b) - len(a)
	if d < 0 {
		d = -d
	}
	for i := 0; i < len(b) && i < len(a); i++ {
		if b[i] != a[i] {
			d++
		}
	}
	return d
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func mustRead(s *core.Settings) string {
	body, err := core.ReadCommand(s, "mdattr")
	if err != nil {
		fmt.Fprintf(os.Stderr, "live_camera: camera read failed: %v\n", err)
		os.Exit(exitReadFailed)
	}
	return body
}