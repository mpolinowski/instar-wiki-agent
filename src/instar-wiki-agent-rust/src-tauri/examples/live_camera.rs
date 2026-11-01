//! Read-only live check against the configured camera (manual, not part of
//! `cargo test`).
//!
//! The Rust twin of `tests/test_camera.py::test_live_camera_read_only`:
//! exactly one real GET per command, the parsed state printed — no writes
//! can be reached from this example (it never touches `execute_plan`).
//! Exits non-zero with a clean message when no camera is configured or the
//! device refuses the read.
//!
//! Usage (from `src-tauri`):
//!   cargo run --quiet --example live_camera

use instar_wiki_agent_rust_lib::core::{camera, config};

#[tokio::main]
async fn main() {
    let settings = match config::Settings::load() {
        Ok(s) => s,
        Err(e) => {
            eprintln!("LIVE_CAM_FAIL: settings: {e}");
            std::process::exit(1);
        }
    };
    if settings.device.is_none() {
        eprintln!("LIVE_CAM_SKIP: no camera configured (set INSTAR_DEVICE_URL)");
        std::process::exit(2);
    }
    for command in ["odattr", "mdattr"] {
        match camera::read_command(&settings, command).await {
            Ok(body) => {
                println!("--- {command} ---");
                println!("{}", body.trim_end());
            }
            Err(e) => {
                eprintln!("LIVE_CAM_FAIL: {command}: {e}");
                std::process::exit(3);
            }
        }
    }
    println!("LIVE_CAM_OK");
}
