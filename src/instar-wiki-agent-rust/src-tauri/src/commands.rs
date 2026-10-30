//! The Tauri shell (plan Phase 4, steps 13–14): thin `#[tauri::command]`
//! wrappers over the Tauri-free core. Zero agent logic lives in this file —
//! `core::` never imports `tauri` and this module only maps IPC onto it
//! (plan §4.1 rule: the engine stays a plain, unit-testable library).
//!
//! * step 13 — `stream_ask(query, channel)`: spawn `Agent::run_stream` with
//!   a `Channel` sink; concurrent runs are rejected, never torn down.
//! * step 14 — `open_url`: cited wiki URLs open in the system browser via
//!   the opener plugin, never inside the webview.

use std::sync::{Arc, Mutex, PoisonError};

use tauri::{ipc::Channel, State};

use crate::core::agent::{Agent, AgentState, EventSink};
use crate::core::events::AgentEvent;
use crate::core::llm::LlmClient;

/// Command-level errors. Run-level failures (transport gone, malformed model
/// output) already travel to the UI as the terminal `error` *event* — these
/// cover failures to even start the run, which no event stream can see.
// `serde::Serialize` is a hard Tauri bound for async command error types
// (`impl<... E: Into<InvokeError>> ResultFutureKind for F` resolves `E` to
// `InvokeError` via `impl<T: Serialize> From<T> for InvokeError`).
#[derive(Debug, thiserror::Error, serde::Serialize)]
pub enum AgentError {
    /// A turn is already streaming. The in-flight run keeps going untouched.
    #[error("a query is already running; please wait for it to finish")]
    Busy,
    /// The spawned run died (cancelled/panicked) or its sink went away.
    #[error("transport error: {0}")]
    Transport(String),
    /// `open_url` target rejected before it reached the opener plugin.
    #[error("Refused: only http(s) URLs may be opened (got {0})")]
    Refused(String),
    /// Settings could not be loaded (missing/invalid environment). The
    /// message is verbatim Python's `get_settings()` startup error — the
    /// user must be able to act on it (copy `.env.example`, fill the keys).
    #[error("{0}")]
    Config(String),
}

/// The concurrent-run guard (plan step 13: "per-window
/// `Mutex<Option<AbortHandle>>`"). This app opens exactly one window
/// (`tauri.conf.json`), and the tauri 2.12 `Window` exposes no public id, so
/// a single slot has the *exact* intended per-window semantics here.
///
/// Why a token instead of an `AbortHandle`: the slot is released by the
/// *task* on completion, so the slot frees up even if the awaiting shell
/// (the JS caller) is destroyed mid-turn. An `AbortHandle` slot would keep
/// the (still-running) task forever busy-flagged in that case — or, if we
/// aborted it to free the slot, we'd kill a turn the user is reading.
/// Rejection-never-abort wins both ways.
#[derive(Default)]
struct RunSlot {
    active: Mutex<Option<Arc<()>>>,
}

impl RunSlot {
    fn claim(&self, mine: &Arc<()>) -> Result<(), AgentError> {
        let mut active = self.active.lock().unwrap_or_else(PoisonError::into_inner);
        if active.is_some() {
            return Err(AgentError::Busy);
        }
        *active = Some(mine.clone());
        Ok(())
    }

    /// Idempotent: both the task and (rarely) the caller may call this;
    /// whoever's token still matches releases, the other is a no-op.
    fn release(&self, mine: &Arc<()>) {
        let mut active = self.active.lock().unwrap_or_else(PoisonError::into_inner);
        if active.as_ref() == Some(mine) {
            *active = None;
        }
    }
}

/// Managed state handle for the run slot (cloned into the spawned task).
#[derive(Default, Clone)]
pub struct RunGuard(Arc<RunSlot>);

/// One streaming turn (plan step 13). JS contract, frozen in Phase 1
/// (`src/agent.ts`): `invoke("stream_ask", { query, channel })`.
///
/// Spawns the core `run_stream` on Tauri's tokio runtime and awaits
/// completion, so the JS `invoke` promise settles once the terminal
/// `done`/`error` event has been delivered. Progress travels **only** on the
/// channel — the resolved value is deliberately empty; the `done` event
/// already carries the full answer (protocol purity, plan §4.3).
/// `pub` is required: `#[tauri::command]` re-imports its hidden `__cmd__*`
/// macros with the function's own visibility, and `generate_handler!` in
/// `lib.rs` resolves them through that import.
#[tauri::command]
pub async fn stream_ask(
    query: String,
    channel: Channel<AgentEvent>,
    guard: State<'_, RunGuard>,
) -> Result<String, AgentError> {
    // Settings are loaded per call — the Python app reads them at startup
    // (`get_settings()`); doing it here keeps the core Tauri-free and means
    // a broken `.env` fails the call with the verbatim Python error instead
    // of silently running camera-less. Checked before the slot is claimed,
    // so a bad config never shows up as "busy".
    let settings = match crate::core::config::Settings::load() {
        Ok(settings) => settings,
        Err(error) => return Err(AgentError::Config(error.message)),
    };

    let slot = guard.0.clone();
    let mine = Arc::new(());
    slot.claim(&mine)?; // Busy while a turn is in flight; that run keeps going

    // The task and the awaiting caller both need the slot/token to release —
    // both are cheap `Arc` clones of the same mutex.
    let task_slot = slot.clone();
    let task_mine = mine.clone();
    let join = tauri::async_runtime::spawn(async move {
        let outcome = Agent::with_settings(LlmClient::default(), settings)
            .run_stream(AgentState::new(query), &mut ChannelSink(channel))
            .await;
        // Release even if the awaiting shell is gone (see `RunSlot` docs).
        task_slot.release(&task_mine);
        outcome
    });

    // `tauri::async_runtime::spawn` wraps tokio's handle: its `await` yields
    // `Result<Result<(), String>, tauri::Error>`, and `tauri::Error` has no
    // `is_cancelled()` — its Display (via the wrapped JoinError) covers it.
    let outcome = match join.await {
        Ok(outcome) => outcome,
        Err(err) => Err(format!("run failed: {err}")),
    };
    slot.release(&mine);

    match outcome {
        Ok(()) => Ok(String::new()),
        Err(e) => Err(AgentError::Transport(e)),
    }
}

/// Cited wiki URLs open in the system browser (plan step 14 — never inside
/// the webview). The webview is the only caller and is not a place we trust
/// with arbitrary URL schemes, so anything that is not http(s) is refused
/// before it ever reaches the opener plugin.
// `pub` for the same cross-module macro reason as `stream_ask`.
#[tauri::command]
pub fn open_url(url: String) -> Result<(), AgentError> {
    if !url.starts_with("https://") && !url.starts_with("http://") {
        return Err(AgentError::Refused(url));
    }
    tauri_plugin_opener::open_url(url.as_str(), None::<&str>)
        .map_err(|e| AgentError::Transport(e.to_string()))
}

/// Maps the core's sync [`EventSink`] onto the Tauri [`Channel`] — the wire
/// end of the frozen `AgentEvent` protocol (Phase 3).
struct ChannelSink(Channel<AgentEvent>);

impl EventSink for ChannelSink {
    fn send(&mut self, event: AgentEvent) -> Result<(), String> {
        self.0
            .send(event)
            .map_err(|e| format!("channel send failed: {e}"))
    }
}

/// One approval decision (Phase 8, Step 4) — `invoke("resolve_approval",
/// { planId, decision, channel })`.
///
/// This is the ONLY IPC path that can reach `camera::execute_plan`; the LLM
/// has no tool that writes (parity: `actor_node` is a graph node, not a
/// bound tool — the model literally cannot trigger a device write).
///
/// The command runs the core gate cluster (`approvals::resolve`), and then:
/// * `InvalidDecision` → terminal `error` event with the exact Python
///   `resume_query` text; the paused run stays parked (the decision never
///   touched the store).
/// * no paused run under that id → terminal `error` event (structured,
///   actionable) — nothing to continue, nothing to write.
/// * decided (approved / rejected / expired) → the same event protocol as a
///   turn: `status` (`executing` | `rejecting`) → `token*` → terminal
///   `done` — or `approval` again, if the model proposes a NEW plan while
///   narrating (parity: `resume_query` can end in `("approval", payload)`).
/// The approved path feeds the actor's report to the model FIRST, as the
/// ground-truth user message (`_finish_actor`), so the narration reports
/// the actual outcome instead of guessing it.
#[tauri::command]
pub async fn resolve_approval(
    plan_id: String,
    decision: String,
    channel: Channel<AgentEvent>,
    guard: State<'_, RunGuard>,
) -> Result<String, AgentError> {
    // Same per-call settings load as `stream_ask` (broken `.env` → the
    // verbatim Python startup error, not a camera-less mystery).
    let settings = match crate::core::config::Settings::load() {
        Ok(settings) => settings,
        Err(error) => return Err(AgentError::Config(error.message)),
    };

    let slot = guard.0.clone();
    let mine = Arc::new(());
    slot.claim(&mine)?; // one run at a time — a parked run AND its resume share the slot
    let task_slot = slot.clone();
    let task_mine = mine.clone();
    let spawn_settings = settings.clone();
    let join = tauri::async_runtime::spawn(async move {
        let outcome = resolve_approval_run(&plan_id, &decision, &spawn_settings, &mut ChannelSink(channel)).await;
        task_slot.release(&task_mine);
        outcome
    });

    let outcome = match join.await {
        Ok(outcome) => outcome,
        Err(err) => Err(format!("resolve failed: {err}")),
    };
    slot.release(&mine);

    match outcome {
        Ok(()) => Ok(String::new()),
        Err(e) => Err(AgentError::Transport(e)),
    }
}

/// The core of `resolve_approval` — kept free of the slot bookkeeping so the
/// decision flow reads top to bottom (gates → ground truth → narration).
async fn resolve_approval_run(
    plan_id: &str,
    decision: &str,
    settings: &crate::core::config::Settings,
    sink: &mut ChannelSink,
) -> Result<(), String> {
    match crate::core::approvals::resolve(decision, plan_id, settings).await {
        // `resume_query`'s first gate — exact Python text; nothing consumed.
        crate::core::approvals::Resolution::InvalidDecision => {
            let _ = sink.send(AgentEvent::Error { text: "decision must be 'approve' or 'reject'".into() });
            Ok(())
        }
        // No paused run under this id (already decided, or never proposed):
        // a structured failure to the UI — there is no state to continue a
        // narration from, and the slot was not consumed by a plan we owned.
        crate::core::approvals::Resolution::Final { status: _, state: None, .. } => {
            let _ = sink.send(AgentEvent::Error {
                text: format!("No plan with id '{plan_id}' is awaiting approval (it may already have been decided or expired)."),
            });
            Ok(())
        }
        crate::core::approvals::Resolution::Final { status, report, state: Some(mut state) } => {
            // `resume_query`'s status cue, BEFORE the narration — the exact
            // mapping: approve → "executing", reject/expire → "rejecting".
            let cue = if status == "approved" {
                crate::core::events::StatusKind::Executing
            } else {
                crate::core::events::StatusKind::Rejecting
            };
            if !sink.send(AgentEvent::Status { code: cue }).is_ok() {
                return Ok(()); // sink is gone — abort
            }

            // `_finish_actor`: on the approved path the execution report is
            // handed to the model as a ground-truth user message so the
            // narration reports the ACTUAL outcome (never a guess).
            if let Some(report) = report {
                state.messages.push(crate::core::messages::Message::user(format!(
                    "Device execution result (ground truth - report the actual outcome accurately to the user): {}",
                    serde_json::to_string(&report).expect("JSON values serialize")
                )));
            }

            // Continue the paused turn from its own state — no re-evaluation,
            // exactly `resume_query` continuing the checkpoint. If the model
            // proposes another plan while narrating, `finish_turn` ends the
            // turn with a fresh `approval` event (parity: resume can end in
            // `("approval", payload)`).
            Agent::with_settings(LlmClient::default(), settings.clone())
                .finish_turn(state, sink)
                .await
        }
    }
}
