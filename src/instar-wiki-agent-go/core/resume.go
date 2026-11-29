package core

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Decision strings — the ONLY strings the gate accepts (parity:
// resume_query L1040, `decision not in {"approve", "reject"}` → the exact
// error, and NOTHING ELSE — no status event, no stream, plan untouched).
const (
	DecisionApprove = "approve"
	DecisionReject  = "reject"
)

// groundTruthPrefix — _finish_actor's exact sentence (byte-pinned by the
// parity test suite; the result dict is appended as
// json.dumps(result, ensure_ascii=False), which here is dumpsCompact(result, false)).
const groundTruthPrefix = "Device execution result (ground truth - report the actual outcome accurately to the user): "

// planNotFoundMessage — the Go/Rust choice for "decision against an id
// nothing is parked under": a TERMINAL error, no re-narration, and the
// whole store cleared (a resolved id must not strand stale entries).
// Documented divergence: Python's approval_node states "rejected" for such
// a plan and routes back to the agent, which would narrate the outcome.
const planNotFoundMessage = "No plan with id '%s' is awaiting approval (it may already have been decided or expired)."

// Resume continues a conversation that paused on a camera-configuration
// approval (parity: resume_query + the approval/actor nodes it enters).
//
// Event order is byte-pinned against the Python reference:
//
//  1. invalid decision → "error" "decision must be 'approve' or 'reject'"
//     — terminal, emitted BEFORE any other event, plan left parked;
//  2. the status cue — decision-based: approve → "executing", reject →
//     "rejecting" (NOT status-based: approving an already-EXPIRED plan
//     still cues "executing"; the expiry node fires after the cue);
//  3. the continuation stream — per-turn "status search" / "token" events,
//     then exactly ONE terminal: "approval" (the model proposed a NEW plan
//     and it is parked again), "done" (the FULL continuation text — this
//     call's tokens only, exactly like resume_query's fresh `full`), or
//     "error".
//
// Camera traffic: an approved, FRESH plan executes EXACTLY ONCE via
// ExecutePlan (the one model-independent write path); its result — success
// OR failure payload — becomes the ground-truth message the agent reports
// back from. Reject and expiry consume the plan WITHOUT a message and
// WITHOUT a single camera request: the agent re-narrates over the parked
// transcript. Plans are single-consumption: whatever the outcome, a second
// decision on the same id finds an empty store.
//
// Deliberately NOT re-run: the language evaluator. The parked transcript
// already carries the system prompt and the decided pair; resume derives
// its search endpoint from the parked pair, so a mid-conversation
// language flip is impossible (parity: LangGraph restores the checkpointed
// state and enters at the approval node).
func (a *Agent) Resume(ctx context.Context, planID, decision string, emit func(AgentEvent)) {
	if decision != DecisionApprove && decision != DecisionReject {
		emit(ErrorEvent("decision must be 'approve' or 'reject'"))
		return
	}
	if decision == DecisionApprove {
		emit(StatusEvent(StatusExecuting))
	} else {
		emit(StatusEvent(StatusRejecting))
	}

	plan, ok := TakePlan(planID)
	if !ok {
		// The id is GONE — consumed by an earlier decision, or never here.
		// Clear everything parked under OTHER ids too (Go/Rust choice; the
		// Python single-slot state gets this from approval_node for free).
		ClearPlans()
		emit(ErrorEvent(fmt.Sprintf(planNotFoundMessage, planID)))
		return
	}

	pair := plan.Pair
	if pair != "EN" && pair != "DE" {
		pair = "EN" // defensive: parked plans always carry a pair
	}
	messages := append([]Message(nil), plan.Messages...)

	if decision == DecisionApprove && !planExpired(plan.CreatedAt, a.planExpiresIn()) {
		// The ONLY path that writes to the camera (actor_node parity):
		// execute the exact approved changes, and whatever the outcome,
		// hand the agent the ground truth as a human message.
		var result jsonObject
		var changes []any
		if unmarshalErr := json.Unmarshal(plan.ChangesJSON, &changes); unmarshalErr != nil {
			// Defensive: park time already validated+serialized these, so
			// this is unreachable in practice — still, an unreadable plan
			// fails AS A WRITE (actor_node reports an execute_plan anomaly
			// as {"ok": false, "error": "Execution failed: ..."}), never
			// as a crash that leaks out of the turn.
			result = executionFailure(unmarshalErr)
		} else if res, execErr := ExecutePlan(a.Settings, changes); execErr != nil {
			result = executionFailure(execErr)
		} else {
			result = res
		}
		messages = append(messages, UserMessage(groundTruthPrefix+dumpsCompact(result, false)))
	}
	// Reject or expired: the plan is already consumed; NO message appended,
	// NO camera request sent — runLoop lets the agent re-narrate the
	// outcome over the parked transcript (parity: approval_node's
	// rejected/expired branches route to the agent; test_camera.py pins
	// zero writes + reads==1 on the reject flow).

	a.runLoop(ctx, pair, messages, emit)
}

// executionFailure — actor_node's except-branch shape.
func executionFailure(err error) jsonObject {
	return jsonObject{
		{key: "ok", val: false},
		{key: "error", val: "Execution failed: " + err.Error()},
	}
}

// planExpired — approval_node's expiry check: decision-INDEPENDENT and
// STRICTLY > (parity L747: `time.time() - created_at >
// settings.max_plan_age_seconds` at the FLOAT seconds stored at park time).
func planExpired(createdAt float64, maxPlanAgeSeconds int) bool {
	now := time.Now() // parity: time.time() — same idiom as the executed_at stamp
	return float64(now.Unix())+float64(now.Nanosecond())/1e9-createdAt > float64(maxPlanAgeSeconds)
}
