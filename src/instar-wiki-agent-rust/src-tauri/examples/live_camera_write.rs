//! LIVE WRITE CHECK (diagnostic, manual — NOT part of `cargo test`).
//!
//! Runs the EXACT production path — `park` → `resolve("approve")` →
//! `camera::execute_plan` → read-back verify — against the real camera, with
//! a REAL value change (area 4, enable 1 → 0). This is the scenario the
//! net-zero `live_camera_flow` never actually exercised.
//!
//! Usage (from `src-tauri`, env from the repo .env):
//!   cargo run --quiet --example live_camera_write
//!
//! Exit codes: 0 = write verified · 2 = no camera · 3 = read failed ·
//! 4 = approved path produced no verified report · 5 = state mismatch.

use instar_wiki_agent_rust_lib::core::{
    approvals::{park, pending_from_tool_output, resolve, Resolution, ParkedPlan},
    camera,
    config,
    AgentState,
};
use serde_json::json;

fn main() -> ! {
    tokio::runtime::Runtime::new().expect("runtime").block_on(async {
        let settings = match config::Settings::load() {
            Ok(s) => s,
            Err(e) => {
                eprintln!("FAIL: settings: {e}");
                std::process::exit(1)
            }
        };
        if settings.device.is_none() {
            eprintln!("SKIP: no camera configured (set INSTAR_DEVICE_URL)");
            std::process::exit(2)
        }

        let before = camera::read_command(&settings, "mdattr")
            .await
            .unwrap_or_else(|e| {
                eprintln!("READ_FAIL: {e}");
                std::process::exit(3)
            });
        println!("=== BEFORE ===\n{before}\n");

        let now = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .expect("clock")
            .as_secs_f64();
        let plan = pending_from_tool_output(&json!({
            "ok": true,
            "status": "awaiting_user_approval",
            "plan": {
                "plan_id": "livewrite4",
                "changes": [
                    {"command_id": "mdattr", "key": "4", "params": {"enable": "0"}}
                ],
                "created_at": now
            }
        }))
        .expect("production-valid plan shape");
        park(ParkedPlan { plan: plan.clone(), state: AgentState::new("live write check (area 4).") });

        let report = match resolve("approve", &plan.plan_id, &settings).await {
            Resolution::Final { status, report, .. } => {
                assert_eq!(status, "approved");
                report.expect("approved path produces a report")
            }
            Resolution::InvalidDecision => {
                eprintln!("FAIL: 'approve' is valid");
                std::process::exit(4)
            }
        };
        println!("=== APPROVE REPORT ===\n{}\n", serde_json::to_string_pretty(&report).expect("serializes"));
        if report.get("ok") != Some(&json!(true)) {
            eprintln!("FAIL: approved plan not verified: {report}");
            std::process::exit(4)
        }

        let after = camera::read_command(&settings, "mdattr")
            .await
            .unwrap_or_else(|e| {
                eprintln!("READ_FAIL: {e}");
                std::process::exit(3)
            });
        println!("=== AFTER ===\n{after}\n");
        if !after.lines().any(|l| l.trim() == r#"enable[4]="0";"#) {
            eprintln!("FAIL: area 4 did not stick");
            std::process::exit(5)
        }
        if before.lines().filter(|l| l.contains("enable[")).count()
            != after.lines().filter(|l| l.contains("enable[")).count()
        {
            eprintln!("FAIL: area count changed");
            std::process::exit(5)
        }
        // exactly area 4's enable line may differ
        let diffs = before.lines().zip(after.lines()).filter(|(b, a)| b != a).count();
        println!("DIFFERING_LINES={diffs}");
        println!("LIVE_WRITE_OK");
        std::process::exit(0)
    })
}
