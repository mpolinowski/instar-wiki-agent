package core

import (
	"bytes"
	"encoding/json"
	"testing"
)

// The wire shape of every event kind is frozen (§4.3). These tests marshal
// the constructors and pin the EXACT JSON — including which keys are absent
// (a "text" key on a status event would change the frontend's switch).
// Key order follows the struct declaration (Go marshals structs in field
// order), so full-string comparison is the right pin.
func TestEventWireShapes(t *testing.T) {
	cases := []struct {
		name string
		ev   AgentEvent
		want string
	}{
		{"status thinking", StatusEvent("thinking"), `{"kind":"status","code":"thinking"}`},
		{"status search", StatusEvent("search"), `{"kind":"status","code":"search"}`},
		{"token", TokenEvent("hel"), `{"kind":"token","text":"hel"}`},
		{"done", DoneEvent("the full answer"), `{"kind":"done","text":"the full answer"}`},
		{"error", ErrorEvent("readable failure"), `{"kind":"error","text":"readable failure"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := json.Marshal(c.ev)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(got) != c.want {
				t.Fatalf("wire shape drift:\n got: %s\nwant: %s", got, c.want)
			}
		})
	}
}

func TestApprovalEventWireShape(t *testing.T) {
	ev := ApprovalEvent("p123", json.RawMessage(`[{"command_id":"odattr","params":{"area":1,"enable":1}}]`), 600)
	got, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["kind"] != "approval" {
		t.Errorf("kind = %v, want approval", m["kind"])
	}
	if m["plan_id"] != "p123" {
		t.Errorf("plan_id = %v, want p123", m["plan_id"])
	}
	if int(m["expires_in_seconds"].(float64)) != 600 {
		t.Errorf("expires_in_seconds = %v, want 600", m["expires_in_seconds"])
	}
	changes, ok := m["changes"].([]any)
	if !ok || len(changes) != 1 {
		t.Fatalf("changes = %v, want one element", m["changes"])
	}
	// And no stray text/code keys:
	for _, key := range []string{"text", "code"} {
		if _, present := m[key]; present {
			t.Errorf("unexpected key %q on approval event: %s", key, got)
		}
	}
}

func TestPairWireShape(t *testing.T) {
	// pair is the LAST key (struct field order) and omitted when unset.
	cases := []struct {
		name string
		ev   AgentEvent
		want string
	}{
		{
			"done with DE pair",
			AgentEvent{Kind: EventDone, Text: "fertig", Pair: "DE"},
			`{"kind":"done","text":"fertig","pair":"DE"}`,
		},
		{
			"error with EN pair",
			AgentEvent{Kind: EventError, Text: "stream broke", Pair: "EN"},
			`{"kind":"error","text":"stream broke","pair":"EN"}`,
		},
		{
			"approval keeps pair last",
			AgentEvent{Kind: EventApproval, PlanID: "p123", ExpiresInSeconds: 600, Pair: "DE"},
			`{"kind":"approval","plan_id":"p123","expires_in_seconds":600,"pair":"DE"}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := json.Marshal(c.ev)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(got) != c.want {
				t.Fatalf("wire shape drift:\n got: %s\nwant: %s", got, c.want)
			}
		})
	}

	// The no-pair events stay byte-identical (omitempty) — TestEventWireShapes
	// already pins those exact strings; this guards the reverse: a set pair
	// must not leak into events that don't carry one.
	for _, ev := range []AgentEvent{StatusEvent("thinking"), TokenEvent("t")} {
		got, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if bytes.Contains(got, []byte(`pair`)) {
			t.Errorf("pair leaked onto a pair-less event: %s", got)
		}
	}
}

func TestTerminalClassification(t *testing.T) {
	terminal := []string{EventDone, EventApproval, EventError}
	nonTerminal := []string{EventStatus, EventToken}
	for _, k := range terminal {
		if !(AgentEvent{Kind: k}).IsTerminal() {
			t.Errorf("%s must be terminal", k)
		}
	}
	for _, k := range nonTerminal {
		if (AgentEvent{Kind: k}).IsTerminal() {
			t.Errorf("%s must NOT be terminal", k)
		}
	}
	// CarriesText: token and done carry answer text, status and approval do
	if !TokenEvent("x").CarriesText() || !DoneEvent("x").CarriesText() {
		t.Error("token/done must carry visible text")
	}
	if StatusEvent("thinking").CarriesText() || ApprovalEvent("p", nil, 600).CarriesText() {
		t.Error("status/approval must NOT carry visible text")
	}
}
