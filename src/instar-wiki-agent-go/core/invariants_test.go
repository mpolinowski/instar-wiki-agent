package core

// Phase 8 Step 6 — the end-to-end invariants the plan calls for
// (go_migration.md §"Step 6"): zero set* before the user decides, exactly
// one merged write after approve, read-back verified, and the camera-unset
// guards. Everything here runs against a scripted LLM and an httptest
// camera double — no live camera, no live provider.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// The scripted LLM replies for the invariant flows, generated from the
// Python reference (tests/test_camera.py fixture bodies) and pasted
// verbatim — never retype these by hand.
//
// Each SSE body streams chunks whose deltas fragment one assistant turn:
// the investigate/propose bodies carry the tool call split across chunks
// (=> one search cue per fragment chunk, three per turn), the answer
// bodies carry plain text tokens (=> one token event per chunk).
// ---------------------------------------------------------------------------

const s_inv_mdattr = `data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"role": "assistant", "content": null}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "id": "call_read", "type": "function", "function": {"name": "investigate_device", "arguments": ""}}]}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": "{\"command_id"}}]}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": "\": \"mdattr\"}"}}]}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}]}

data: [DONE]`

const s_inv_odattr = `data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"role": "assistant", "content": null}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "id": "call_read", "type": "function", "function": {"name": "investigate_device", "arguments": ""}}]}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": "{\"command_id"}}]}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": "\": \"odattr\"}"}}]}}]}

data: {"id": "a7", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}]}

data: [DONE]`

const s_prop_mdattr = `data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"role": "assistant", "content": null}}]}

data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "id": "call_propose", "type": "function", "function": {"name": "propose_device_changes", "arguments": ""}}]}}]}

data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": "{\"changes_json\": \"[{\\\"command_id\\\": \\\"mdattr\\\","}}]}}]}

data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": " \\\"key\\\": 1, \\\"params\\\": {\\\"enable\\\": \\\"1\\\"}}]\"}"}}]}}]}

data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}]}

data: [DONE]`

const s_prop_odattr = `data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"role": "assistant", "content": null}}]}

data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "id": "call_propose", "type": "function", "function": {"name": "propose_device_changes", "arguments": ""}}]}}]}

data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": "{\"changes_json\": \"[{\\\"command_id\\\": \\\"oda"}}]}}]}

data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"arguments": "ttr\\\", \\\"params\\\": {\\\"enable\\\": \\\"1\\\"}}]\"}"}}]}}]}

data: {"id": "a8", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}]}

data: [DONE]`

const s_answer_review = `data: {"id": "a9", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"role": "assistant", "content": "I prepared a pla"}}]}

data: {"id": "a9", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"content": "n. Please review."}, "finish_reason": "stop"}]}

data: [DONE]`

const s_answer_ack = `data: {"id": "a10", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"role": "assistant", "content": "Acknowledged - proceed"}}]}

data: {"id": "a10", "object": "chat.completion.chunk", "created": 1, "model": "qwen3.8:latest", "choices": [{"index": 0, "delta": {"content": "ing per your decision."}, "finish_reason": "stop"}]}

data: [DONE]`

// ---------------------------------------------------------------------------
// fakeDevice — the Python FakeDevice parity double (tests/test_camera.py:
// bodies maps cmd → (before, after); reads 1–2 answer with the before body,
// reads 3+ with the after body; EVERY other cmd (any set*, anything unknown)
// answers exactly `response="200";` — no cmd echo, no trailing newline.
// All calls are recorded so the invariant counts (reads/writes) are real.
// ---------------------------------------------------------------------------

type fakeCall struct {
	Path     string
	RawQuery string // wire-order query string (r.URL.RawQuery) — Params.Encode() would sort
	Params   url.Values
}

type fakeDevice struct {
	t      *testing.T
	server *httptest.Server

	mu     sync.Mutex
	calls  []fakeCall
	counts map[string]int
}

func newFakeDevice(t *testing.T, bodies map[string][2]string) (*fakeDevice, string) {
	t.Helper()
	dev := &fakeDevice{t: t, counts: map[string]int{}}
	dev.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			// The camera CGI is GET-only in the Python reference; anything
			// else is a wiring bug and must not pass silently.
			dev.t.Errorf("fakeDevice got %s, expected GET", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		dev.mu.Lock()
		dev.calls = append(dev.calls, fakeCall{Path: r.URL.Path, RawQuery: r.URL.RawQuery, Params: r.URL.Query()})
		cmd := r.URL.Query().Get("cmd")
		dev.counts[cmd]++
		n := dev.counts[cmd]
		dev.mu.Unlock()

		if pair, known := bodies[cmd]; known {
			// Reads 1–2 answer with the "before" body, reads 3+ with the
			// "after" body — exactly like the Python FakeDevice.
			body := pair[0]
			if n >= 3 {
				body = pair[1]
			}
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, body)
			return
		}
		// Every other cmd (any set*, anything unknown) gets the bare ack.
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, `response="200";`)
	}))
	t.Cleanup(dev.server.Close)
	return dev, dev.server.URL
}

func (d *fakeDevice) callsFor() []fakeCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]fakeCall, len(d.calls))
	copy(out, d.calls)
	return out
}

func (d *fakeDevice) reads() []fakeCall {
	var out []fakeCall
	for _, c := range d.callsFor() {
		if strings.HasPrefix(c.Params.Get("cmd"), "get") {
			out = append(out, c)
		}
	}
	return out
}

func (d *fakeDevice) writes() []fakeCall {
	var out []fakeCall
	for _, c := range d.callsFor() {
		if strings.HasPrefix(c.Params.Get("cmd"), "set") {
			out = append(out, c)
		}
	}
	return out
}

// proposeRunSeq — the exact RunStream event sequence BOTH propose flows emit:
// thinking once, three search cues per tool-call turn (one per streamed
// tool_calls fragment chunk), two answer tokens, and the approval terminal.
// There is NO done event on the propose path — the approval is terminal.
func proposeRunSeq() []evTriple {
	return []evTriple{
		{EventStatus, StatusThinking, ""},
		{EventStatus, StatusSearch, ""},
		{EventStatus, StatusSearch, ""},
		{EventStatus, StatusSearch, ""},
		{EventStatus, StatusSearch, ""},
		{EventStatus, StatusSearch, ""},
		{EventStatus, StatusSearch, ""},
		{EventToken, "", "I prepared a pla"},
		{EventToken, "", "n. Please review."},
		{EventApproval, "", ""},
	}
}

// ackResumeSeq — the Resume events after a decision that re-narrates via the
// s_answer_ack body: the decision cue first, then the two streamed tokens,
// then done carrying the FULL accumulated text. No thinking event: the
// resume path never re-decides the language, so it never re-emits one.
func ackResumeSeq(cue string) []evTriple {
	return []evTriple{
		{EventStatus, cue, ""},
		{EventToken, "", "Acknowledged - proceed"},
		{EventToken, "", "ing per your decision."},
		{EventDone, "", "Acknowledged - proceeding per your decision."},
	}
}

// ---------------------------------------------------------------------------
// The full group-command approve flow: RunStream proposes, parks, emits
// approval (no done); Resume(approve) executes EXACTLY ONE merged write,
// verifies the read-back, and finishes with done. Zero writes happen before
// the user decides.
// ---------------------------------------------------------------------------

func TestInvariantFullMdattrApproveFlow(t *testing.T) {
	t.Cleanup(ClearPlans)

	dev, fakeURL := newFakeDevice(t, map[string][2]string{
		"getmdattr": {allDisabled, area1Enabled},
	})

	s := newScriptedLLM(t)
	s.queue("json", e)              // 0: evaluator
	s.queue("sse", s_inv_mdattr)    // 1: investigate_device turn
	s.queue("sse", s_prop_mdattr)   // 2: propose_device_changes turn
	s.queue("sse", s_answer_review) // 3: the pre-approval answer
	s.queue("sse", s_answer_ack)    // 4: the post-Resume ack

	a := newEngineAgent(t, s)
	a.Settings = deviceSettings(fakeURL)

	ev := runEvents(t, a, "Enable motion-detection area 1.")
	checkSeq(t, evSeq(ev), proposeRunSeq())

	// INVARIANT: zero writes before the user decides — the camera is read
	// exactly once (the investigate tool call) and never written.
	if got := len(dev.writes()); got != 0 {
		t.Errorf("writes before decision = %d, want 0", got)
	}
	if got := len(dev.reads()); got != 1 {
		t.Errorf("reads before decision = %d, want 1 (investigate only)", got)
	}

	// The approval terminal carries the parked plan's identity.
	approval := ev[len(ev)-1]
	planID := approval.PlanID
	if len(planID) != 12 {
		t.Errorf("approval PlanID = %q, want a 12-hex id", planID)
	}
	const wantChanges = `[{"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}]`
	if string(approval.Changes) != wantChanges {
		t.Errorf("approval Changes = %s, want %s", approval.Changes, wantChanges)
	}
	if approval.ExpiresInSeconds != DefaultMaxPlanAgeSeconds {
		t.Errorf("approval ExpiresInSeconds = %d, want %d", approval.ExpiresInSeconds, DefaultMaxPlanAgeSeconds)
	}
	if approval.Pair != "EN" {
		t.Errorf("approval Pair = %q, want EN", approval.Pair)
	}

	// Resume(approve): executing cue, the ack tokens, done with the full
	// accumulated text.
	var resumeEv []AgentEvent
	a.Resume(t.Context(), planID, DecisionApprove, func(e AgentEvent) { resumeEv = append(resumeEv, e) })
	checkSeq(t, evSeq(resumeEv), ackResumeSeq(StatusExecuting))

	// INVARIANT: exactly ONE merged write after approval, wire order with cmd
	// leading; three reads total (investigate + phase-1 + read-back).
	writes := dev.writes()
	if len(writes) != 1 {
		t.Fatalf("writes after approval = %d, want exactly 1", len(writes))
	}
	const wantWriteQuery = "cmd=setmdattr&area=1&enable=1&rect=1&s=80&x=0&y=0&w=960&h=1080&polyX=0%2C960%2C960%2C0&polyY=0%2C0%2C1080%2C1080&name="
	if writes[0].Path != "/param.cgi" || writes[0].RawQuery != wantWriteQuery {
		t.Errorf("merged write = %s?%s, want /param.cgi?%s", writes[0].Path, writes[0].RawQuery, wantWriteQuery)
	}
	if got := len(dev.reads()); got != 3 {
		t.Errorf("reads after approval = %d, want 3 (investigate + phase-1 + read-back)", got)
	}

	// Read-back verification: verified true under the "mdattr/1" label.
	gt := groundTruthOf(t, s, 4)
	if gt["ok"] != true {
		t.Errorf("ground-truth ok = %v, want true", gt["ok"])
	}
	verification, ok := gt["verification"].(map[string]any)
	if !ok {
		t.Fatalf("verification must be a JSON object, got %T", gt["verification"])
	}
	entry, ok := verification["mdattr/1"].(map[string]any)
	if !ok {
		t.Fatalf("verification must carry the mdattr/1 key, got %v", verification)
	}
	if entry["verified"] != true {
		t.Errorf("mdattr/1 verified = %v, want true", entry["verified"])
	}
	wantOverride := map[string]any{"enable": "1"}
	if !reflect.DeepEqual(entry["expected"], wantOverride) {
		t.Errorf("mdattr/1 expected = %v, want %v", entry["expected"], wantOverride)
	}
	if !reflect.DeepEqual(entry["got"], wantOverride) {
		t.Errorf("mdattr/1 got = %v, want %v", entry["got"], wantOverride)
	}
	if _, present := gt["executed_at"]; !present {
		t.Error("a verified execution must carry executed_at")
	}
	if _, present := gt["warning"]; present {
		t.Errorf("a verified execution must not carry a warning, got %v", gt["warning"])
	}

	// The plan is consumed by the decision; the scripted LLM was called
	// exactly five times (evaluator + investigate + propose + review + ack).
	if _, ok := PeekPlan(planID); ok {
		t.Error("the approved plan must be consumed by TakePlan")
	}
	if s.callCount != 5 {
		t.Errorf("LLM calls = %d, want exactly 5", s.callCount)
	}
}

// ---------------------------------------------------------------------------
// The reject flow: the decision cue leads, the ack re-narration follows, and
// NOTHING is ever written — the camera sees only the pre-decision investigate
// read, and no ground-truth message is appended to the transcript.
// ---------------------------------------------------------------------------

func TestInvariantMdattrRejectFlowNeverWrites(t *testing.T) {
	t.Cleanup(ClearPlans)

	dev, fakeURL := newFakeDevice(t, map[string][2]string{
		"getmdattr": {allDisabled, area1Enabled},
	})

	s := newScriptedLLM(t)
	s.queue("json", e)
	s.queue("sse", s_inv_mdattr)
	s.queue("sse", s_prop_mdattr)
	s.queue("sse", s_answer_review)
	s.queue("sse", s_answer_ack)

	a := newEngineAgent(t, s)
	a.Settings = deviceSettings(fakeURL)

	ev := runEvents(t, a, "Enable motion-detection area 1.")
	checkSeq(t, evSeq(ev), proposeRunSeq())
	if got := len(dev.writes()); got != 0 {
		t.Errorf("writes before decision = %d, want 0", got)
	}

	var resumeEv []AgentEvent
	a.Resume(t.Context(), ev[len(ev)-1].PlanID, DecisionReject, func(e AgentEvent) { resumeEv = append(resumeEv, e) })
	checkSeq(t, evSeq(resumeEv), ackResumeSeq(StatusRejecting))

	// INVARIANT: rejection writes nothing and reads nothing beyond the
	// pre-decision investigate read; no ground truth is appended, so the ack
	// turn runs on the parked transcript alone.
	if got := len(dev.writes()); got != 0 {
		t.Errorf("writes after reject = %d, want 0", got)
	}
	if got := len(dev.reads()); got != 1 {
		t.Errorf("reads after reject = %d, want 1 (investigate only)", got)
	}
	if _, ok := PeekPlan(ev[len(ev)-1].PlanID); ok {
		t.Error("the rejected plan must be consumed by TakePlan")
	}
	if s.callCount != 5 {
		t.Errorf("LLM calls = %d, want exactly 5", s.callCount)
	}
}

// ---------------------------------------------------------------------------
// The wrong-plan-id gate: an unknown id yields the executing cue plus a
// terminal error, and the WHOLE plan store is cleared — an unrelated parked
// plan goes with it. Zero LLM calls, zero camera traffic.
// ---------------------------------------------------------------------------

func TestInvariantWrongPlanIdClearsStoreAndNeverCallsLLM(t *testing.T) {
	t.Cleanup(ClearPlans)

	// Park an UNRELATED plan first: a wrong-id decision must clear the whole
	// store, not just the unknown id.
	parkUnder(t, resumeIDNotFound, nowFloat())

	s := newScriptedLLM(t) // empty queue — ANY LLM call is a bug

	a := newEngineAgent(t, s)
	// No Settings on purpose: the wrong-id path must never reach a camera.

	var ev []AgentEvent
	a.Resume(t.Context(), "deadbeefdead", DecisionApprove, func(e AgentEvent) { ev = append(ev, e) })

	checkSeq(t, evSeq(ev), []evTriple{
		{EventStatus, StatusExecuting, ""},
		{EventError, "", fmt.Sprintf(planNotFoundMessage, "deadbeefdead")},
	})

	if _, ok := PeekPlan(resumeIDNotFound); ok {
		t.Error("wrong-plan Resume must clear the whole plan store")
	}
	if _, ok := PeekPlan("deadbeefdead"); ok {
		t.Error("the unknown id must not exist after the wipe")
	}
	if s.callCount != 0 {
		t.Errorf("LLM calls = %d, want 0", s.callCount)
	}
}

// ---------------------------------------------------------------------------
// The flat-command flow: the write is exactly {cmd: setodattr, enable: "1"}
// — no group key, no area param — the Changes bytes carry a NULL key, and
// the read-back verifies under the bare "odattr" label.
// ---------------------------------------------------------------------------

func TestInvariantFlatOdattrApproveFlow(t *testing.T) {
	t.Cleanup(ClearPlans)

	dev, fakeURL := newFakeDevice(t, map[string][2]string{
		"getodattr": {odDisabled, odEnabled},
	})

	s := newScriptedLLM(t)
	s.queue("json", e)
	s.queue("sse", s_inv_odattr)
	s.queue("sse", s_prop_odattr)
	s.queue("sse", s_answer_review)
	s.queue("sse", s_answer_ack)

	a := newEngineAgent(t, s)
	a.Settings = deviceSettings(fakeURL)

	ev := runEvents(t, a, "Enable motion detection on the camera.")
	checkSeq(t, evSeq(ev), proposeRunSeq())

	// The flat proposal carries a NULL key — flat commands have no group key.
	approval := ev[len(ev)-1]
	const wantChanges = `[{"command_id": "odattr", "key": null, "params": {"enable": "1"}}]`
	if string(approval.Changes) != wantChanges {
		t.Errorf("approval Changes = %s, want %s", approval.Changes, wantChanges)
	}

	var resumeEv []AgentEvent
	a.Resume(t.Context(), approval.PlanID, DecisionApprove, func(e AgentEvent) { resumeEv = append(resumeEv, e) })
	checkSeq(t, evSeq(resumeEv), ackResumeSeq(StatusExecuting))

	// INVARIANT: the flat write is exactly {cmd: setodattr, enable: "1"} —
	// no area/key params — and three reads total (investigate + phase-1 +
	// read-back).
	writes := dev.writes()
	if len(writes) != 1 {
		t.Fatalf("writes after approval = %d, want exactly 1", len(writes))
	}
	const wantWriteQuery = "cmd=setodattr&enable=1"
	if writes[0].Path != "/param.cgi" || writes[0].RawQuery != wantWriteQuery {
		t.Errorf("flat write = %s?%s, want /param.cgi?%s", writes[0].Path, writes[0].RawQuery, wantWriteQuery)
	}
	if got := len(dev.reads()); got != 3 {
		t.Errorf("reads after approval = %d, want 3 (investigate + phase-1 + read-back)", got)
	}

	// Read-back verification: verified true under the bare "odattr" label
	// (flat commands carry no key suffix).
	gt := groundTruthOf(t, s, 4)
	if gt["ok"] != true {
		t.Errorf("ground-truth ok = %v, want true", gt["ok"])
	}
	verification, ok := gt["verification"].(map[string]any)
	if !ok {
		t.Fatalf("verification must be a JSON object, got %T", gt["verification"])
	}
	entry, ok := verification["odattr"].(map[string]any)
	if !ok {
		t.Fatalf("verification must carry the odattr key, got %v", verification)
	}
	if entry["verified"] != true {
		t.Errorf("odattr verified = %v, want true", entry["verified"])
	}
	wantOverride := map[string]any{"enable": "1"}
	if !reflect.DeepEqual(entry["expected"], wantOverride) {
		t.Errorf("odattr expected = %v, want %v", entry["expected"], wantOverride)
	}
	if !reflect.DeepEqual(entry["got"], wantOverride) {
		t.Errorf("odattr got = %v, want %v", entry["got"], wantOverride)
	}

	if _, ok := PeekPlan(approval.PlanID); ok {
		t.Error("the approved plan must be consumed by TakePlan")
	}
	if s.callCount != 5 {
		t.Errorf("LLM calls = %d, want exactly 5", s.callCount)
	}
}

// ---------------------------------------------------------------------------
// The camera-unset guards: both camera tools refuse with the verbatim
// NoCameraMessage, and ExecutePlan's last line of defence returns ok:false
// as DATA (nil error) — never panics on the nil BaseURL, never touches the
// network (DeviceRequest refuses before building any URL).
// ---------------------------------------------------------------------------

func TestInvariantCameraUnsetGuards(t *testing.T) {
	a := &Agent{} // no Settings at all

	wantRefusal := dumpsCompact(jsonObject{
		{key: "ok", val: false},
		{key: "error", val: NoCameraMessage},
	}, true)

	if got := a.investigateDevice(map[string]any{"command_id": "mdattr"}); got != wantRefusal {
		t.Errorf("investigate_device without camera = %q, want %q", got, wantRefusal)
	}
	got, plan := a.proposeDeviceChanges(map[string]any{
		"changes_json": `[{"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}]`,
	})
	if got != wantRefusal {
		t.Errorf("propose_device_changes without camera = %q, want %q", got, wantRefusal)
	}
	if plan != nil {
		t.Errorf("propose without a camera must not park a plan, got %+v", plan)
	}

	// ExecutePlan's last-line-of-defence guard: &Settings{} has no BaseURL,
	// so DeviceRequest refuses before any HTTP. Failure is DATA; err is nil.
	result, err := ExecutePlan(&Settings{}, area1EnablePlan())
	if err != nil {
		t.Fatalf("ExecutePlan must report failures as data, got error: %v", err)
	}
	var okVal any
	var errText string
	for _, f := range result {
		switch f.key {
		case "ok":
			okVal = f.val
		case "error":
			errText, _ = f.val.(string)
		}
	}
	if okVal != false {
		t.Errorf("ExecutePlan without camera: ok = %v, want false", okVal)
	}
	if !strings.Contains(errText, NoCameraMessage) {
		t.Errorf("ExecutePlan error = %q, want it to carry %q", errText, NoCameraMessage)
	}
	if !strings.Contains(errText, "Nothing was written") {
		t.Errorf("ExecutePlan error = %q, want the no-partial-write claim", errText)
	}
}
