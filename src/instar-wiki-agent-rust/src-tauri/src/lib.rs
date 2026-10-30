//! Tauri shell for the INSTAR wiki agent (Phase 4 of the migration).
//!
//! * [`core`]   — the Tauri-free agent engine (agent.py port, unit-tested).
//! * [`commands`] — the only IPC surface: `stream_ask` + `open_url`.

pub mod commands;
pub mod core;

// Learn more about Tauri commands at https://tauri.app/develop/calling-rust/
#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    tauri::Builder::default()
        .plugin(tauri_plugin_opener::init())
        .manage(commands::RunGuard::default())
        .invoke_handler(tauri::generate_handler![
            commands::stream_ask,
            commands::resolve_approval,
            commands::open_url
        ])
        .run(tauri::generate_context!())
        .expect("error while running the tauri application");
}
