//! Live approval flow against the real camera (manual, not part of
//! `cargo test`) — Phase 8 Step 7's live check, the Rust twin of the
//! Python graph-flow live treatment, run against the actual device:
//!
//!   1. read `mdattr`                       → the BEFORE baseline
//!   2. park the area-1 plan (`enable=1`)   ← the reference plan shape
//!   3. resolve("approve") → execute_plan   → the verified report
//!   4. read `mdattr` again                 → must equal BEFORE
//!   5. park a FRESH plan → resolve("reject") → no report, no execution
//!   6. read `mdattr` again                 → must still equal BEFORE
//!
//! The plan is constructed directly (deterministic, and a net-zero write on
//! this camera — area 1 is already enabled at s=80), instead of letting the
//! LLM propose it: propose→pause is already proven end-to-end against the
//! wiremock camera in Step 6, and everything from the gate onward —
//! `approvals::resolve` → `camera::execute_plan` → verify → reject path —
//! is the exact production path this check is meant to exercise.
//!
//! Usage (from `src-tauri`):
//!   cargo run --quiet --example live_camera_flow
//!
//! Exit codes: 0 = full flow verified · 1 = settings · 2 = no camera ·
//! 3 = a read failed · 4 = approve produced no verified report ·
//! 5 = state changed after approve · 6 = reject produced a report ·
//! 7 = state changed after reject (a rejection must not write).

use instar_wiki_agent_rust_lib::core::{
    approvals::{park, pending_from_tool_output, resolve, Resolution, ParkedPlan},
    camera,
    config,
    AgentState,
};
use serde_json::json;

/// One real GET of `mdattr` — the whole camera read path of the app.
async fn read_mdattr(settings: &config::Settings) -> String {
    camera::read_command(settings, "mdattr").await.unwrap_or_else(|e| {
        eprintln!("READ_FAIL: {e}");
        std::process::exit(3)
    })
}

/// The lines that differ between the two reads, if any.
fn diff(before: &str, after: &str) -> Vec<String> {
    before
        .lines()
        .zip(after.lines())
        .filter(|(b, a)| b != a)
        .map(|(b, _a)| b.to_owned())
        .chain(
            after.lines().skip(before.lines().count()).map(|l| l.to_owned()),
        )
        .chain(
            before.lines().skip(after.lines().count()).map(|l| l.to_owned()),
        )
        .collect()
}

#[tokio::main]
async fn main() {
    let settings = config::Settings::load().expect("settings load");
    if settings.device.is_none() {
        eprintln!("SKIP: no camera configured (set INSTAR_DEVICE_URL)");
        std::process::exit(2);
    }

    // ── 1. the BEFORE baseline ────────────────────────────────────────────
    let before = read_mdattr(&settings).await;
    println!("=== BEFORE ===\n{before}\n");

    // ── 2. park the reference plan (area 1, enable=1) ────────────────────
    // The exact plan shape the Python reference test proposes (test_camera.py
    // `test_graph_approve_flow_…`). `pending_from_tool_output` is the
    // production normalizer — the same gate the agent's proposal passes.
    fn now() -> f64 {
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .expect("the clock does not run backwards")
            .as_secs_f64()
    }

    let tool_output = json!({
        "ok": true,
        "status": "awaiting_user_approval",
        "plan": {
            "plan_id": "live01approve",
            "changes": [
                {"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}
            ],
            // the parity gate rejects plans without a usable timestamp —
            // production's `propose_device_changes` always stamps one
            "created_at": now()
        }
    });
    let plan = pending_from_tool_output(&tool_output)
        .expect("the reference plan shape is production-valid");
    park(ParkedPlan {
        plan: plan.clone(),
        state: AgentState::new("Live approval flow check (area 1)."),
    });
    println!("parked plan {} with {} change(s)", plan.plan_id, plan.changes.as_array().map(|a| a.len()).unwrap_or(0));

    // ── 3. the APPROVED path: the only write in this whole check ─────────
    let report = match resolve("approve", &plan.plan_id, &settings).await {
        Resolution::Final { status, report, .. } => {
            assert_eq!(status, "approved", "the approved plan must resolve approved");
            report.expect("the approved path always produces the actor's report")
        }
        Resolution::InvalidDecision => {
            eprintln!("FAIL: 'approve' is a valid decision");
            std::process::exit(4)
        }
    };
    println!("=== APPROVE REPORT ===\n{}\n", serde_json::to_string_pretty(&report).expect("our own report serializes"));
    if report.get("ok") != Some(&json!(true)) {
        eprintln!("FAIL: the approved plan did not report ok=true: {report}");
        std::process::exit(4)
    }
    let verified = report
        .get("verification")
        .and_then(|v| v.get("mdattr/1"))
        .and_then(|e| e.get("verified"))
        .and_then(serde_json::Value::as_bool);
    assert_eq!(verified, Some(true), "the read-back must verify area 1");

    // ── 4. state after approve — area 1 was already enabled, so unchanged ─
    let after_approve = read_mdattr(&settings).await;
    let changed = diff(&before, &after_approve);
    if !changed.is_empty() {
        eprintln!("FAIL (approve): camera state changed beyond the approved field:");
        for line in &changed {
            eprintln!("  {line}");
        }
        std::process::exit(5);
    }
    println!("=== AFTER APPROVE: state unchanged (net-zero write verified) ===\n");

    // ── 5. the REJECTED path: a fresh plan, decided reject ───────────────
    let tool_output = json!({
        "ok": true,
        "status": "awaiting_user_approval",
        "plan": {
            "plan_id": "live02reject",
            "changes": [
                {"command_id": "mdattr", "key": "1", "params": {"s": "70"}}
            ],
            "created_at": now()
        }
    });
    let plan2 = pending_from_tool_output(&tool_output)
        .expect("the reference plan shape is production-valid");
    park(ParkedPlan {
        plan: plan2.clone(),
        state: AgentState::new("Live approval flow check (reject path)."),
    });

    let outcome = match resolve("reject", &plan2.plan_id, &settings).await {
        Resolution::Final { status, report, .. } => (status.to_owned(), report),
        Resolution::InvalidDecision => {
            eprintln!("FAIL: 'reject' is a valid decision");
            std::process::exit(6)
        }
    };
    let (status, report) = outcome;
    assert_eq!(status, "rejected", "the rejected plan must resolve rejected");
    if report.is_some() {
        eprintln!("FAIL (reject): a rejection must not execute, got a report: {report:?}");
        std::process::exit(6);
    }
    println!("=== REJECT: resolved rejected, no report, nothing executed ===\n");

    // ── 6. state after reject — the rejection must not have written ──────
    let after_reject = read_mdattr(&settings).await;
    let changed = diff(&before, &after_reject);
    if !changed.is_empty() {
        eprintln!("FAIL (reject): camera state changed — a rejection must not write:");
        for line in &changed {
            eprintln!("  {line}");
        }
        std::process::exit(7);
    }
    println!("=== AFTER REJECT: state unchanged (no write on the reject path) ===");
    println!("LIVE_FLOW_OK");
}
