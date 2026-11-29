package core

// Step 4, the resume path (Resume + the gate around it). Mirrors the
// actor cluster of tests/test_camera.py (L519+): each test parks a fresh
// plan under a distinct 12-hex id and pins, at once, the EVENT SEQUENCE
// (frozen UI protocol with the "executing"/"rejecting" cues), the CAMERA
// TRAFFIC (exactly one ExecutePlan write cycle on approve-and-fresh;
// ZERO requests on reject, expiry or a missing id), the LLM WIRE (the
// ground-truth message is a user message on the approve path and NEVER
// appears on any other path) and single-consumption (any outcome, the
// store is empty for that id afterwards; a not-found decision clears the
// WHOLE store — the documented Go/Rust divergence from Python's
// approval_node, which re-narrates instead).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// parking fixtures ----------------------------------------------------------------

// resumeID — 12-hex ids, byte-identical in shape to NewPlanID()'s output
// (uuid4().hex[:12]). Distinct per test: the store is package-global and
// a collision would silently consume another test's plan.
const (
	resumeIDApprove   = "0a10000000a1"
	resumeIDReject    = "0a10000000b2"
	resumeIDExpired   = "0a10000000c3"
	resumeIDFailed    = "0a10000000d4"
	resumeIDNotFound  = "0a10000000e5"
	resumeIDConsumed  = "0a10000000f6"
	resumeIDStrandedA = "0a10000001a7"
	resumeIDStrandedB = "0a10000001b8"
	resumeIDInBudget  = "0a10000001c9"
	resumeIDInvalid   = "0a10000001d0"
)

// area1EnablePlan — the EXACT approved change the Python actor tests use
// (test_camera.py::_valid_plan, key rendered as the string the wire carries).
func area1EnablePlan() []any {
	return []any{map[string]any{
		"command_id": "mdattr", "key": "1",
		"params": map[string]any{"enable": "1"},
	}}
}

var area1EnablePlanJSON = json.RawMessage(`[{"command_id":"mdattr","key":"1","params":{"enable":"1"}}]`)

// parkedSeed — a minimal-but-realistic parked transcript: the system prompt,
// the user ask, the model's answer. Resume must continue from EXACTLY this
// (reject/expiry) or this + one ground-truth user message (approve-fresh).
func parkedSeed() []Message {
	return []Message{
		SystemMessage("You are a camera configuration assistant."),
		UserMessage("Enable motion-detection area 1."),
		AssistantMessage("I propose enabling area 1."),
	}
}

// parkUnder parks one plan under id (CreatedAt explicit — expiry tests age
// it back by hand) and registers the store cleanup.
func parkUnder(t *testing.T, id string, createdAt float64) {
	t.Helper()
	changes, err := ValidateChanges(area1EnablePlan())
	if err != nil {
		t.Fatalf("test fixture plan must validate: %v", err)
	}
	ParkPlan(PendingPlan{
		PlanID:      id,
		Changes:     changes,
		ChangesJSON: area1EnablePlanJSON,
		CreatedAt:   createdAt,
		Messages:    parkedSeed(),
		Pair:        "EN",
	})
	t.Cleanup(ClearPlans)
}

func nowFloat() float64 {
	n := time.Now()
	return float64(n.Unix()) + float64(n.Nanosecond())/1e9
}

// lastWireMessage — the model's last seen message of LLM call i (the ground
// truth, on approve-and-fresh).
func lastWireMessage(t *testing.T, s *scriptedLLM, i int) map[string]any {
	t.Helper()
	msgs := wireMessages(t, s.wire(t, i))
	if len(msgs) == 0 {
		t.Fatalf("wire call %d carried no messages", i)
	}
	return msgs[len(msgs)-1]
}

// mdattrDevice — a stateful camera fake: the FIRST getmdattr reflects the
// all-disabled state, the read-back shows area-1 enabled; setmdattr is the
// recorded WRITE (refused when rejectWrite). All traffic is HTTP GET on
// /param.cgi (the real device's contract), so the fake branches on the cmd
// query, never the method.
func mdattrDevice(t *testing.T, rejectWrite bool) (*Settings, *int, *string) {
	t.Helper()
	hits := 0
	firstRead := true
	var writeQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/param.cgi" {
			t.Errorf("device path = %q, want /param.cgi", r.URL.Path)
		}
		hits++
		switch r.URL.Query().Get("cmd") {
		case "getmdattr":
			body := allDisabled
			if !firstRead {
				body = area1Enabled
			}
			firstRead = false
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(body))
		case "setmdattr":
			writeQuery = r.URL.RawQuery
			// real newline before response: DeviceRequest's refusal check is
			// anchored at a line start (^response="...";)
			resp := "cmd=\"setmdattr\";\nresponse=\"200\";\n"
			if rejectWrite {
				resp = "cmd=\"setmdattr\";\nresponse=\"301\";\n"
			}
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(resp))
		default:
			t.Errorf("unexpected device command %q", r.URL.Query().Get("cmd"))
		}
	}))
	t.Cleanup(ts.Close)
	return deviceSettings(ts.URL), &hits, &writeQuery
}

// countedDeviceSettings — a configured camera that FAILS LOUDLY if hit at
// all: paths that must stay model- and camera-free are wired to this.
func countedDeviceSettings(t *testing.T) *Settings {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("camera was hit on a path that must stay camera-free")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ts.Close)
	return deviceSettings(ts.URL)
}

// groundTruthOf — the last wire message of call i, split on _finish_actor's
// pinned sentence; the payload must be valid JSON (Python appends
// json.dumps, the Go port dumpsCompact).
func groundTruthOf(t *testing.T, s *scriptedLLM, i int) map[string]any {
	t.Helper()
	last := lastWireMessage(t, s, i)
	if last["role"] != "user" {
		t.Fatalf("ground truth must ride as a user message, got role %v", last["role"])
	}
	content, ok := last["content"].(string)
	if !ok {
		t.Fatalf("ground-truth content must be a string, got %T", last["content"])
	}
	payload, ok := strings.CutPrefix(content, groundTruthPrefix)
	if !ok {
		t.Fatalf("ground truth drifts from _finish_actor's sentence:\n%q", content)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		t.Fatalf("ground truth must be valid JSON:\n%s\n%v", payload, err)
	}
	return result
}

// ---------------------------------------------------------------------------
// approve, fresh plan: the ONLY path that writes to the camera
// ---------------------------------------------------------------------------

// Parity: test_camera.py::test_actor_executes_the_approved_plan_and_consumes_it,
// lifted onto the real wire: exactly one read → one write → one read-back;
// the ground truth (ok=true, mdattr/1 applied, verified) reaches the model
// as a USER message; the store is empty afterwards.
func TestResumeApproveFreshPlanExecutesOnceAndReports(t *testing.T) {
	s := newScriptedLLM(t)
	a := newEngineAgent(t, s)
	sess, hits, writeQuery := mdattrDevice(t, false)
	a.Settings = sess
	s.queue("sse", s_text2)
	parkUnder(t, resumeIDApprove, nowFloat())

	var ev []AgentEvent
	a.Resume(t.Context(), resumeIDApprove, "approve", func(e AgentEvent) { ev = append(ev, e) })

	checkSeq(t, evSeq(ev), []evTriple{
		{EventStatus, StatusExecuting, ""},
		{EventToken, "", "First "},
		{EventToken, "", "World!"},
		{EventDone, "", "First World!"},
	})

	// read → write → read-back, in order, exactly once.
	if *hits != 3 {
		t.Fatalf("camera hits = %d, want exactly 3 (read, write, read-back)", *hits)
	}
	if !strings.HasPrefix(*writeQuery, "cmd=setmdattr&") {
		t.Fatalf("write query must lead with the set cgi:\n%q", *writeQuery)
	}
	if !strings.Contains(*writeQuery, "enable=1") {
		t.Fatalf("the approved override must be in the write:\n%q", *writeQuery)
	}

	// The ground-truth message: the success shape, pinned field by field.
	result := groundTruthOf(t, s, 0)
	if result["ok"] != true {
		t.Fatalf("result.ok = %v, want true: %v", result["ok"], result)
	}
	results, _ := result["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %v, want exactly one entry", result["results"])
	}
	entry, _ := results[0].(map[string]any)
	if entry["command"] != "mdattr/1" || entry["applied"] != true {
		t.Fatalf("results[0] drifts: %v", entry)
	}
	verification, _ := result["verification"].(map[string]any)
	v1, _ := verification["mdattr/1"].(map[string]any)
	if v1 == nil || v1["verified"] != true {
		t.Fatalf("verification must pin mdattr/1 as verified: %v", result["verification"])
	}
	expected, _ := v1["expected"].(map[string]any)
	if expected["enable"] != "1" {
		t.Fatalf("expected.enable drifts: %v", v1["expected"])
	}
	got, _ := v1["got"].(map[string]any)
	if got["enable"] != "1" {
		t.Fatalf("the read-back must show enable=1: %v", v1["got"])
	}
	// executed_at is a wall-clock float: presence + type, never the value.
	if ts, _ := result["executed_at"].(float64); ts <= 0 {
		t.Fatalf("executed_at must be a positive float timestamp: %v", result["executed_at"])
	}

	if _, still := PeekPlan(resumeIDApprove); still {
		t.Fatal("single-consumption violated: the approved plan must be gone after the resume")
	}
}

// single-consumption: whatever the outcome, a second decision on the same
// id finds an empty store: approve consumes it, the follow-up reject is a
// not-found terminal with NO LLM follow-up (the scripted LLM would have
// tripped its out-of-script guard on a second call).
func TestResumeSecondDecisionOnTheSameIDIsNotFound(t *testing.T) {
	s := newScriptedLLM(t)
	a := newEngineAgent(t, s)
	sess, hits, _ := mdattrDevice(t, false)
	a.Settings = sess
	s.queue("sse", s_text2)
	parkUnder(t, resumeIDConsumed, nowFloat())

	var firstEv, secondEv []AgentEvent
	a.Resume(t.Context(), resumeIDConsumed, "approve", func(e AgentEvent) { firstEv = append(firstEv, e) })
	a.Resume(t.Context(), resumeIDConsumed, "reject", func(e AgentEvent) { secondEv = append(secondEv, e) })

	checkSeq(t, evSeq(firstEv), []evTriple{
		{EventStatus, StatusExecuting, ""},
		{EventToken, "", "First "},
		{EventToken, "", "World!"},
		{EventDone, "", "First World!"},
	})
	checkSeq(t, evSeq(secondEv), []evTriple{
		{EventStatus, StatusRejecting, ""},
		{EventError, "", fmt.Sprintf(planNotFoundMessage, resumeIDConsumed)},
	})
	if s.callCount != 1 {
		t.Fatalf("exactly one LLM call (the first resume's narration), got %d", s.callCount)
	}
	if *hits != 3 {
		t.Fatalf("only the first resume may touch the camera (3 hits), got %d", *hits)
	}
	if _, still := PeekPlan(resumeIDConsumed); still {
		t.Fatal("the consumed plan must stay gone")
	}
}

// ---------------------------------------------------------------------------
// reject: the agent RE-NARRATES, the camera is never touched
// ---------------------------------------------------------------------------

// Parity: test_camera.py::test_actor_rejects_plan_reported_no_camera_io.
// The cue is decision-based ("rejecting" BEFORE the LLM turn, byte order),
// the plan is consumed, ZERO camera requests, and the ground-truth message
// must NOT be in the transcript the model sees.
func TestResumeRejectNarratesWithoutCameraIO(t *testing.T) {
	s := newScriptedLLM(t)
	a := newEngineAgent(t, s)
	sess, hits, _ := mdattrDevice(t, false)
	a.Settings = sess
	parkUnder(t, resumeIDReject, nowFloat())
	s.queue("sse", s_text2)

	var ev []AgentEvent
	a.Resume(t.Context(), resumeIDReject, "reject", func(e AgentEvent) { ev = append(ev, e) })

	checkSeq(t, evSeq(ev), []evTriple{
		{EventStatus, StatusRejecting, ""},
		{EventToken, "", "First "},
		{EventToken, "", "World!"},
		{EventDone, "", "First World!"},
	})

	// zero writes AND zero reads: reject consumes the plan and stops there.
	if *hits != 0 {
		t.Fatalf("reject must make zero camera requests, got %d", *hits)
	}
	// EXACTLY the parked transcript — no ground-truth message appended.
	msgs := wireMessages(t, s.wire(t, 0))
	if len(msgs) != len(parkedSeed()) {
		t.Fatalf("reject must send the parked transcript intact (%d messages), got %d",
			len(parkedSeed()), len(msgs))
	}
	for _, m := range msgs {
		if c, _ := m["content"].(string); strings.Contains(c, "ground truth") {
			t.Fatalf("no ground-truth message may ride the reject wire: %q", c)
		}
	}
	if _, still := PeekPlan(resumeIDReject); still {
		t.Fatal("the rejected plan must be consumed (single-consumption)")
	}
}

// ---------------------------------------------------------------------------
// expiry: approve an aged-out plan — the cue fires, the write never does
// ---------------------------------------------------------------------------

// Parity: test_camera.py::test_actor_rejects_an_expired_plan_but_still_reports.
// Cues "executing" (decision-based, before the gate) yet performs ZERO
// camera I/O — the agent re-narrates over the parked transcript.
func TestResumeApproveExpiredPlanNeverWrites(t *testing.T) {
	s := newScriptedLLM(t)
	a := newEngineAgent(t, s)
	sess, hits, _ := mdattrDevice(t, false)
	a.Settings = sess
	s.queue("sse", s_text2)
	parkUnder(t, resumeIDExpired, nowFloat()-float64(DefaultMaxPlanAgeSeconds)-5)

	var ev []AgentEvent
	a.Resume(t.Context(), resumeIDExpired, "approve", func(e AgentEvent) { ev = append(ev, e) })

	checkSeq(t, evSeq(ev), []evTriple{
		{EventStatus, StatusExecuting, ""},
		{EventToken, "", "First "},
		{EventToken, "", "World!"},
		{EventDone, "", "First World!"},
	})

	if *hits != 0 {
		t.Fatalf("an expired plan must be refused BEFORE any camera I/O, got %d requests", *hits)
	}
	// and no ground truth: the write never happened, so there is nothing
	// to report — the parked transcript goes out untouched.
	msgs := wireMessages(t, s.wire(t, 0))
	if len(msgs) != len(parkedSeed()) {
		t.Fatalf("expiry must narrate over the parked transcript (%d messages), got %d",
			len(parkedSeed()), len(msgs))
	}
	if _, still := PeekPlan(resumeIDExpired); still {
		t.Fatal("an expired plan is still consumed by the decision")
	}
}

// boundary sanity: just inside the budget the approve DOES run — strict `>`
// at the limit (parity: Python's `time.time() - created_at > max_age`).
func TestResumeApproveInsideTheBudgetStillExecutes(t *testing.T) {
	s := newScriptedLLM(t)
	a := newEngineAgent(t, s)
	sess, hits, _ := mdattrDevice(t, false)
	a.Settings = sess
	// shrink the budget to 1s so the boundary is reachable in the test.
	a.Settings.MaxPlanAgeSeconds = 1
	parkUnder(t, resumeIDInBudget, nowFloat()-0.9) // strictly inside the 1s budget
	s.queue("sse", s_text2)

	var ev []AgentEvent
	a.Resume(t.Context(), resumeIDInBudget, "approve", func(e AgentEvent) { ev = append(ev, e) })

	if *hits != 3 {
		t.Fatalf("a plan inside its budget must execute (3 camera hits), got %d", *hits)
	}
	if s.callCount != 1 {
		t.Fatalf("the in-budget approve must narrate exactly once, got %d LLM calls", s.callCount)
	}
	if len(ev) == 0 {
		t.Fatal("no events — the resume must have narrated the outcome")
	}
}

// ---------------------------------------------------------------------------
// the write FAILS: the failure is the ground truth, the agent still reports
// ---------------------------------------------------------------------------

// Parity: test_camera.py::test_actor_failed_execution_still_reports_to_agent.
// A write the device refuses (response="301") yields ok=false + the failure
// text in the ground truth; the turn still completes — NO panic, NO silent
// swallow, the plan is consumed.
func TestResumeApproveFailedWriteReportsTheFailure(t *testing.T) {
	s := newScriptedLLM(t)
	a := newEngineAgent(t, s)
	sess, hits, _ := mdattrDevice(t, true) // the SET is refused
	a.Settings = sess
	s.queue("sse", s_text2)
	parkUnder(t, resumeIDFailed, nowFloat())

	var ev []AgentEvent
	a.Resume(t.Context(), resumeIDFailed, "approve", func(e AgentEvent) { ev = append(ev, e) })

	checkSeq(t, evSeq(ev), []evTriple{
		{EventStatus, StatusExecuting, ""},
		{EventToken, "", "First "},
		{EventToken, "", "World!"},
		{EventDone, "", "First World!"},
	})

	// read → (refused) write: the read-back never happens.
	if *hits != 2 {
		t.Fatalf("a failed write must stop the plan after the read, got %d hits", *hits)
	}
	result := groundTruthOf(t, s, 0)
	if result["ok"] != false {
		t.Fatalf("ok = %v, want false: %v", result["ok"], result)
	}
	if _, hasWarning := result["warning"]; !hasWarning {
		t.Fatalf("a failed write must carry the pinned warning: %v", result)
	}
	results, _ := result["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %v, want one entry for the failed change", result["results"])
	}
	entry, _ := results[0].(map[string]any)
	if entry["command"] != "mdattr/1" || entry["applied"] != false {
		t.Fatalf("results[0] must pin the failed command: %v", entry)
	}
	if errText, _ := entry["error"].(string); !strings.Contains(errText, "301") {
		t.Fatalf("the device refusal must reach the model verbatim: %v", entry["error"])
	}
	if _, still := PeekPlan(resumeIDFailed); still {
		t.Fatal("a failed execution is still a consumption (no retry loop)")
	}
}

// ---------------------------------------------------------------------------
// not-found: a decision against an id nothing is parked under
// ---------------------------------------------------------------------------

// Go/Rust divergence (documented in resume.go): Python's approval_node
// would state "rejected" and route back to the agent for a re-narration;
// here the id is GONE — terminal error, no LLM call, no camera I/O.
func TestResumeNotFoundIsTerminalWithoutLLMCameraOrNarration(t *testing.T) {
	s := newScriptedLLM(t) // zero queued replies — an LLM call would trip its guard
	a := newEngineAgent(t, s)
	sess, hits, _ := mdattrDevice(t, false)
	a.Settings = sess

	var ev []AgentEvent
	a.Resume(t.Context(), resumeIDNotFound, "approve", func(e AgentEvent) { ev = append(ev, e) })

	checkSeq(t, evSeq(ev), []evTriple{
		{EventStatus, StatusExecuting, ""},
		{EventError, "", fmt.Sprintf(planNotFoundMessage, resumeIDNotFound)},
	})

	if s.callCount != 0 {
		t.Fatalf("a missing plan must not touch the LLM at all, got %d calls", s.callCount)
	}
	if *hits != 0 {
		t.Fatalf("a missing plan must not touch the camera at all, got %d hits", *hits)
	}
}

// a not-found decision must CLEAR THE WHOLE store — a stale plan parked
// under ANOTHER id must not survive a resolved conversation.
func TestResumeNotFoundClearsTheWholeStore(t *testing.T) {
	s := newScriptedLLM(t)
	a := newEngineAgent(t, s)
	a.Settings = countedDeviceSettings(t)
	parkUnder(t, resumeIDStrandedA, nowFloat())
	parkUnder(t, resumeIDStrandedB, nowFloat())

	var ev []AgentEvent
	a.Resume(t.Context(), "ffffffffffff", "approve", func(e AgentEvent) { ev = append(ev, e) })

	if _, hasA := PeekPlan(resumeIDStrandedA); hasA {
		t.Fatal("a not-found decision must clear the whole store (A survived)")
	}
	if _, hasB := PeekPlan(resumeIDStrandedB); hasB {
		t.Fatal("a not-found decision must clear the whole store (B survived)")
	}
	if len(ev) != 2 || ev[1].Kind != EventError {
		t.Fatalf("terminal error must be the LAST event, got %+v", ev)
	}
	if s.callCount != 0 {
		t.Fatalf("a store-wide clear must not narrate, got %d LLM calls", s.callCount)
	}
}

// ---------------------------------------------------------------------------
// the gate itself: an invalid decision is a hard stop, plan untouched
// ---------------------------------------------------------------------------

// Parity: resume_query L1040 — the exact error, and NOTHING ELSE (no status
// cue, no LLM stream, plan left parked for a valid decision later).
func TestResumeInvalidDecisionIsATerminalStopThatKeepsThePlan(t *testing.T) {
	s := newScriptedLLM(t)
	a := newEngineAgent(t, s)
	sess, hits, _ := mdattrDevice(t, false)
	a.Settings = sess
	parkUnder(t, resumeIDInvalid, nowFloat())

	var ev []AgentEvent
	a.Resume(t.Context(), resumeIDInvalid, "approve and reject at once", func(e AgentEvent) { ev = append(ev, e) })

	if len(ev) != 1 {
		t.Fatalf("an invalid decision must emit exactly one (terminal) event, got %d", len(ev))
	}
	if ev[0].Kind != EventError || ev[0].Text != "decision must be 'approve' or 'reject'" {
		t.Fatalf("invalid-decision drift:\n got: %+v\nwant kind=error / the pinned text", ev[0])
	}
	if !ev[0].IsTerminal() {
		t.Fatal("the invalid-decision error is terminal", ev[0])
	}
	// the plan is still parked — a valid decision may still resume.
	if _, still := PeekPlan(resumeIDInvalid); !still {
		t.Fatal("an invalid decision must NOT consume the parked plan")
	}
	if *hits != 0 || s.callCount != 0 {
		t.Fatalf("an invalid decision must touch neither camera (%d hits) nor LLM (%d calls)", *hits, s.callCount)
	}
}
