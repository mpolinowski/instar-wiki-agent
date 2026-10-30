//! The parking store for camera plans awaiting the user's decision
//! (Phase 8 Step 3 — parity: `agent.py`'s `pending_plan` graph state, held
//! across `stream_query` → `resume_query` by LangGraph's checkpointer).
//!
//! Step 3 parks a plan here when a `propose_device_changes` turn ends.
//! Step 4's `resolve_approval` is the ONLY caller of `camera::execute_plan`;
//! it `take()`s the parked plan and enforces the same gates as Python's
//! `approval_node` / `actor_node` (plan_id match, `max_plan_age_seconds`
//! expiry, approve-or-reject).

use std::collections::HashMap;
use std::sync::Mutex;

use serde::{Deserialize, Serialize};
use serde_json::Value;

/// A validated plan that was proposed but NOT executed — the exact plan
/// object the `propose_device_changes` tool reports (`plan.plan_id` /
/// `plan.changes` / `plan.created_at`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct PendingPlan {
    /// 12-hex id — `uuid.uuid4().hex[:12]` parity; the store key.
    pub plan_id: String,
    /// The normalized `validate_changes` output, unchanged.
    pub changes: Value,
    /// Epoch seconds when the plan was created; `None` when the tool output
    /// carried no usable number (parity: Python's `approval_node` rejects
    /// such plans instead of executing them).
    pub created_at: Option<f64>,
}

/// Process-global parking table: one slot per `plan_id`. Brief crit-sec
/// holds only — the values are small JSON documents.
static STORE: std::sync::LazyLock<Mutex<HashMap<String, PendingPlan>>> =
    std::sync::LazyLock::new(|| Mutex::new(HashMap::new()));

/// Park a plan (Step 3). Re-parking the same `plan_id` replaces the slot.
pub fn park(plan: PendingPlan) {
    STORE.lock().expect("approvals store poisoned").insert(plan.plan_id.clone(), plan);
}

/// Remove + return the parked plan (Step 4: exactly one resolution per plan).
#[must_use]
pub fn take(plan_id: &str) -> Option<PendingPlan> {
    STORE.lock().expect("approvals store poisoned").remove(plan_id)
}

/// Read the parked plan, leaving it in place.
#[must_use]
pub fn peek(plan_id: &str) -> Option<PendingPlan> {
    STORE.lock().expect("approvals store poisoned").get(plan_id).cloned()
}

/// Test hygiene: drop everything parked.
pub fn clear_for_tests() {
    STORE.lock().expect("approvals store poisoned").clear();
}

/// Parity: the `tool_node` capture block — a successful proposal is the ONLY
/// shape that parks: `{"ok": true, "status": "awaiting_user_approval",
/// "plan": {"plan_id": str, "changes": [...]}}`. Anything else (validation
/// error, no plan, wrong types) parks nothing — and nothing is ever written
/// from here.
pub fn pending_from_tool_output(payload: &Value) -> Option<PendingPlan> {
    if !payload.get("ok").is_some_and(|v| v.as_bool() == Some(true)) {
        return None;
    }
    let awaiting = payload
        .get("status")?
        .as_str()
        .is_some_and(|s| s == "awaiting_user_approval");
    if !awaiting {
        return None;
    }
    let plan = payload.get("plan")?.as_object()?;
    let plan_id = plan.get("plan_id")?.as_str()?.to_owned();
    let changes = plan.get("changes")?.as_array()?;
    let created_at = plan.get("created_at").and_then(Value::as_f64);
    Some(PendingPlan { plan_id, changes: Value::Array(changes.clone()), created_at })
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    // NOTE: no `clear_for_tests()` here — the store is process-global and the
    // lib tests run in parallel threads; wiping the shared table could erase
    // another test's parked plan mid-assert. Unique per-test ids keep them apart.
    #[test]
    fn park_and_take_roundtrip_is_removal() {
        let plan = PendingPlan {
            plan_id: "abcdef123456".into(),
            changes: json!([{"command_id": "odattr", "params": {"enable": "1"}}]),
            created_at: Some(1.5),
        };
        park(plan.clone());
        assert_eq!(peek("abcdef123456").expect("parked"), plan);
        assert_eq!(take("abcdef123456").expect("taken"), plan);
        assert!(take("abcdef123456").is_none(), "a plan resolves exactly once");
    }

    #[test]
    fn capture_requires_the_exact_awaiting_shape() {
        let ok = json!({
            "ok": true,
            "status": "awaiting_user_approval",
            "plan": {"plan_id": "abcdef123456", "changes": [], "created_at": 2.0},
        });
        let captured = pending_from_tool_output(&ok).expect("valid proposal parks");
        assert_eq!(captured.plan_id, "abcdef123456");
        assert_eq!(captured.created_at, Some(2.0));

        // Every parity rejection: ok=false, wrong status, no plan, no id,
        // non-list changes, missing created_at (still parks — Python's
        // approval node is the one that rejects it later).
        let not_ok = json!({"ok": false, "status": "awaiting_user_approval", "plan": {"plan_id": "abcdef123456", "changes": []}});
        assert!(pending_from_tool_output(&not_ok).is_none());

        let wrong_status = json!({"ok": true, "status": "done", "plan": {"plan_id": "abcdef123456", "changes": []}});
        assert!(pending_from_tool_output(&wrong_status).is_none());

        let no_id = json!({"ok": true, "status": "awaiting_user_approval", "plan": {"changes": []}});
        assert!(pending_from_tool_output(&no_id).is_none());

        let changes_not_list = json!({"ok": true, "status": "awaiting_user_approval", "plan": {"plan_id": "abcdef123456", "changes": {}}});
        assert!(pending_from_tool_output(&changes_not_list).is_none());

        let no_created_at = json!({"ok": true, "status": "awaiting_user_approval", "plan": {"plan_id": "abcdef123456", "changes": []}});
        assert_eq!(
            pending_from_tool_output(&no_created_at).expect("parked").created_at,
            None,
            "the expiry gate (Step 4) sees a missing created_at"
        );
    }
}
