package core

import "encoding/json"

// EventName is the Wails event name every AgentEvent is emitted as — the
// frozen IPC contract (plan §4.3). The Go side emits, the JS agent.ts
// subscribes.
const EventName = "wiki-agent/event"

// The event kinds of the Python stream_query protocol (1:1).
const (
	EventStatus   = "status"
	EventToken    = "token"
	EventDone     = "done"     // terminal: success
	EventApproval = "approval" // terminal: camera plan awaiting the user (Phase 8)
	EventError    = "error"    // terminal: failure
)

// The status codes a StatusEvent carries — the exact strings Python emits
// ("thinking", "search") plus the resume-path cues from resume_query
// ("executing", "rejecting", Phase 8). The UI localizes.
const (
	StatusThinking  = "thinking"
	StatusSearch    = "search"
	StatusExecuting = "executing"
	StatusRejecting = "rejecting"
)

// AgentEvent is one step of the frozen wire protocol. One JSON object per
// event; the TS mirror lives in frontend/src/agent.ts (kept in lockstep).
type AgentEvent struct {
	Kind string `json:"kind"`

	// kind == "status": which cue the UI should show.
	Code string `json:"code,omitempty"`

	// kind == "token" | "done" | "error": visible text
	// (token/done = answer fragments, error = a description).
	Text string `json:"text,omitempty"`

	// kind == "approval" (Phase 8): the parked plan and its validity window.
	PlanID           string          `json:"plan_id,omitempty"`
	Changes          json.RawMessage `json:"changes,omitempty"`
	ExpiresInSeconds int             `json:"expires_in_seconds,omitempty"`

	// The server-resolved wiki language pair ("EN"/"DE") that decided this
	// turn. Declared LAST: Go marshals structs in field order, so "pair" is
	// the last JSON key. omitempty keeps current pair-less events byte-identical
	// on the wire (the pins in events_test.go depend on that).
	Pair string `json:"pair,omitempty"`
}

// IsTerminal reports whether this event ends the turn (done, approval, error).
func (e AgentEvent) IsTerminal() bool {
	switch e.Kind {
	case EventDone, EventApproval, EventError:
		return true
	}
	return false
}

// CarriesText reports whether the event carries visible answer text
// (token or done — NOT error; the error payload is a description).
func (e AgentEvent) CarriesText() bool {
	return e.Kind == EventToken || e.Kind == EventDone
}

// Event constructors keep the wire shape spelled out in one place.
func StatusEvent(code string) AgentEvent { return AgentEvent{Kind: EventStatus, Code: code} }
func TokenEvent(text string) AgentEvent  { return AgentEvent{Kind: EventToken, Text: text} }
func DoneEvent(text string) AgentEvent   { return AgentEvent{Kind: EventDone, Text: text} }
func ErrorEvent(text string) AgentEvent  { return AgentEvent{Kind: EventError, Text: text} }
func ApprovalEvent(planID string, changes json.RawMessage, expires int) AgentEvent {
	return AgentEvent{Kind: EventApproval, PlanID: planID, Changes: changes, ExpiresInSeconds: expires}
}
