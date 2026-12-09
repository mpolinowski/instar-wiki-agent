package core

// Step 3, propose_device_changes: approval-gated planning. Mirrors the
// three live-Python tests (test_camera.py L480 invalid plan / L493
// awaiting + stored plan / L510 invalid JSON) at the tool level: the Go
// tool must hand RunStream the same payloads the Python engine hands
// LangGraph, return the same validated plan, and touch the camera zero
// times. Byte contract pinned against the live reference: branch order,
// key order, ensure_ascii (true on every failure branch, false on
// success) and the ", " / ": " separators.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

var proposePlanID = regexp.MustCompile(`^[0-9a-f]{12}$`)

// countedDevice — a configured camera that records every request; propose
// must make exactly zero of them (it plans, it never writes).
func countedDevice(t *testing.T) (*Settings, *int) {
	t.Helper()
	hits := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ts.Close)
	return deviceSettings(ts.URL), &hits
}

// No camera: the pinned branch fires BEFORE changes_json is even read —
// exact bytes, ensure_ascii=True, nothing to park.
func TestProposeWithoutACameraReturnsThePinnedError(t *testing.T) {
	a := &Agent{} // Settings == nil ⇔ no camera (parity: device.configured False)
	out, plan := a.proposeDeviceChanges(map[string]any{"changes_json": `[]`})
	want := `{"ok": false, "error": "` + NoCameraMessage + `"}`
	if out != want {
		t.Fatalf("no-camera payload drifted:\n got: %s\nwant: %s", out, want)
	}
	if plan != nil {
		t.Fatalf("nothing may be returned for parking without a camera: %+v", plan)
	}
}

// Parity: test_camera.py::test_propose_rejects_invalid_plan_and_writes_nothing —
// the offending field is named, no plan object leaks into the payload, no
// awaiting status, nothing parked, zero camera I/O.
func TestProposeRejectsAnInvalidPlanWithoutParkingOrWriting(t *testing.T) {
	s, hits := countedDevice(t)
	a := &Agent{Settings: s}
	out, plan := a.proposeDeviceChanges(map[string]any{
		"changes_json": `[{"command_id": "mdattr", "key": 1, "params": {"sensitivity": "50"}}]`,
	})
	if plan != nil {
		t.Fatalf("an invalid plan must not be returned for parking: %+v", plan)
	}
	var data struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		Status string `json:"status"`
		Plan   *struct {
			PlanID string `json:"plan_id"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		t.Fatalf("failure payload must stay valid JSON: %v\n%s", err, out)
	}
	if data.OK {
		t.Fatalf("an invalid plan must not report ok: %s", out)
	}
	if !strings.Contains(data.Error, "sensitivity") {
		t.Fatalf("the offending field must be named in the error: %q", data.Error)
	}
	if data.Plan != nil {
		t.Fatalf("no plan object may leak into a failure payload: %s", out)
	}
	if data.Status == "awaiting_user_approval" {
		t.Fatalf("an invalid plan must not await approval: %s", out)
	}
	if *hits != 0 {
		t.Fatalf("propose must make zero camera requests, got %d", *hits)
	}
}

// Parity: test_camera.py::test_propose_returns_awaiting_approval_and_a_stored_plan —
// ok / status / plan {plan_id, changes, created_at} / message, a 12-hex
// plan id, the key normalized 1 -> "1", params sorted, and the EXACT same
// "changes" bytes parked for the approval gate. The camera is configured
// but must still receive zero requests.
func TestProposeReturnsAwaitingApprovalAndAStorablePlan(t *testing.T) {
	s, hits := countedDevice(t)
	a := &Agent{Settings: s}
	out, plan := a.proposeDeviceChanges(map[string]any{
		"changes_json": `[{"command_id": "mdattr", "key": 1, "params": {"enable": "1"}}]`,
	})
	if plan == nil {
		t.Fatalf("a valid plan must be returned for parking: %s", out)
	}
	if !proposePlanID.MatchString(plan.PlanID) {
		t.Fatalf("plan id must be 12 lowercase hex digits, got %q", plan.PlanID)
	}
	var data struct {
		OK      bool   `json:"ok"`
		Status  string `json:"status"`
		Message string `json:"message"`
		Plan    struct {
			PlanID    string           `json:"plan_id"`
			Changes   []map[string]any `json:"changes"`
			CreatedAt float64          `json:"created_at"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		t.Fatalf("success payload must be valid JSON: %v\n%s", err, out)
	}
	if !data.OK {
		t.Fatalf("a valid plan must be accepted: %s", out)
	}
	if data.Status != "awaiting_user_approval" {
		t.Fatalf("status drifted: %q", data.Status)
	}
	if !strings.Contains(data.Message, "No device changes have been made") {
		t.Fatalf("approval message drifted: %q", data.Message)
	}
	if data.Plan.PlanID != plan.PlanID {
		t.Fatalf("payload plan id %q != returned %q", data.Plan.PlanID, plan.PlanID)
	}
	now := float64(time.Now().Unix())
	if data.Plan.CreatedAt < now-5 || data.Plan.CreatedAt > now+5 {
		t.Fatalf("created_at must be ~now (parity: time.time()), got %v", data.Plan.CreatedAt)
	}
	wantChanges := []map[string]any{{
		"command_id": "mdattr",
		"key":        "1", // parity: validate_key normalizes the area number to a string
		"params":     map[string]any{"enable": "1"},
	}}
	if !reflect.DeepEqual(data.Plan.Changes, wantChanges) {
		t.Fatalf("changes drifted:\n got: %v\nwant: %v", data.Plan.Changes, wantChanges)
	}
	// The EXACT bytes the UI later approves on (ensure_ascii=False, sorted
	// params, "key" always present) — in the payload AND on the parked plan:
	parked := `[{"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}]`
	if string(plan.ChangesJSON) != parked {
		t.Fatalf("parked changes bytes drifted:\n got: %s\nwant: %s", plan.ChangesJSON, parked)
	}
	if !strings.Contains(out, parked) {
		t.Fatalf("payload must embed the parked bytes verbatim: %s", out)
	}
	// Round-trip the parked plan the way RunStream's terminal fork does:
	ParkPlan(*plan)
	p, ok := PeekPlan(plan.PlanID)
	if !ok {
		t.Fatal("the parked plan must be findable by id")
	}
	if p.PlanID != plan.PlanID || string(p.ChangesJSON) != parked {
		t.Fatalf("parked plan drifted: %+v", p)
	}
	if *hits != 0 {
		t.Fatalf("propose must make zero camera requests, got %d", *hits)
	}
}

// Parity: test_camera.py::test_propose_rejects_invalid_json_input — the
// prefix is byte-pinned; the CPython-style text after it is MAPPED from
// Go's syntax error (documented deviation: Go's parser can flag the same
// input at a different char offset than CPython's, so only the prefix is
// guaranteed).
func TestProposeRejectsInvalidJSONWithThePinnedPrefix(t *testing.T) {
	s, _ := countedDevice(t)
	a := &Agent{Settings: s}
	out, plan := a.proposeDeviceChanges(map[string]any{"changes_json": "this is not json"})
	if plan != nil {
		t.Fatalf("no plan may come of malformed JSON: %+v", plan)
	}
	var data struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		t.Fatalf("failure payload must stay valid JSON: %v\n%s", err, out)
	}
	if data.OK {
		t.Fatalf("malformed JSON must not be accepted: %s", out)
	}
	if !strings.HasPrefix(data.Error, "changes_json is not valid JSON: ") {
		t.Fatalf("the pinned prefix drifted: %q", data.Error)
	}
}

// The one invalid-JSON case where Go's offset AGREES with CPython's
// (verified live: both flag position 0, "Expecting value"): EMPTY input.
// Pin the WHOLE message byte-exact — the only fully-pinned failure text,
// proving the CPython-style mapping, not just the Go-side prefix.
func TestProposeInvalidJSONEmptyInputIsByteExact(t *testing.T) {
	s, _ := countedDevice(t)
	a := &Agent{Settings: s}
	out, plan := a.proposeDeviceChanges(map[string]any{"changes_json": ""})
	if plan != nil {
		t.Fatalf("no plan may come of malformed JSON: %+v", plan)
	}
	want := `{"ok": false, "error": "changes_json is not valid JSON: Expecting value: line 1 column 1 (char 0)"}`
	if out != want {
		t.Fatalf("empty-input message drifted:\n got: %s\nwant: %s", out, want)
	}
}
