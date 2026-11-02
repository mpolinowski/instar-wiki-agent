//! The parking store for paused camera turns + the resolution gate
//! (Phase 8 Steps 3–4 — parity: `agent.py`'s `pending_plan` graph state held
//! by LangGraph's checkpointer; `approval_node` + `actor_node` are the
//! resume mechanics re-implemented here as pure core functions).
//!
//! Step 3 parks a plan + the run's live state when a
//! `propose_device_changes` turn ends. Step 4's `resolve_approval` is the
//! ONLY caller of `camera::execute_plan`; `resolve()` enforces the same
//! gates as Python (plan_id identity, `max_plan_age_seconds` expiry,
//! approve-or-reject) before the single write happens.

use std::collections::HashMap;
use std::sync::{LazyLock, Mutex};

use serde::{Deserialize, Serialize};
use serde_json::Value;

/// A validated plan that was proposed but NOT executed — the exact plan
/// object the `propose_device_changes` tool reports.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct PendingPlan {
    /// 12-hex id — `uuid.uuid4().hex[:12]` parity; the store key.
    pub plan_id: String,
    /// The normalized `validate_changes` output, unchanged.
    pub changes: Value,
    /// Epoch seconds when the plan was created; `None` when the tool output
    /// carried no usable number (parity: Python's `approval_node` type-check
    /// rejects such plans instead of executing them).
    pub created_at: Option<f64>,
}

/// A paused run: the pending plan plus the agent state captured at the pause
/// — the messages so far, the evaluator's language decision and the search
/// endpoints. This is the Python checkpointer's snapshot; `resolve_approval`
/// resumes the narration from exactly here (parity: `resume_query` continues
/// the paused graph without re-evaluating the language).
#[derive(Debug, Clone)]
pub struct ParkedPlan {
    pub plan: PendingPlan,
    pub state: crate::core::agent::AgentState,
}

/// Process-global parking table: keyed by `plan_id`. Brief crit-sec holds
/// only — the values are small JSON documents + message state.
static STORE: LazyLock<Mutex<HashMap<String, ParkedPlan>>> =
    LazyLock::new(|| Mutex::new(HashMap::new()));

/// Park a paused run (Step 3). Re-parking the same `plan_id` replaces the slot.
pub fn park(parked: ParkedPlan) {
    STORE.lock().expect("approvals store poisoned").insert(parked.plan.plan_id.clone(), parked);
}

/// Remove + return the paused run (Step 4: exactly one resolution per plan).
#[must_use]
pub fn take(plan_id: &str) -> Option<ParkedPlan> {
    STORE.lock().expect("approvals store poisoned").remove(plan_id)
}

/// Read the paused run, leaving it in place.
#[must_use]
pub fn peek(plan_id: &str) -> Option<ParkedPlan> {
    STORE.lock().expect("approvals store poisoned").get(plan_id).cloned()
}

/// Test hygiene: drop everything parked. Tests do NOT call this — the store
/// is process-global and lib tests run in parallel threads, so a blank wipe
/// could erase another test's parked plan between its assertions. Tests use
/// unique plan ids (uuid4 in the flows) and only `take()` their own slot.
pub fn clear() {
    STORE.lock().expect("approvals store poisoned").clear();
}

// ---------------------------------------------------------------------------
// Test discipline
// ---------------------------------------------------------------------------

#[cfg(test)]
static TEST_LOCK: LazyLock<tokio::sync::Mutex<()>> =
    LazyLock::new(|| tokio::sync::Mutex::new(()));

#[cfg(test)]
/// Tests that touch the parked store share the process-global table and run
/// on parallel threads, so they must serialize against EACH OTHER: one test's
/// foreign-decision branch (whose parity behaviour is `clear()`, §foreign-id)
/// could otherwise wipe another test's parked plan between its `park` and
/// `take`. Any test that parks, takes, or resolves holds this guard from
/// before its first store touch until its last assertion (RAII on return).
pub(crate) async fn test_lock() -> tokio::sync::MutexGuard<'static, ()> {
    TEST_LOCK.lock().await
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

/// The outcome of a `resolve_approval` decision (parity: `approval_node`'s
/// `approval_status` + `actor_node`'s result).
pub enum Resolution {
    /// `resume_query`'s first gate: `decision ∉ {"approve","reject"}` — the
    /// UI gets the terminal `error` event
    /// `decision must be 'approve' or 'reject'`; nothing is consumed (the
    /// paused run stays parkable) and no LLM call happens.
    InvalidDecision,
    /// A decided outcome.
    Final {
        /// `"approved" | "rejected" | "expired"` — Python's
        /// `approval_status` values verbatim.
        status: &'static str,
        /// The actor's execution report, handed back to the model as the
        /// ground-truth message — present ONLY on the approved path (success
        /// or a failed write — parity: `actor_node` catches and reports).
        /// Rejected / expired / no-plan decisions route straight back to the
        /// model with no new message (the narration is the turn's answer).
        report: Option<Value>,
        /// The paused run's state, to continue the narration from — present
        /// when a paused run was consumed by this decision; `None` when
        /// there was no paused run to continue (already resolved / unknown
        /// id) — the Tauri shell then reports a structured failure instead
        /// of pretending the run can continue.
        state: Option<crate::core::agent::AgentState>,
    },
}

/// The gate cluster — `approval_node` (decision identity, expiry,
/// approve/reject) + `actor_node` (execute the exact approved, unexpired
/// plan) in one function. This is the ONLY code path that reaches
/// `camera::execute_plan`; the model never calls it.
///
/// Mirror of the Python gate ORDER (`approval_node`): plan identity → expiry
/// → decision — an EXPIRED plan reports `"expired"` even when the decision
/// was `reject` (the expiry check runs first), and a consumed slot is gone
/// no matter the outcome (parity: `pending_plan → None` on every branch).
pub async fn resolve(decision: &str, plan_id: &str, settings: &crate::core::config::Settings) -> Resolution {
    // `resume_query`'s decision-string gate, before anything is touched.
    if decision != "approve" && decision != "reject" {
        return Resolution::InvalidDecision;
    }

    // Single-slot store: take-by-id IS the identity check. A decision for a
    // different id (or none) still consumes the parked run — parity: the
    // Python graph carries exactly ONE `pending_plan`, and every non-approved
    // branch sets it to None (`pending_plan → None`), so the user cannot
    // answer an old prompt after a newer one (test_approval_node_rejects_a_decision_for_a_different_plan).
    let Some(parked) = take(plan_id) else {
        clear();
        return Resolution::Final {
            status: "rejected",
            report: None,
            state: None,
        };
    };

    let (status, approved) = match (parked.plan.created_at, decision) {
        // No usable `created_at` = the shape Python's node-type-check rejects
        // outright — never approved, never executed.
        (None, _) => ("rejected", false),
        // Expiry BEFORE the decision check (Python order in `approval_node`).
        (Some(created), _) if crate::core::camera::now_epoch_f64() - created > settings.max_plan_age_seconds as f64 => (
            "expired",
            false,
        ),
        (Some(_), "approve") => ("approved", true),
        // `"reject"` (or anything else — already rejected above by the
        // decision gate).
        (Some(_), _) => ("rejected", false),
    };

    if !approved {
        // Rejected / expired: the run still has its state, so the model gets
        // to narrate what happened (parity: routed back to `agent_node`).
        return Resolution::Final { status, report: None, state: Some(parked.state) };
    }

    // The actor — the only write path. `execute_plan` re-validates, reads
    // current state, writes the merged full-field set, reads back and
    // verifies; a failed write comes back as `{"ok": false, "error": …}`
    // (parity: `actor_node`'s catch-and-report — the turn still ends
    // `approved`, the failure is the model's ground truth to say out loud).
    let report = crate::core::camera::execute_plan(settings, &parked.plan.changes).await;
    Resolution::Final {
        status: "approved",
        report: Some(report),
        state: Some(parked.state),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::core::agent::AgentState;
    use crate::core::config::{Device, Settings};
    use serde_json::json;

    fn plan(plan_id: &str, created_at: Option<f64>) -> ParkedPlan {
        ParkedPlan {
            plan: PendingPlan {
                plan_id: plan_id.to_owned(),
                changes: json!([{"command_id": "odattr", "params": {"enable": "1"}}]),
                created_at,
            },
            state: AgentState::new("please change the camera"),
        }
    }

    fn settings_with_camera(base_url: &str) -> Settings {
        let mut settings = Settings::testing();
        settings.device = Some(Device {
            base_url: base_url.to_owned(),
            username: "admin".into(),
            password: "secret".into(),
            timeout: 5.0,
        });
        settings
    }

    // NOTE: no `clear()` calls inside a test body — and every test that
    // parks, takes, or a `resolve()`s holds `test_lock()` for its whole body,
    // which is exactly what keeps one test's foreign-decision `clear()`
    // (parity behaviour) from interleaving with another test's parked plan.
    #[tokio::test]
    async fn park_and_take_roundtrip_is_removal() {
        let _guard = test_lock().await;
        let parked = plan("abcdef123456", Some(1.5));
        park(parked.clone());
        assert_eq!(peek("abcdef123456").expect("parked").plan, parked.plan);
        assert_eq!(take("abcdef123456").expect("taken").plan, parked.plan);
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

    // -- resolve(): the gate cluster (parity: tests/test_camera.py 495–700) --

    fn resolution(r: &Resolution) -> (&str, Option<Value>, Option<AgentState>) {
        match r {
            Resolution::InvalidDecision => {
                panic!("expected a Final resolution, got InvalidDecision")
            }
            Resolution::Final { status, report, state } => (status, report.clone(), state.clone().map(|s| s)),
        }
    }

    /// Parity: `test_actor_without_pending_plan_reports_failure_and_writes_nothing`
    /// — no plan parked → rejected, nothing consumed, no write, no run to
    /// continue (the shell reports the structured failure).
    #[tokio::test]
    async fn resolve_with_no_parked_plan_rejects_without_writing() {
        let _guard = test_lock().await;
        let server = wiremock::MockServer::start().await;
        let settings = settings_with_camera(&server.uri());

        let outcome = resolve("approve", "a1b2c3d4e5f6", &settings).await;
        let (status, report, state) = resolution(&outcome);
        assert_eq!(status, "rejected");
        assert!(report.is_none());
        assert!(state.is_none(), "no paused run means no narration state");
        assert!(
            server.received_requests().await.unwrap().is_empty(),
            "zero camera traffic"
        );
    }

    /// Parity: `resume_query`'s decision gate — any other string is a
    /// terminal error, and the paused run is LEFT PARKED (the graph was
    /// never resumed, so the user can still decide).
    #[tokio::test]
    async fn resolve_rejects_an_invalid_decision_string_and_leaves_the_plan_parked() {
        let _guard = test_lock().await;
        let parked = plan("b1c2d3e4f5a6", Some(crate::core::camera::now_epoch_f64()));
        park(parked);

        let outcome = resolve("maybe", "b1c2d3e4f5a6", &Settings::testing()).await;
        assert!(matches!(outcome, Resolution::InvalidDecision));
        assert!(peek("b1c2d3e4f5a6").is_some(), "an invalid decision must not consume the plan");
    }

    /// Parity: `test_approval_node_rejects_a_decision_for_a_different_plan`
    /// — approving a foreign id is refused, the parked slot is consumed by
    /// the decision (Python clears `pending_plan`), nothing is written.
    #[tokio::test]
    async fn resolve_refuses_a_decision_for_a_different_plan() {
        let _guard = test_lock().await;
        let server = wiremock::MockServer::start().await;
        let settings = settings_with_camera(&server.uri());
        park(plan("ffffffffffff", Some(crate::core::camera::now_epoch_f64())));

        let outcome = resolve("approve", "deadbeefdead", &settings).await;
        let (status, report, state) = resolution(&outcome);
        assert_eq!(status, "rejected", "a wrong plan_id is a rejection, not an execution");
        assert!(report.is_none() && state.is_none());
        assert!(peek("ffffffffffff").is_none(), "the decision consumes the parked slot (Python: pending_plan → None)");
        assert!(server.received_requests().await.unwrap().is_empty(), "zero camera traffic");
    }

    /// Parity: `test_approval_node_rejects_a_reject_decision` — same id, but
    /// the user said no: rejected, no write, the state survives so the model
    /// can narrate the rejection.
    #[tokio::test]
    async fn resolve_honours_a_reject_decision_and_keeps_the_state() {
        let _guard = test_lock().await;
        let server = wiremock::MockServer::start().await;
        let settings = settings_with_camera(&server.uri());
        let plan_id = "c3d4e5f6a7b8";
        park(plan(plan_id, Some(crate::core::camera::now_epoch_f64())));

        let outcome = resolve("reject", plan_id, &settings).await;
        let (status, report, state) = resolution(&outcome);
        assert_eq!(status, "rejected");
        assert!(report.is_none(), "a rejection is narration, not a device report");
        assert!(state.is_some(), "the paused run's state continues the turn");
        assert!(take(plan_id).is_none(), "resolved exactly once");
        assert!(server.received_requests().await.unwrap().is_empty(), "zero camera traffic");
    }

    /// Parity: `test_approval_node_marks_a_stale_plan_expired` — expiry wins
    /// over the approve decision (Python checks age before intent).
    #[tokio::test]
    async fn resolve_marks_a_stale_plan_expired_even_when_approved() {
        let _guard = test_lock().await;
        let server = wiremock::MockServer::start().await;
        let settings = settings_with_camera(&server.uri());
        let plan_id = "d4e5f6a7b8c9";
        let stale = crate::core::camera::now_epoch_f64() - (settings.max_plan_age_seconds as f64 + 5.0);
        park(plan(plan_id, Some(stale)));

        let outcome = resolve("approve", plan_id, &settings).await;
        let (status, _, _) = resolution(&outcome);
        assert_eq!(status, "expired", "an old plan is never executed, whatever the decision says");
        assert!(take(plan_id).is_none());
        assert!(server.received_requests().await.unwrap().is_empty(), "zero camera traffic");
    }

    /// Parity: `test_actor_executes_the_approved_plan_and_consumes_it` —
    /// approve + fresh plan: exactly one execution of the exact parked
    /// changes, the report is the actor's ground truth, and the slot is
    /// consumed (no re-execution on a second call).
    #[tokio::test]
    async fn resolve_executes_the_approved_plan_and_consumes_it() {
        let _guard = test_lock().await;
        use wiremock::{Mock, MockServer, ResponseTemplate};
        let server = MockServer::start().await;
        // Stateful camera: `enable=0` until the write, `enable=1` after —
        // the same AtomicBool toggle as `camera.rs`'s `stateful_camera`.
        let before = "cmd=\"getodattr\";\nenable=\"0\";\nresponse=\"200\";\n".to_owned();
        let after = "cmd=\"getodattr\";\nenable=\"1\";\nresponse=\"200\";\n".to_owned();
        let gate = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let g = gate.clone();
        Mock::given(wiremock::matchers::method("GET"))
            .and(wiremock::matchers::path("/param.cgi"))
            .respond_with(move |req: &wiremock::Request| {
                let q = req.url.query().unwrap_or_default();
                if q.contains("cmd=set") {
                    g.store(true, std::sync::atomic::Ordering::SeqCst);
                    ResponseTemplate::new(200).set_body_string(r#"response="200";"#)
                } else {
                    let body = if g.load(std::sync::atomic::Ordering::SeqCst) {
                        after.clone()
                    } else {
                        before.clone()
                    };
                    ResponseTemplate::new(200).set_body_string(body)
                }
            })
            .mount(&server)
            .await;
        let settings = settings_with_camera(&server.uri());

        let plan_id = "e5f6a7b8c9d0";
        let changes = json!([{"command_id": "odattr", "params": {"enable": "1"}}]);
        park(ParkedPlan {
            plan: PendingPlan {
                plan_id: plan_id.to_owned(),
                changes: changes.clone(),
                created_at: Some(crate::core::camera::now_epoch_f64()),
            },
            state: AgentState::new("enable it"),
        });

        let outcome = resolve("approve", plan_id, &settings).await;
        let (status, report, state) = resolution(&outcome);
        assert_eq!(status, "approved");
        assert!(state.is_some(), "the narration continues from the paused state");
        let report = report.expect("the actor's report is the ground truth");
        assert!(report.get("ok") == Some(&json!(true)), "full report: {report}");
        assert_eq!(
            report.get("results"),
            Some(&json!([{"command": "odattr", "applied": true}])),
            "the exact parked change was applied"
        );
        let entry = report
            .get("verification")
            .and_then(Value::as_object)
            .and_then(|v| v.get("odattr"))
            .expect("verification entry");
        assert_eq!(entry.get("verified"), Some(&json!(true)));
        assert_eq!(entry.get("expected"), Some(&json!({"enable": "1"})));
        assert_eq!(entry.get("got"), Some(&json!({"enable": "1"})), "the read-back verified the write");
        let writes = server
            .received_requests()
            .await
            .unwrap()
            .iter()
            .filter(|r| r.url.query().is_some_and(|q| q.contains("cmd=setodattr")))
            .count();
        assert_eq!(writes, 1, "exactly one write, carrying the approved change");

        // A second decision on the same id has nothing to resolve.
        let second = resolve("approve", plan_id, &settings).await;
        let (second_status, _, _) = resolution(&second);
        assert_eq!(second_status, "rejected", "a plan resolves exactly once");
        assert!(server.received_requests().await.unwrap().iter().filter(|r| r.url.query().is_some_and(|q| q.contains("cmd=setodattr"))).count() == 1, "still exactly one write");
    }

    /// Parity: `test_actor_reports_a_failed_execution_instead_of_raising` —
    /// a device failure is a REPORT (`ok: false` + error text) inside an
    /// `approved` turn, never a panic, and the turn ends with the model
    /// saying so.
    #[tokio::test]
    async fn resolve_reports_a_failed_execution_instead_of_raising() {
        let _guard = test_lock().await;
        use wiremock::matchers::{method, path, query_param};
        use wiremock::{Mock, MockServer, ResponseTemplate};
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/param.cgi"))
            .and(query_param("cmd", "getodattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string("cmd=\"getodattr\";\nenable=\"0\";\nresponse=\"200\";\n"))
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(path("/param.cgi"))
            .and(query_param("cmd", "setodattr"))
            .respond_with(ResponseTemplate::new(500).set_body_string("boom"))
            .mount(&server)
            .await;
        let settings = settings_with_camera(&server.uri());

        let plan_id = "f6a7b8c9d0e1";
        park(plan(plan_id, Some(crate::core::camera::now_epoch_f64())));

        let outcome = resolve("approve", plan_id, &settings).await;
        let (status, report, _) = resolution(&outcome);
        assert_eq!(status, "approved", "the decision was honoured; the write itself failed");
        let report = report.expect("the failure is reported, not raised");
        assert_eq!(report.get("ok"), Some(&json!(false)));
        assert_eq!(
            report.get("results"),
            Some(&json!([{"command": "odattr", "applied": false, "error": "Device returned HTTP 500"}])),
            "the failure names the refused write: {report}"
        );
        assert!(report.get("warning").is_some(), "a stopped plan is flagged as partial: {report}");
        assert!(report.get("verification").is_none(), "no verification after a failed write");

        // The write WAS attempted once — and the plan still resolved (the
        // user got an answer, not a dangling approval prompt).
        let writes = server
            .received_requests()
            .await
            .unwrap()
            .iter()
            .filter(|r| r.url.query().is_some_and(|q| q.contains("cmd=setodattr")))
            .count();
        assert_eq!(writes, 1, "the approved write was attempted exactly once");
        assert!(take(plan_id).is_none(), "a failed execution still resolves the plan");
    }
}
