//! The ReAct loop, hand-rolled (Phase 1 decision, rust_migration.md §9.1) —
//! the Python graph uses exactly: 3 node calls, 1 conditional edge, message
//! accumulation, node-tagged streaming (plan §3.1.5).
//!
//! ```text
//! evaluator ──▶ loop { agent-step; if tool_calls { tool-step; continue } break }
//! ```
//!
//! Python mapping (agent.py):
//!
//! * `run_evaluator` ← `evaluator_node` (structured output via the
//!   `set_language` tool + `tool_choice: "required"`; derived endpoints)
//! * `agent_step`    ← `agent_node` (one streamed call, fresh system prompt,
//!   per-invocation tool schemas, chunks aggregated back to one message)
//! * `run_tool`      ← `tool_node` (one ToolMessage per call, echoing
//!   `tool_call_id`; failures returned to the model, loop keeps going)
//! * `run_loop`      ← the loop node + `route_after_agent` conditional edge
//! * `run_stream`    ← the public `stream_query` event protocol
//!
//! `run_evaluator` / `run_loop` are exposed deliberately: like LangGraph's
//! nodes, each works on explicit state, so tests can drive the loop with
//! pre-decided endpoints (mock ES/wiki servers) instead of a live LLM.

use futures_util::StreamExt;
use serde_json::{json, Value};

use crate::core::config;
use crate::core::events::{AgentEvent, StatusKind};
use crate::core::llm::{LlmClient, LlmError};
use crate::core::messages::{Message, Role, ToolCall, ToolCallFunction};
use crate::core::tools::{ScrapeTool, SearchTool, TOOL_CALL_FAILED_PREFIX, TOOL_NOT_FOUND_PREFIX};

/// The evaluator's decision — the language is the single source of truth and
/// the wiki endpoints derive from it (§4.3).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Evaluation {
    pub german: bool,
    pub wiki_base: String,
    pub wiki_api: String,
}

/// How many times the evaluator re-asks before falling back. The local model
/// occasionally omits the tool call entirely (documented quirk, Phase 0
/// report) — retrying is cheap; the final fallback (English endpoints, the
/// Python "else" branch) keeps the turn alive instead of crashing.
const EVALUATOR_MAX_ATTEMPTS: u32 = 3;

/// Event sink the engine pushes to as it runs. Sync on purpose: the Tauri
/// `Channel` send and a test `Vec`/`mpsc` send are both sync. A `None -> err`
/// return aborts the run (e.g. the UI closed its end of the channel).
pub trait EventSink: Send {
    fn send(&mut self, event: AgentEvent) -> Result<(), String>;
}

/// A sink into a `Vec` — used by core unit tests to assert the exact event
/// sequence (plan §3.1.7 / Phase 6 step 21).
#[derive(Default)]
pub struct VecSink {
    pub events: Vec<AgentEvent>,
}

impl EventSink for VecSink {
    fn send(&mut self, event: AgentEvent) -> Result<(), String> {
        self.events.push(event);
        Ok(())
    }
}

/// The shared graph state — LangGraph's `graph_schema` + message accumulation
/// in one struct (the loop mutates `messages` as it progresses).
#[derive(Debug, Clone)]
pub struct AgentState {
    /// The raw user question (kept for the evaluator + prompt parity).
    pub query: String,
    /// Accumulated LangChain-style messages (parity with `state["messages"]`).
    pub messages: Vec<Message>,
    /// The evaluator's language decision (single source of truth, §4.3).
    pub german: bool,
    /// Per-invocation tool binding: the search endpoints the evaluator picked.
    pub search: SearchTool,
    /// A validated camera plan captured by `run_tool` (parity: LangGraph's
    /// `pending_plan` state key + the `tool_node` capture block) — set by a
    /// successful `propose_device_changes`, consumed once by `run_stream`
    /// which parks it and emits the terminal `approval` event. Nothing is
    /// written from anywhere in the loop.
    pub pending_plan: Option<crate::core::approvals::PendingPlan>,
}

impl AgentState {
    /// The initial state for one turn (parity with `_initial_state`):
    /// the raw query plus the user message.
    #[must_use]
    pub fn new(query: impl Into<String>) -> Self {
        let query = query.into();
        Self {
            messages: vec![Message::user(query.clone())],
            query,
            german: false,
            search: SearchTool::new("", ""),
            pending_plan: None,
        }
    }
}

/// The agent engine (all agent logic, Tauri-free).
pub struct Agent {
    pub llm: LlmClient,
    /// Runtime settings — the camera section gates the device tools and
    /// `max_response_length` caps their payloads. The Tauri shell loads it
    /// from the environment (parity: `get_settings()`); core tests build it
    /// by hand, defaulting to a camera-less build — exactly what the app is
    /// when `INSTAR_DEVICE_URL` is unset, and the state the camera tools
    /// must report instead of crashing.
    pub settings: config::Settings,
}

impl Agent {
    #[must_use]
    pub fn new(llm: LlmClient) -> Self {
        Self::with_settings(llm, config::Settings::default())
    }

    /// Explicit settings — camera tests point `device.base_url` at wiremock.
    #[must_use]
    pub fn with_settings(llm: LlmClient, settings: config::Settings) -> Self {
        Self { llm, settings }
    }

    /// Entry point for one `stream_query(query)` turn: yields the full event
    /// protocol — `status*` → `token*` → `done` | `approval` | `error` —
    /// exactly like the Python API (plan §3.1.7).
    ///
    /// `Ok(())` is returned even on a failed turn: the failure is delivered
    /// as the terminal `error` *event*, mirroring Python's generator, which
    /// yields `("error", …)` instead of raising.
    pub async fn run_stream<S: EventSink>(&self, mut state: AgentState, sink: &mut S) -> Result<(), String> {
        if !emit(sink, AgentEvent::Status { code: StatusKind::Thinking })? {
            return Ok(()); // sink is gone — abort
        }

        // Runs exactly once, before the loop; invisible to the event stream
        // (parity: only agent-node events are surfaced).
        let evaluation = match self.run_evaluator(&state.query).await {
            Ok(eval) => eval,
            Err(e) => {
                let _ = emit(sink, AgentEvent::Error { text: e.to_string() });
                return Ok(());
            }
        };
        // The derived endpoints + language are the state for all later steps.
        state.german = evaluation.german;
        state.search = SearchTool::new(evaluation.wiki_api, evaluation.wiki_base);

        self.finish_turn(state, sink).await
    }

    /// The shared turn tail — the ReAct loop + the approval pause. Used by
    /// `run_stream` (a fresh turn, after the evaluator) and by the
    /// `resolve_approval` resume path (Step 4 — no evaluator: `resume_query`
    /// continues the paused graph, and the language is already baked into
    /// the parked state).
    ///
    /// A captured `propose_device_changes` plan ends the turn with the
    /// terminal `approval` event (parity: `route_after_agent` →
    /// `approval_node` → `interrupt()`): parked — plan AND live state — for
    /// `resolve_approval` instead of `done`. Nothing has been written; the
    /// store is the last stop between proposal and execution.
    pub async fn finish_turn<S: EventSink>(&self, mut state: AgentState, sink: &mut S) -> Result<(), String> {
        match self.run_loop(&mut state, sink).await {
            Ok(full) => {
                // Loop ended WITH a validated camera plan: park it for
                // `resolve_approval` and terminate with `approval` instead of
                // `done`. Nothing has been written.
                if let Some(plan) = state.pending_plan.take() {
                    crate::core::approvals::park(crate::core::approvals::ParkedPlan { state, plan: plan.clone() });
                    let _ = emit(
                        sink,
                        AgentEvent::Approval {
                            plan_id: plan.plan_id,
                            changes: plan.changes,
                            // Parity: Python's interrupt payload carries
                            // `settings.max_plan_age_seconds` verbatim.
                            expires_in_seconds: self.settings.max_plan_age_seconds as i64,
                        },
                    );
                    return Ok(());
                }
                let _ = emit(sink, AgentEvent::Done { text: full });
            }
            Err(desc) => {
                let _ = emit(sink, AgentEvent::Error { text: desc });
            }
        }
        Ok(())
    }

    /// `evaluator_node` — detect the query's language via a forced tool call.
    ///
    /// Uses tool calling + `tool_choice: "required"` (exactly what the Phase 0
    /// live check verified against local Ollama) instead of the Python
    /// `with_structured_output` wrapper — same mechanism underneath.
    ///
    /// Each attempt accepts BOTH answer shapes (parity: `evaluator_node` +
    /// `_language_from_text`): a tool call validated against the schema, or a
    /// parseable 'de'/'en' in the reply text — with the current qwen build the
    /// model answers as plain text instead of calling the tool, so the text
    /// fallback is the common case at `EVALUATOR_TEMPERATURE` (0.0).
    ///
    /// After `EVALUATOR_MAX_ATTEMPTS` without a usable decision, the exact
    /// Python `RuntimeError` message is returned (surfaced as an `error`
    /// event) — the user must be able to act on it.
    pub async fn run_evaluator(&self, query: &str) -> Result<Evaluation, LlmError> {
        let tools = vec![evaluator_tool_schema()];
        let messages = vec![Message::system(config::EVALUATOR_SYSTEM_PROMPT), Message::user(query)];

        let mut transport_err: Option<LlmError> = None;
        for _ in 0..EVALUATOR_MAX_ATTEMPTS {
            match self.llm.complete(&messages, Some(tools.clone()), Some("required")).await {
                Ok(result) => {
                    // Tool calls first (parity: `_evaluation_from_tool_calls`
                    // tries every call), then the text of the reply.
                    let german = result
                        .tool_calls
                        .iter()
                        .find_map(|call| {
                            (call.name == "set_language")
                                .then(|| serde_json::from_str::<Value>(&call.arguments).ok())
                                .flatten()
                                .and_then(|args| parse_language_decision(&args))
                        })
                        .or_else(|| result.content.as_deref().and_then(language_from_text));
                    if let Some(german) = german {
                        let (wiki_base, wiki_api) = config::endpoints_for_german(german);
                        return Ok(Evaluation { german, wiki_base, wiki_api });
                    }
                    // No usable decision on this attempt — re-ask.
                }
                Err(e) => {
                    transport_err = Some(e);
                    break;
                }
            }
        }

        if let Some(e) = transport_err {
            return Err(e);
        }
        Err(LlmError::Exhausted(
            "The language-evaluation step did not return a usable result after 3 attempts (no tool call and no parseable 'de'/'en' text). Check the LLM endpoint and model.".into(),
        ))
    }

    /// The ReAct loop — `agent_node` + `tool_node` + `route_after_agent`.
    /// Returns the accumulated answer text (the `done` payload). A transport
    /// failure mid-loop is returned as `Err` (the caller turns it into the
    /// `error` event); tool-level failures are *not* errors — they are
    /// returned to the model as strings, exactly like Python's `tool_node`.
    pub async fn run_loop<S: EventSink>(&self, state: &mut AgentState, sink: &mut S) -> Result<String, String> {
        let mut full = String::new();
        loop {
            let message = self.agent_step(state, sink, &mut full).await?;
            state.messages.push(message);

            let Some(calls) = state.messages.last().and_then(|m| m.tool_calls.clone()) else {
                return Ok(full); // route_after_agent → END
            };
            for call in calls {
                let output = self.run_tool(state, &call).await;
                // One ToolMessage per call, echoing its tool_call_id (§4.3).
                state.messages.push(Message::tool(&call.function.name, &call.id, output));
            }
        }
    }

    /// `agent_node` — one streamed model call. Visible text chunks become
    /// `token` events; chunks that look like tool decisions (no text) become
    /// `search` status events — the exact `_chunk_looks_like_tool_decision`
    /// rule. The stream is aggregated back into a single assistant message
    /// for state (parity with `_aggregate`).
    async fn agent_step<S: EventSink>(
        &self,
        state: &AgentState,
        sink: &mut S,
        full: &mut String,
    ) -> Result<Message, String> {
        // Fresh system prompt per call (parity with `_system_prompt(state)`).
        let mut messages = Vec::with_capacity(state.messages.len() + 1);
        messages.push(Message::system(config::system_prompt(state.german)));
        messages.extend(state.messages.iter().cloned());
        // Per-invocation tool binding (§4.3): the search tool carries the
        // evaluator's endpoints; the schemas shown to the model never do.
        let tools = vec![
            SearchTool::schema(),
            ScrapeTool::schema(),
            search_codebase_schema(),
            get_code_context_schema(),
            investigate_device_schema(),
            propose_device_changes_schema(),
        ];

        let mut stream = self
            .llm
            .stream(&messages, Some(tools))
            .await
            .map_err(|e| e.to_string())?;

        let mut content = String::new();
        let mut fragments: Vec<Option<ToolCallFragment>> = Vec::new();
        while let Some(item) = stream.next().await {
            let chunk = match item {
                Ok(c) => c,
                Err(e) => return Err(e.to_string()),
            };
            let Some(choice) = chunk.choices.into_iter().next() else {
                continue;
            };
            let delta = choice.delta;

            let text = delta.content.as_ref().and_then(Value::as_str).map(str::to_owned);
            let tool_calls = delta.tool_calls.unwrap_or_default();

            // Visible answer text → token event + accumulation in the message
            // (`content`) and in the run's `done` payload (`full`).
            if let Some(ref t) = text {
                if !t.is_empty() {
                    if !emit(sink, AgentEvent::Token { text: t.clone() })? {
                        return Err("event sink closed".to_owned());
                    }
                    content.push_str(t);
                    full.push_str(t);
                }
            }

            // Reassemble tool-call fragments by index (risk 2: argument JSON
            // arrives as string fragments across deltas; parsed only after
            // the stream is fully assembled).
            for tc in &tool_calls {
                let idx = tc.index.unwrap_or(0) as usize;
                while fragments.len() <= idx {
                    fragments.push(None);
                }
                let slot = fragments[idx].get_or_insert_default();
                if let Some(id) = &tc.id {
                    slot.id = id.clone();
                }
                let f = match &tc.function {
                    Some(f) => f,
                    None => continue,
                };
                if let Some(name) = &f.name {
                    slot.name.push_str(name);
                }
                if let Some(args) = &f.arguments {
                    slot.args.push_str(args);
                }
            }

            // `("status", "search")` for tool-decision chunks with no text —
            // exactly `_chunk_looks_like_tool_decision(msg) and not _chunk_text(msg)`.
            if !tool_calls.is_empty() && text.is_none_or(|t| t.is_empty()) {
                if !emit(sink, AgentEvent::Status { code: StatusKind::Search })? {
                    return Err("event sink closed".to_owned());
                }
            }
        }

        let calls: Vec<ToolCall> = fragments
            .into_iter()
            .flatten()
            .map(|f| ToolCall {
                id: f.id,
                call_type: Some("function".to_owned()),
                function: ToolCallFunction {
                    name: f.name,
                    arguments: if f.args.is_empty() { "{}".to_owned() } else { f.args },
                },
            })
            .collect();

        if calls.is_empty() {
            Ok(Message::assistant(content))
        } else {
            // Echoed back to the model: content is optional on a tool-call
            // decision (an empty one serializes as null).
            Ok(Message {
                role: Role::Assistant,
                content: if content.is_empty() { None } else { Some(content) },
                tool_calls: Some(calls),
                tool_call_id: None,
                name: None,
            })
        }
    }

    /// `tool_node` — dispatch one tool call. Tool-level failures come back as
    /// the exact Python error strings and do NOT end the run: they are
    /// delivered to the model as the call's result (loop keeps going).
    ///
    /// `propose_device_changes` is different: a successful proposal captures
    /// the plan into `state.pending_plan` (parity: `tool_node`'s capture
    /// block) and `run_stream` ends the turn with the `approval` event.
    async fn run_tool(&self, state: &mut AgentState, call: &ToolCall) -> String {
        // The model's arguments is a JSON object string (raw, per risk 2).
        // Invalid JSON → `Tool call failed: …` (parity: LangChain's parsed
        // `dict(args)` raises inside `tool_node`'s try/except).
        let arguments: Value = match serde_json::from_str::<Value>(&call.function.arguments) {
            Ok(v) if v.is_object() => v,
            Ok(_) => return format!("{TOOL_CALL_FAILED_PREFIX}arguments must be a JSON object"),
            Err(e) => return format!("{TOOL_CALL_FAILED_PREFIX}{e}"),
        };

        match call.function.name.as_str() {
            "search_instar_wiki" => match arguments.get("query").and_then(Value::as_str) {
                Some(_) => state.search.invoke(&arguments).await,
                None => format!("{TOOL_CALL_FAILED_PREFIX}missing 'query' argument"),
            },
            "scrape_wiki_page" => match arguments.get("url").and_then(Value::as_str) {
                Some(url) => ScrapeTool::invoke(url).await,
                None => format!("{TOOL_CALL_FAILED_PREFIX}missing 'url' argument"),
            },
            "investigate_device" => match arguments.get("command_id").and_then(Value::as_str) {
                Some(command_id) => self.investigate_device(command_id).await,
                None => format!("{TOOL_CALL_FAILED_PREFIX}missing 'command_id' argument"),
            },
            "propose_device_changes" => match arguments.get("changes_json").and_then(Value::as_str) {
                Some(changes_json) => {
                    let output = self.propose_device_changes(changes_json);
                    // `tool_node` capture: ONLY an ok+awaiting plan parks —
                    // the same defensive shape check as Python.
                    if let Ok(parsed) = serde_json::from_str::<Value>(&output) {
                        if let Some(plan) = crate::core::approvals::pending_from_tool_output(&parsed) {
                            state.pending_plan = Some(plan);
                        }
                    }
                    output
                }
                None => format!("{TOOL_CALL_FAILED_PREFIX}missing 'changes_json' argument"),
            },
            "search_codebase" => match arguments.get("query").and_then(Value::as_str) {
                Some(query) => {
                    // `limit: int = 5` — absent/invalid falls back to the Python
                    // default exactly like the `@tool` signature does.
                    let limit = arguments.get("limit").and_then(Value::as_i64).unwrap_or(5);
                    self.search_codebase(query, limit).await
                }
                None => format!("{TOOL_CALL_FAILED_PREFIX}missing 'query' argument"),
            },
            "get_code_context" => match arguments.get("source").and_then(Value::as_str) {
                Some(source) => {
                    // `chunk_index: int = 0` (a REAL 0, not "missing").
                    let chunk_index = arguments.get("chunk_index").and_then(Value::as_i64).unwrap_or(0);
                    self.get_code_context(source, chunk_index)
                }
                None => format!("{TOOL_CALL_FAILED_PREFIX}missing 'source' argument"),
            },
            other => format!("{TOOL_NOT_FOUND_PREFIX}{other}"),
        }
    }

    /// `investigate_device` (parity: `agent.py::investigate_device`) — read
    /// ONE camera setting. The only traffic is a single GET
    /// (`camera::current_state`); no tool has a write path, so the model
    /// physically cannot change a setting (writes happen in the approval
    /// actor, Step 4, gated by the user).
    ///
    /// Exact parity (Python source order, payloads, strings):
    /// unknown id        → `{"ok": false, "error": "Unknown command id. Available: …"}`
    /// camera unconfigured → `{"ok": false, "error": <NO_CAMERA_MESSAGE>}`
    /// read failed       → `{"ok": false, "command_id": …, "error": <str(exc)>}`
    /// success           → `{"ok": true, "command_id": …}` + `key_field` +
    ///                     `groups` (group scope) or `fields` (flat), char-
    ///                     sliced to `max_response_length` like
    ///                     `json.dumps(payload)[:n]`.
    pub async fn investigate_device(&self, command_id: &str) -> String {
        // Unknown id is checked FIRST — like the Python tool — so an
        // unconfigured camera still learns which ids exist.
        let Some(command) = crate::core::commands::by_id(command_id) else {
            let known = crate::core::commands::all()
                .iter()
                .map(|c| c.id.as_str())
                .collect::<std::collections::BTreeSet<_>>()
                .into_iter()
                .collect::<Vec<_>>()
                .join(", ");
            return tool_payload(&json!({"ok": false, "error": format!("Unknown command id. Available: {known}")}));
        };
        if self
            .settings
            .device
            .as_ref()
            .is_none_or(|device| !device.configured())
        {
            return tool_payload(&json!({"ok": false, "error": config::NO_CAMERA_MESSAGE}));
        }

        let state = match crate::core::camera::current_state(&self.settings, command_id).await {
            Ok(state) => state,
            Err(error) => {
                return tool_payload(&json!({"ok": false, "command_id": command_id, "error": error}))
            }
        };

        let mut payload = json!({"ok": true, "command_id": command_id});
        if command.scope == crate::core::commands::Scope::Group {
            payload["key_field"] = Value::String(command.key_field.clone().unwrap_or_default());
            // Parity: `[{"key": k, **fields} for k, fields in sorted(
            // groups.items(), key=lambda kv: (kv[0].isdigit(), int(...)…, kv[0]))]`
            // — non-numeric keys first (alphabetical), then numeric keys in
            // ascending integer order, so an area "2" sorts before "10" —
            // which a plain lexicographic sort would get backwards.
            let groups = state.get("groups").and_then(Value::as_object).cloned().unwrap_or_default();
            let mut keys = groups.keys().cloned().collect::<Vec<_>>();
            keys.sort_by(|a, b| group_key_order(a, b));
            let entries = keys
                .iter()
                .map(|key| {
                    let mut entry = serde_json::Map::new();
                    entry.insert("key".to_owned(), Value::String(key.clone()));
                    if let Some(Value::Object(fields)) = groups.get(key.as_str()) {
                        for (field, value) in fields {
                            entry.insert(field.clone(), value.clone());
                        }
                    }
                    Value::Object(entry)
                })
                .collect();
            payload["groups"] = Value::Array(entries);
        } else {
            payload["fields"] = state.get("fields").cloned().unwrap_or_else(|| Value::Object(serde_json::Map::new()));
        }

        // Parity: `json.dumps(payload, ensure_ascii=False)[: settings.max_response_length]`
        // — a *character* slice of the serialized payload (not bytes).
        let serialized = serde_json::to_string(&payload).expect("built-in JSON values serialize");
        serialized.chars().take(self.settings.max_response_length).collect()
    }

    /// `search_codebase` (parity: `agent.py::search_codebase`) — stage 1 of
    /// codebase RAG. Ranks the annotated object-detection source against the
    /// query and hands back the top `limit` hit summaries. What the model
    /// reads back (`codebase::search_code` already returns the hit objects):
    /// * search error   → `{"ok": false, "error": …}` (compact)
    /// * zero hits      → `No code sections found for: {query}` (plain)
    /// * hits           → `{"ok": true, "results": […]}` (pretty, indent=2)
    pub async fn search_codebase(&self, query: &str, limit: i64) -> String {
        match crate::core::codebase::search_code(&self.settings, query, limit).await {
            Err(err) => tool_error(&err.to_string()),
            Ok(hits) if hits.is_empty() => format!("No code sections found for: {query}"),
            Ok(hits) => {
                // `json.dumps({"ok": True, "results": hits}, ensure_ascii=False, indent=2)`.
                serde_json::to_string_pretty(&json!({ "ok": true, "results": hits }))
                    .expect("built-in JSON values serialize")
            }
        }
    }

    /// `get_code_context` (parity: `agent.py::get_code_context`) — stage 2:
    /// the FULL code behind one stage-1 hit. Mirrors the Python wrapper —
    /// the success path returns the raw context string (NOT JSON), while a
    /// lookup/read failure is the compact `{"ok": false, "error": …}`.
    pub fn get_code_context(&self, source: &str, chunk_index: i64) -> String {
        match crate::core::codebase::get_code_context(&self.settings, source, chunk_index) {
            Ok(ctx) => ctx,
            Err(err) => tool_error(&err.to_string()),
        }
    }

    /// `propose_device_changes` (parity: `agent.py::propose_device_changes`)
    /// — validate a change plan and hand it back for user approval.
    ///
    /// This NEVER writes. The exact Python check order (each short-circuits
    /// with its own error string):
    /// 1. no camera configured   → `{"ok": false, "error": <NO_CAMERA_MESSAGE>}`
    /// 2. `changes_json` invalid JSON → `changes_json is not valid JSON: …`
    /// 3. `validate_changes`      → the registry's own `ValueError` text
    /// 4. success                 → `{"ok": true, "status":
    ///    "awaiting_user_approval", "plan": {plan_id, changes, created_at},
    ///    "message": "No device changes have been made. …"}` — key order
    ///    pinned by Python's dict literal (serde `preserve_order`).
    pub fn propose_device_changes(&self, changes_json: &str) -> String {
        if self
            .settings
            .device
            .as_ref()
            .is_none_or(|device| !device.configured())
        {
            return tool_payload(&json!({"ok": false, "error": config::NO_CAMERA_MESSAGE}));
        }

        let changes: Value = match serde_json::from_str(changes_json) {
            Ok(v) => v,
            Err(e) => return tool_payload(&json!({"ok": false, "error": format!("changes_json is not valid JSON: {e}")})),
        };

        let validated = match crate::core::commands::validate_changes(&changes) {
            Ok(changes) => changes,
            Err(e) => return tool_payload(&json!({"ok": false, "error": e.message})),
        };

        let plan_id = uuid::Uuid::new_v4().simple().to_string()[..12].to_owned();
        // Key order mirrors Python's dict literals (serde `preserve_order`).
        let mut plan = serde_json::Map::new();
        plan.insert("plan_id".into(), Value::String(plan_id));
        plan.insert("changes".into(), serde_json::to_value(&validated).expect("validated changes serialize"));
        plan.insert("created_at".into(), Value::from(crate::core::camera::now_epoch_f64()));

        let mut payload = serde_json::Map::new();
        payload.insert("ok".into(), Value::Bool(true));
        payload.insert("status".into(), Value::String("awaiting_user_approval".into()));
        payload.insert("plan".into(), Value::Object(plan));
        payload.insert(
            "message".into(),
            Value::String(
                "No device changes have been made. The user must review and approve this plan before anything is written to the camera."
                    .into(),
            ),
        );
        tool_payload(&Value::Object(payload))
    }
}

/// One tool result as the model sees it (the Python tools hand back strings).
fn tool_payload(payload: &Value) -> String {
    serde_json::to_string(payload).expect("built-in JSON values serialize")
}

/// The shared `{"ok": false, "error": …}` shape — `agent.py` writes the same
/// compact `json.dumps({"ok": False, "error": str(exc)})` from every @tool's
/// `except CodebaseError` / `except` branch, so the codebase + device tools
/// all hand the model a parseable error rather than a bare exception.
fn tool_error(error: &str) -> String {
    tool_payload(&json!({ "ok": false, "error": error }))
}

/// `sorted(groups.items(), key=…)` ordering, see `investigate_device`.
fn group_key_order(a: &str, b: &str) -> std::cmp::Ordering {
    let (a_digit, b_digit) = (is_group_digit(a), is_group_digit(b));
    a_digit
        .cmp(&b_digit)
        .then_with(|| if a_digit && b_digit {
            a.parse::<u64>().unwrap_or(u64::MAX).cmp(&b.parse::<u64>().unwrap_or(u64::MAX))
        } else {
            a.cmp(b)
        })
}

/// Python's `str.isdigit()` for the registry's group keys — all-ASCII-digits
/// and non-empty (empty string is "not numeric" in both languages).
fn is_group_digit(key: &str) -> bool {
    !key.is_empty() && key.chars().all(|c| c.is_ascii_digit())
}

/// One partially-assembled streamed tool call, keyed by the delta `index`.
#[derive(Debug, Default)]
struct ToolCallFragment {
    id: String,
    name: String,
    args: String,
}

/// `set_language` tool schema — the evaluator's structured output. Tool
/// calling is the mechanism the Phase 0 live check verified against local
/// Ollama; the Python `model_schema.language` field maps to the `language`
/// property (its description, adapted to the wire values; the `wiki_base` /
/// `wiki_api` schema fields are derived from the decision, never read back
/// from the model — §4.3).
#[must_use]
fn evaluator_tool_schema() -> Value {
    json!({
        "type": "function",
        "function": {
            "name": "set_language",
            "description": "Report the language the user's query is being asked in.",
            "parameters": {
                "type": "object",
                "properties": {
                    "language": {
                        "type": "string",
                        "enum": ["de", "en"],
                        "description": "Return 'de' if the query is in German, 'en' for every other language."
                    }
                },
                "required": ["language"]
            }
        }
    })
}

/// `search_codebase` tool schema — the model-visible argument surface is
/// exactly `query` + `limit` (parity with its `@tool` signature). No index
/// path, endpoint, or embedding model is ever leaked into a tool argument.
#[must_use]
pub fn search_codebase_schema() -> Value {
    json!({
        "type": "function",
        "function": {
            "name": "search_codebase",
            "description": "Search the annotated object-detection source code by meaning (stage 1). \
                Takes a natural-language or keyword question about the code and returns \
                the top matching code sections, each with: source (file path), \
                chunk_index, and a short snippet. If you need the full implementation, \
                call get_code_context with the same source + chunk_index (stage 2).",
            "parameters": {
                "type": "object",
                "properties": {
                    "query": {
                        "type": "string",
                        "description": "A question or keywords about the code, e.g. 'how are detection jobs queued'."
                    },
                    "limit": {
                        "type": "integer",
                        "minimum": 1,
                        "description": "How many matching sections to return. Defaults to 5."
                    }
                },
                "required": ["query"]
            }
        }
    })
}

/// `get_code_context` tool schema — `source` + `chunk_index` (both exactly as
/// `search_codebase` returned them). This is the model's contract for the
/// two-stage pattern; the default `chunk_index` is 0 (a real offset, not
/// "missing").
#[must_use]
pub fn get_code_context_schema() -> Value {
    json!({
        "type": "function",
        "function": {
            "name": "get_code_context",
            "description": "Read the FULL code behind one search_codebase result (stage 2). \
                Returns the complete function/class enclosing the matched chunk (or a \
                character window when the chunk is not inside a def), instead of only \
                the short snippet. Pass back the source + chunk_index exactly as \
                search_codebase returned them.",
            "parameters": {
                "type": "object",
                "properties": {
                    "source": {
                        "type": "string",
                        "description": "The source path from a search_codebase result, e.g. 'object_detection/worker.py'."
                    },
                    "chunk_index": {
                        "type": "integer",
                        "description": "The chunk_index from the same search_codebase result. Defaults to 0."
                    }
                },
                "required": ["source"]
            }
        }
    })
}

/// `investigate_device` tool schema — the argument surface the model may
/// see is `command_id` only; the device URL and credentials never leak into
/// a tool argument (same rule as the search tool's endpoints, §4.3).
#[must_use]
pub fn investigate_device_schema() -> Value {
    json!({
        "type": "function",
        "function": {
            "name": "investigate_device",
            "description": "Read the current value of one camera setting (read-only, safe). \
                command_id must be one of the command ids listed in the system prompt. \
                Group-scoped commands (mdattr, coverattr, sdaction, ftpaction, scheduleex) \
                are returned per group; flat commands return their fields. \
                This tool can never change a setting.",
            "parameters": {
                "type": "object",
                "properties": {
                    "command_id": {
                        "type": "string",
                        "description": "The camera command to read, e.g. 'odattr' or 'mdattr'."
                    }
                },
                "required": ["command_id"]
            }
        }
    })
}

/// `propose_device_changes` tool schema. The description is the Python
/// docstring near-verbatim — it is the model's contract for what a plan
/// looks like, and the pause semantics (the tool NEVER writes).
#[must_use]
pub fn propose_device_changes_schema() -> Value {
    json!({
        "type": "function",
        "function": {
            "name": "propose_device_changes",
            "description": "Validate a proposed camera configuration plan WITHOUT writing it. \
                Input: a JSON string of an array of change objects: \
                {\"command_id\": \"<id>\", \"key\"?: <area|type|ename>, \"params\": {field: value}} \
                - flat commands (e.g. odattr, alarmattr) have no \"key\". \
                e.g. {\"command_id\": \"odattr\", \"params\": {\"enable\": \"1\"}} \
                - group commands must include \"key\": \
                {\"command_id\": \"mdattr\", \"key\": 1, \"params\": {\"enable\": \"1\", \"s\": \"85\"}} \
                {\"command_id\": \"scheduleex\", \"key\": \"planrec\", \"params\": {\"week0\": \"P...96 chars\"}} \
                - each command appears AT MOST ONCE per key in a plan: to change several \
                fields of one command, bundle them all into that entry's \"params\". \
                e.g. {\"command_id\": \"alarmattr\", \"params\": {\"linkperson\": \"1\", \"armed\": \"1\"}} \
                This tool NEVER writes to the camera. It returns the validated plan and \
                the program pauses; the user must press \"Approve\" (or \"Reject\") before \
                anything is written to the camera.",
            "parameters": {
                "type": "object",
                "properties": {
                    "changes_json": {
                        "type": "string",
                        "description": "The JSON array of change objects to validate (see the tool description for the exact shape)."
                    }
                },
                "required": ["changes_json"]
            }
        }
    })
}

/// Map the tool argument back to the language decision. Tolerant of both the
/// wire values (`de` / `en`) and the Python `model_schema` enum words
/// (`"German language"` / `"English language"`) — the model has been seen to
/// drift between them; anything else is treated as "no decision this attempt"
/// (retried, see `run_evaluator`).
#[must_use]
fn parse_language_decision(args: &Value) -> Option<bool> {
    let lang = args.get("language")?.as_str()?.to_ascii_lowercase();
    match lang.as_str() {
        "de" | "german" | "german language" => Some(true),
        "en" | "english" | "english language" => Some(false),
        _ => None,
    }
}

static TEXT_TOKEN_SPLIT: std::sync::OnceLock<regex::Regex> = std::sync::OnceLock::new();

/// `_language_from_text` — the text fallback for the evaluator. The local
/// model sometimes answers the language question in text instead of via the
/// required tool call (with the current qwen build, reliably, when a system
/// prompt is present). Only standalone tokens count, so a long rambling
/// answer that merely CONTAINS the substrings "de" or "en" cannot misfire.
/// German is checked first (parity with the Python set-intersection order).
fn language_from_text(content: &str) -> Option<bool> {
    let re = TEXT_TOKEN_SPLIT
        .get_or_init(|| regex::Regex::new(r"[^a-z]+").expect("static pattern"));
    let lower = content.to_lowercase();
    let tokens: Vec<&str> = re.split(&lower).collect();
    if tokens.iter().any(|t| matches!(*t, "de" | "deutsch" | "german")) {
        return Some(true);
    }
    tokens.iter().any(|t| matches!(*t, "en" | "english")).then_some(false)
}

/// Push an event, propagating sink failure. `Ok(false)` = the run should stop
/// (the UI is gone); `Ok(true)` = keep going; `Err` on protocol misuse (not
/// expected for our sinks).
fn emit<S: EventSink>(sink: &mut S, event: AgentEvent) -> Result<bool, String> {
    Ok(sink.send(event).is_ok())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::core::config::{Device, Settings, WIKI_API_DE, WIKI_API_EN, WIKI_BASE_DE, WIKI_BASE_EN};
    use crate::core::tools::SCRAPE_REFUSAL;
    use crate::core::AgentEvent as Ev;
    use serde_json::json;
    use wiremock::matchers::{method, path};
    use wiremock::{Match, Mock, MockServer, Request, ResponseTemplate};

    fn client_for(server: &MockServer) -> LlmClient {
        LlmClient::new(format!("{}/v1", server.uri()), "qwen3.8:latest")
    }

    /// The one stable discriminator between the evaluator call (non-stream)
    /// and the agent step (SSE) — `body_json` would demand the full body
    /// (including both tool schemas), which is exactly what these tests must
    /// stay decoupled from.
    struct StreamFlag {
        stream: bool,
    }

    impl Match for StreamFlag {
        fn matches(&self, request: &Request) -> bool {
            serde_json::from_slice::<Value>(request.body.as_slice())
                .ok()
                .and_then(|v| v.get("stream").cloned())
                .is_some_and(|v| v == json!(self.stream))
        }
    }

    fn sse(chunks: &[String]) -> String {
        let mut body = String::new();
        for c in chunks {
            body.push_str(&format!("data: {c}\n\n"));
        }
        body.push_str("data: [DONE]\n\n");
        body
    }

    /// Evaluator call (non-streaming) that answers `set_language` with
    /// `language`.
    async fn mock_evaluator(language: &str, server: &MockServer, times: u64) {
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .and(StreamFlag { stream: false })
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "choices": [{"message": {"role": "assistant", "content": null,
                    "tool_calls": [{"id": "eval_1", "type": "function",
                        "function": {"name": "set_language",
                                    "arguments": format!("{{\"language\": \"{language}\"}}")}}]}}]
            })))
            .up_to_n_times(times)
            .mount(server)
            .await;
    }

    /// Evaluator call that answers in plain text instead of via the required
    /// tool call (the reliable behavior of the current qwen build at
    /// `EVALUATOR_TEMPERATURE`) — accepted by the text fallback.
    async fn mock_evaluator_with_text(server: &MockServer, text: &str, times: u64) {
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .and(StreamFlag { stream: false })
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "choices": [{"message": {"role": "assistant", "content": text}}]
            })))
            .up_to_n_times(times)
            .mount(server)
            .await;
    }

    /// Evaluator call with no tool call and no parseable 'de'/'en' text
    /// (unusable answer — retried).
    async fn mock_evaluator_no_usable_answer(server: &MockServer, times: u64) {
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .and(StreamFlag { stream: false })
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "choices": [{"message": {"role": "assistant", "content": "I don't know"}}]
            })))
            .up_to_n_times(times)
            .mount(server)
            .await;
    }

    /// Agent step answering with a tool call, arguments split across two
    /// SSE deltas (risk-2 reassembly path).
    async fn mock_tool_decision(server: &MockServer, name: &str, call_id: &str, arg_fragments: &[&str]) {
        let first = arg_fragments.first().copied().unwrap_or_default();
        let rest: Vec<&str> = arg_fragments.iter().skip(1).copied().collect();
        let mut chunks = vec![json!({
            "choices": [{"delta": {"role": "assistant",
                "tool_calls": [{"index": 0, "id": call_id, "type": "function",
                    "function": {"name": name, "arguments": first}}]}}]
        })
        .to_string()];
        for fragment in rest {
            chunks.push(json!({
                "choices": [{"delta": {"tool_calls": [{"index": 0,
                    "function": {"arguments": fragment}}]},"finish_reason": "tool_calls"}]
            })
            .to_string());
        }
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .and(StreamFlag { stream: true })
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("content-type", "text/event-stream")
                    .set_body_string(sse(&chunks)),
            )
            .up_to_n_times(1)
            .mount(server)
            .await;
    }

    /// Agent step answering with visible text (one or more token chunks).
    async fn mock_text_answer(server: &MockServer, chunks: &[&str]) {
        let mut bodies = vec![];
        for text in chunks {
            bodies.push(
                json!({"choices": [{"delta": {"content": text}}]})
                    .to_string(),
            );
        }
        bodies.push(
            json!({"choices": [{"delta": {}, "finish_reason": "stop"}]})
                .to_string(),
        );
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .and(StreamFlag { stream: true })
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("content-type", "text/event-stream")
                    .set_body_string(sse(&bodies)),
            )
            .up_to_n_times(1)
            .mount(server)
            .await;
    }

    async fn post_bodies(server: &MockServer, stream: bool) -> Vec<Value> {
        server
            .received_requests()
            .await
            .unwrap_or_default()
            .iter()
            .filter_map(|r| serde_json::from_slice::<Value>(r.body.as_slice()).ok())
            .filter(|b| b.get("stream") == Some(&json!(stream)))
            .collect()
    }

    // -- evaluator ---------------------------------------------------------------

    #[tokio::test]
    async fn evaluator_parses_de_decision_and_forces_the_tool() {
        let server = MockServer::start().await;
        mock_evaluator("de", &server, 1).await;

        let agent = Agent::new(client_for(&server));
        let ev = agent.run_evaluator("Wie richte ich den MQTT-Broker ein?").await.expect("decision");
        assert_eq!(
            ev,
            Evaluation { german: true, wiki_base: WIKI_BASE_DE.to_owned(), wiki_api: WIKI_API_DE.to_owned() }
        );

        // Request shape: non-stream, tool_choice required, one set_language
        // tool with the enum + required language property. The request never
        // exposes the derived endpoints (they are our decision, not the model's).
        let bodies = post_bodies(&server, false).await;
        assert_eq!(bodies.len(), 1);
        let body = &bodies[0];
        assert_eq!(body["tool_choice"], json!("required"));
        let tools = body["tools"].as_array().unwrap();
        assert_eq!(tools[0]["function"]["name"], json!("set_language"));
        let params = &tools[0]["function"]["parameters"];
        assert!(params["properties"]["language"]["enum"].as_array().unwrap().iter().any(|v| v == "de"));
        assert_eq!(params["required"], json!(["language"]));
        assert_eq!(body["messages"][0]["role"], json!("system"));
        assert_eq!(body["messages"][1]["content"], json!("Wie richte ich den MQTT-Broker ein?"));
    }

    #[tokio::test]
    async fn evaluator_parses_en_decision_into_en_endpoints() {
        let server = MockServer::start().await;
        mock_evaluator("en", &server, 1).await;

        let agent = Agent::new(client_for(&server));
        let ev = agent.run_evaluator("How do I set up the MQTT broker?").await.expect("decision");
        assert_eq!(
            ev,
            Evaluation { german: false, wiki_base: WIKI_BASE_EN.to_owned(), wiki_api: WIKI_API_EN.to_owned() }
        );
    }

    #[tokio::test]
    async fn evaluator_retries_when_the_answer_is_unusable() {
        let server = MockServer::start().await;
        mock_evaluator_no_usable_answer(&server, 1).await;
        mock_evaluator("de", &server, 1).await;

        let agent = Agent::new(client_for(&server));
        let ev = agent.run_evaluator("Wie geht das?").await.expect("decision");
        assert!(ev.german);
        // One unusable answer + one good one, no more.
        assert_eq!(post_bodies(&server, false).await.len(), 2);
    }

    #[tokio::test]
    async fn evaluator_accepts_the_plaintext_fallback_for_german() {
        let server = MockServer::start().await;
        mock_evaluator_with_text(&server, "de", 1).await;

        let agent = Agent::new(client_for(&server));
        let ev = agent.run_evaluator("Wie richte ich den MQTT-Broker ein?").await.expect("decision");
        assert_eq!(
            ev,
            Evaluation { german: true, wiki_base: WIKI_BASE_DE.to_owned(), wiki_api: WIKI_API_DE.to_owned() }
        );
        // Decoded on the first attempt — no retry spend.
        assert_eq!(post_bodies(&server, false).await.len(), 1);
    }

    #[tokio::test]
    async fn evaluator_accepts_the_plaintext_fallback_for_english() {
        let server = MockServer::start().await;
        mock_evaluator_with_text(&server, "en", 1).await;

        let agent = Agent::new(client_for(&server));
        let ev = agent.run_evaluator("How do I set up the MQTT broker?").await.expect("decision");
        assert_eq!(
            ev,
            Evaluation { german: false, wiki_base: WIKI_BASE_EN.to_owned(), wiki_api: WIKI_API_EN.to_owned() }
        );
    }

    #[tokio::test]
    async fn evaluator_errors_with_the_python_message_after_exhausting_attempts() {
        let server = MockServer::start().await;
        mock_evaluator_no_usable_answer(&server, EVALUATOR_MAX_ATTEMPTS as u64).await;

        let agent = Agent::new(client_for(&server));
        let err = agent.run_evaluator("whatever").await.expect_err("must fail");
        assert_eq!(
            err.to_string(),
            "The language-evaluation step did not return a usable result after 3 attempts (no tool call and no parseable 'de'/'en' text). Check the LLM endpoint and model."
        );
        assert_eq!(post_bodies(&server, false).await.len(), EVALUATOR_MAX_ATTEMPTS as usize);
    }

    #[tokio::test]
    async fn evaluator_transport_error_propagates_without_retry() {
        let server = MockServer::start().await;
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .and(StreamFlag { stream: false })
            .respond_with(ResponseTemplate::new(400).set_body_json(json!({"error": "boom"})))
            .expect(1)
            .mount(&server)
            .await;

        let agent = Agent::new(client_for(&server));
        let err = agent.run_evaluator("hi").await.expect_err("must fail");
        match err {
            LlmError::Api { status, .. } => assert_eq!(status, 400),
            other => panic!("expected Api error, got {other:?}"),
        }
    }

    #[test]
    fn parse_language_decision_tolerates_python_enum_words() {
        assert_eq!(parse_language_decision(&json!({"language": "de"})), Some(true));
        assert_eq!(parse_language_decision(&json!({"language": "en"})), Some(false));
        assert_eq!(parse_language_decision(&json!({"language": "German language"})), Some(true));
        assert_eq!(parse_language_decision(&json!({"language": "English language"})), Some(false));
        assert_eq!(parse_language_decision(&json!({"language": "French language"})), None);
        assert_eq!(parse_language_decision(&json!({"nope": "de"})), None);
    }

    #[test]
    fn language_from_text_counts_only_standalone_tokens() {
        assert_eq!(language_from_text("de"), Some(true));
        assert_eq!(language_from_text("Das ist Deutsch"), Some(true));
        assert_eq!(language_from_text("It looks German"), Some(true));
        assert_eq!(language_from_text("en"), Some(false));
        assert_eq!(language_from_text("It is English"), Some(false));
        // Substrings inside words must not misfire:
        assert_eq!(language_from_text("when I asked Ende"), None);
        assert_eq!(language_from_text("I see"), None);
        // German wins when both appear (parity with the Python check order).
        assert_eq!(language_from_text("de or en"), Some(true));
    }

    // -- run_stream / run_loop scenarios (plan Phase 3 step 12) -------------------

    /// (a) one-step answer through `run_stream`: full protocol + request shapes.
    #[tokio::test]
    async fn run_stream_answers_in_one_step_with_exact_event_protocol() {
        let server = MockServer::start().await;
        mock_evaluator("de", &server, 1).await;
        mock_text_answer(&server, &["Hallo", " Welt"]).await;

        let agent = Agent::new(client_for(&server));
        let mut sink = VecSink::default();
        agent
            .run_stream(AgentState::new("Wie richte ich MQTT ein?"), &mut sink)
            .await
            .expect("run finished");

        assert_eq!(
            sink.events,
            vec![
                Ev::Status { code: StatusKind::Thinking },
                Ev::Token { text: "Hallo".into() },
                Ev::Token { text: " Welt".into() },
                Ev::Done { text: "Hallo Welt".into() },
            ]
        );

        // Fresh per-call system prompt with the decided reply language.
        let agent_bodies = post_bodies(&server, true).await;
        assert_eq!(agent_bodies.len(), 1);
        let body = &agent_bodies[0];
        let system_prompt = body["messages"][0]["content"].as_str().unwrap();
        assert!(system_prompt.contains("Always answer in German."));
        assert!(body["messages"][1]["content"].as_str().unwrap().ends_with("Wie richte ich MQTT ein?"));

        // All six tools exposed; model-visible args limited to
        // query+limit / url / query+limit / source+chunk_index / command_id /
        // changes_json — no wiki endpoints, no index path, and (Step 2) no
        // device URL or credentials leaked into the schema (§4.3).
        let tools = body["tools"].as_array().unwrap();
        let names: Vec<&str> = tools.iter().map(|t| t["function"]["name"].as_str().unwrap()).collect();
        assert_eq!(names, vec!["search_instar_wiki", "scrape_wiki_page", "search_codebase", "get_code_context", "investigate_device", "propose_device_changes"]);
        let wire = serde_json::to_string(body).unwrap();
        assert!(!wire.contains("search.instar.wiki"));

        // No evaluator chatter: exactly two LLM calls (evaluator + one step).
        assert_eq!(server.received_requests().await.unwrap_or_default().len(), 2);
    }

    /// (b) search → answer: the model's tool call is dispatched to the (mock)
    /// ES endpoint, its exact result text goes back into `state.messages` as a
    /// ToolMessage echoing the tool_call_id, and the loop goes back to the model.
    #[tokio::test]
    async fn run_loop_searches_then_answers() {
        let server = MockServer::start().await;
        Mock::given(wiremock::matchers::method("GET"))
            .and(wiremock::matchers::path("/es"))
            .and(wiremock::matchers::query_param("q", "mqtt broker"))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "hits": {"hits": [{"_score": 1.5, "_source": {
                    "title": "MQTT Setup", "description": "Wie man MQTT einrichtet.",
                    "sublink1": "/mqtt-setup"}}]}
            })))
            .expect(1)
            .mount(&server)
            .await;
        // Two agent steps, same matchers → first-mounted wins (wiremock), so
        // the decision mock goes in first with a single use.
        mock_tool_decision(
            &server,
            "search_instar_wiki",
            "call_9",
            &[r#"{"query": "mqtt broker", "li"#, r#"mit": 1}"#],
        )
        .await;
        mock_text_answer(&server, &["Antwort: MQTT-Setup."]).await;

        let agent = Agent::new(client_for(&server));
        let mut state = AgentState::new("Wie richte ich MQTT ein?");
        state.german = true;
        state.search = SearchTool::new(
            format!("{}/es", server.uri()),
            "https://wiki.instar.com/de",
        );
        let mut sink = VecSink::default();
        let full = agent.run_loop(&mut state, &mut sink).await.expect("loop finished");

        // Two tool-decision chunks (args split) → two search cues, then the token.
        assert_eq!(
            sink.events,
            vec![
                Ev::Status { code: StatusKind::Search },
                Ev::Status { code: StatusKind::Search },
                Ev::Token { text: "Antwort: MQTT-Setup.".into() },
            ]
        );
        assert_eq!(full, "Antwort: MQTT-Setup.");

        // State: user, assistant(tool_calls), tool, assistant(answer) — the
        // final answer message is part of the state, like Python's channel.
        let roles: Vec<String> = state.messages.iter().map(|m| format!("{:?}", m.role)).collect();
        assert_eq!(roles, vec!["User", "Assistant", "Tool", "Assistant"]);
        let tool_msg = &state.messages[2];
        assert_eq!(tool_msg.tool_call_id.as_deref(), Some("call_9"));
        assert_eq!(tool_msg.name.as_deref(), Some("search_instar_wiki"));
        let expected_hits = serde_json::to_string_pretty(&json!([{
            "title": "MQTT Setup", "score": 1.5,
            "description": "Wie man MQTT einrichtet.",
            "url": "https://wiki.instar.com/de/mqtt-setup"
        }]))
        .unwrap();
        assert_eq!(tool_msg.text(), expected_hits);

        // The reassembled arguments (split across two SSE deltas) parsed fine.
        let agent_bodies = post_bodies(&server, true).await;
        assert_eq!(agent_bodies.len(), 2);
        let step2 = &agent_bodies[1];
        let tool_msgs: Vec<&Value> = step2["messages"]
            .as_array()
            .unwrap()
            .iter()
            .filter(|m| m["role"] == json!("tool"))
            .collect();
        assert_eq!(tool_msgs.len(), 1);
        assert_eq!(tool_msgs[0]["tool_call_id"], json!("call_9"));
    }

    /// (c) search → scrape(refused) → answer: a failing scrape feeds the exact
    /// refusal string back to the model, the loop survives, and the model
    /// still reaches an answer. (A *successful* scrape needs the real
    /// wiki.instar.com host, which the whitelist mandates — covered by the
    /// pure extraction tests + the live end-to-end example.)
    #[tokio::test]
    async fn run_loop_survives_refused_scrape_and_keeps_going() {
        let server = MockServer::start().await;
        mock_tool_decision(
            &server,
            "scrape_wiki_page",
            "call_4",
            &[r#"{"url": "https://example.com/de/mqtt-setup"}"#],
        )
        .await;
        mock_text_answer(&server, &["Die Seite beschreibt MQTT."]).await;

        let agent = Agent::new(client_for(&server));
        let mut state = AgentState::new("Erzähl mir über MQTT");
        state.german = true;
        state.search = SearchTool::new(format!("{}/es", server.uri()), WIKI_BASE_DE);
        let mut sink = VecSink::default();
        let full = agent.run_loop(&mut state, &mut sink).await.expect("loop finished");
        assert_eq!(full, "Die Seite beschreibt MQTT.");

        // Off-whitelist URL (example.com) → the tool never reaches the
        // network; the exact refusal string reaches the model, echoed id.
        let tool_msg = state
            .messages
            .iter()
            .find(|m| m.role == Role::Tool)
            .expect("a tool message exists");
        assert_eq!(tool_msg.text(), SCRAPE_REFUSAL);
        assert_eq!(tool_msg.tool_call_id.as_deref(), Some("call_4"));
    }

    /// (e) two-stage codebase RAG — `search_codebase` → `get_code_context`
    /// with the SAME `source` + `chunk_index` → the final answer cites the
    /// file it read. This is the system-prompt rule made executable. It
    /// proves the wired tools hand the model exactly what the Python wrappers
    /// do: a pretty `{"ok": true, "results": […]}` from stage 1, then the
    /// RAW (non-JSON) full-function text from stage 2.
    #[tokio::test]
    async fn run_loop_two_stage_codebase_search_then_context() {
        use crate::core::codebase::{Enclosing, INDEX_FILENAME};

        let server = MockServer::start().await;
        let tmp = std::env::temp_dir().join("cb_two_stage");
        let _ = std::fs::remove_dir_all(&tmp);
        let assets = tmp.join("assets");
        std::fs::create_dir_all(&assets).unwrap();
        // docstring@1, CONSTANT@3, blank@4, blank@5 → top_function@6..9.
        let worker = assets.join("worker.py");
        let source = r#""""Module docstring."""

CONSTANT = 42


def top_function(x):
    if x:
        return x + 1
    return 0
"#;
        std::fs::write(&worker, source).unwrap();
        let offset = source.find("return x + 1").unwrap();

        // Embeddings endpoint: the query vector is exactly aligned with chunk0
        // (cosine 1.0), so the single chunk tops the ranking.
        Mock::given(method("POST"))
            .and(path("/v1/embeddings"))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "object": "list",
                "data": [{"object": "embedding", "index": 0, "embedding": [1.0, 0.0, 0.0, 0.0]}]
            })))
            .expect(1)
            .mount(&server)
            .await;

        // Stage 1 decision → stage 2 decision → final answer. Same matchers on
        // the chat path; each single-use mock is consumed in turn (wiremock
        // serves first-mounted first when they share matchers).
        mock_tool_decision(
            &server,
            "search_codebase",
            "call_c1",
            &[r#"{"query": "how are results queued", "limit": 1}"#],
        )
        .await;
        mock_tool_decision(
            &server,
            "get_code_context",
            "call_c2",
            &[r#"{"source": "worker.py", "chunk_index": 3}"#],
        )
        .await;
        mock_text_answer(&server, &["It is defined in worker.py (top_function)."]).await;

        // The index artifact: one chunk whose span is precomputed (as the
        // Python export writes it), pointing at the on-disk worker.py.
        let db_dir = tmp.join("db");
        std::fs::create_dir_all(&db_dir).unwrap();
        let chunk = json!({
            "source": "worker.py",
            "absolute_path": worker.to_string_lossy(),
            "language": "python",
            "chunk_index": 3,
            "start_index": offset,
            "enclosing": serde_json::to_value(
                Enclosing {
                    kind: "FunctionDef".into(),
                    name: "top_function".into(),
                    start_line: 6,
                    end_line: 9,
                },
            )
            .unwrap(),
            "snippet": "def top_function(x): ..."
        });
        let index = json!({ "format": "instar.codeindex", "dim": 4, "chunks": [chunk], "vectors": [[1.0, 0.0, 0.0, 0.0]] });
        std::fs::write(db_dir.join(INDEX_FILENAME), serde_json::to_string(&index).unwrap()).unwrap();

        let mut settings = Settings::testing();
        settings.codebase.db_dir = db_dir;
        settings.codebase.assets_dir = assets;
        settings.codebase.embedding_base_url = format!("{}/v1", server.uri());

        let agent = Agent::with_settings(client_for(&server), settings);
        let mut state = AgentState::new("How does the queue work?");
        state.german = false;
        let mut sink = VecSink::default();
        let full = agent.run_loop(&mut state, &mut sink).await.expect("loop finished");

        // Two tool-decision cues (the search, then the context read) + answer.
        assert_eq!(
            sink.events,
            vec![
                Ev::Status { code: StatusKind::Search },
                Ev::Status { code: StatusKind::Search },
                Ev::Token { text: "It is defined in worker.py (top_function).".into() },
            ]
        );
        assert_eq!(full, "It is defined in worker.py (top_function).");

        // Transcript: user → search call → search result → context call →
        // context result → final answer (which cites the file it read).
        let roles: Vec<String> = state.messages.iter().map(|m| format!("{:?}", m.role)).collect();
        assert_eq!(roles, vec!["User", "Assistant", "Tool", "Assistant", "Tool", "Assistant"]);

        // Stage 1 hand-back: parseable JSON, ok:true, one hit echoing back the
        // exact source + chunk_index the model is supposed to pass unchanged.
        let search_result = &state.messages[2];
        assert_eq!(search_result.name.as_deref(), Some("search_codebase"));
        let search_payload = serde_json::from_str::<Value>(search_result.text()).expect("stage-1 is JSON");
        assert_eq!(search_payload["ok"], json!(true));
        let results = search_payload["results"].as_array().expect("a results list").clone();
        assert_eq!(results.len(), 1);
        assert_eq!(results[0]["source"], json!("worker.py"));
        assert_eq!(results[0]["chunk_index"], json!(3));

        // Stage 2 hand-back: the RAW full-function text (NOT JSON), naming the
        // file + the enclosing function and carrying its body.
        let ctx_result = &state.messages[4];
        assert_eq!(ctx_result.name.as_deref(), Some("get_code_context"));
        let ctx_text = ctx_result.text().to_owned();
        assert!(ctx_text.contains("FunctionDef: top_function"), "got: {ctx_text}");
        assert!(ctx_text.contains("worker.py"), "got: {ctx_text}");
        assert!(ctx_text.contains("def top_function(x):"), "got: {ctx_text}");
        assert!(ctx_text.contains("return x + 1"), "got: {ctx_text}");

        // The final answer cites the file the model actually read.
        assert!(state.messages[5].text().contains("worker.py"));

        // Exactly one embeddings call (stage 1 only) + three chat steps.
        assert_eq!(server.received_requests().await.unwrap_or_default().len(), 4);
    }

    /// (d) tool error keeps the loop alive: "No wiki pages found for: …" is
    /// delivered to the model as the tool result, the answer still completes.
    #[tokio::test]
    async fn run_loop_delivers_no_pages_error_to_model_and_completes() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/es"))
            .and(wiremock::matchers::query_param("q", "zzz unbekannt"))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({"hits": {"hits": []}})))
            .expect(1)
            .mount(&server)
            .await;
        mock_tool_decision(&server, "search_instar_wiki", "call_7", &[r#"{"query": "zzz unbekannt"}"#])
            .await;
        mock_text_answer(&server, &["Da gibt es nichts dazu."]).await;

        let agent = Agent::new(client_for(&server));
        let mut state = AgentState::new("zzz unbekannt");
        state.german = true;
        state.search = SearchTool::new(format!("{}/es", server.uri()), WIKI_BASE_DE);
        let mut sink = VecSink::default();
        let full = agent.run_loop(&mut state, &mut sink).await.expect("loop finished");
        assert_eq!(full, "Da gibt es nichts dazu.");

        let tool_msg = state.messages.iter().find(|m| m.role == Role::Tool).unwrap();
        assert_eq!(tool_msg.text(), "No wiki pages found for: zzz unbekannt");
    }

    /// Unknown tool name → exact `Tool not found: …` string to the model.
    #[tokio::test]
    async fn run_loop_unknown_tool_name_yields_not_found() {
        let server = MockServer::start().await;
        mock_tool_decision(&server, "scrape_everything", "call_x", &[r#"{"url": "https://wiki.instar.com/de/x"}"#])
            .await;
        mock_text_answer(&server, &["Ok."]).await;

        let agent = Agent::new(client_for(&server));
        let mut state = AgentState::new("test");
        state.german = true;
        state.search = SearchTool::new(format!("{}/es", server.uri()), WIKI_BASE_DE);
        let mut sink = VecSink::default();
        agent.run_loop(&mut state, &mut sink).await.expect("loop finished");

        let tool_msg = state.messages.iter().find(|m| m.role == Role::Tool).unwrap();
        assert_eq!(tool_msg.text(), "Tool not found: scrape_everything");
    }

    /// (b2) plan step 21 — the full public entry point, multi-step. Drives
    /// `run_stream` against the scripted mock LLM through
    /// evaluator → scrape (refused, arguments reassembled from two SSE
    /// fragments) → search (no `query`, dies at dispatch) → answer, and
    /// asserts the **exact** event sequence. (b)/(c) pinned `run_loop`
    /// alone — no `thinking` prefix, no terminal `done`; this one pins the
    /// whole `status* → token+ → done` protocol across multiple tool steps.
    /// Kept hermetic: the scrape URL is off-whitelist (no network) and the
    /// search call never leaves dispatch, so no real endpoint is touched.
    #[tokio::test]
    async fn run_stream_multi_step_conversation_emits_the_exact_event_sequence() {
        let server = MockServer::start().await;
        mock_evaluator("de", &server, 1).await;
        // Step 1: scrape, arguments split across two SSE deltas (the risk-2
        // reassembly path), off-whitelist URL → the exact refusal.
        mock_tool_decision(
            &server,
            "scrape_wiki_page",
            "call_m1",
            &[r#"{"url": "https://exam"#, r#"ple.com/de/mqtt-setup"}"#],
        )
        .await;
        // Step 2: search with no `query` argument — dispatch-level error
        // string straight to the model, the loop survives.
        mock_tool_decision(&server, "search_instar_wiki", "call_m2", &["{}"]).await;
        // Step 3: the answer, two token chunks.
        mock_text_answer(&server, &["Und so", " richte ich es ein."]).await;

        let agent = Agent::new(client_for(&server));
        let mut sink = VecSink::default();
        agent
            .run_stream(AgentState::new("Wie richte ich MQTT ein?"), &mut sink)
            .await
            .expect("run finished");

        // Exact sequence: thinking → search×3 (two fragments + the broken
        // search) → tokens → done carrying the concatenated answer.
        assert_eq!(
            sink.events,
            vec![
                Ev::Status { code: StatusKind::Thinking },
                Ev::Status { code: StatusKind::Search },
                Ev::Status { code: StatusKind::Search },
                Ev::Status { code: StatusKind::Search },
                Ev::Token { text: "Und so".into() },
                Ev::Token { text: " richte ich es ein.".into() },
                Ev::Done { text: "Und so richte ich es ein.".into() },
            ]
        );

        // State echo, proved on the wire: both tool results went straight
        // back to the model (step 3's request carries both tool messages).
        let agent_bodies = post_bodies(&server, true).await;
        assert_eq!(agent_bodies.len(), 3);
        let messages: Vec<&Value> = agent_bodies[2]["messages"].as_array().unwrap().iter().collect();
        let tools: Vec<&Value> = messages.iter().copied().filter(|m| m["role"] == json!("tool")).collect();
        assert_eq!(
            tools,
            vec![
                &json!({"role": "tool", "content": SCRAPE_REFUSAL,
                        "tool_call_id": "call_m1", "name": "scrape_wiki_page"}),
                &json!({"role": "tool",
                        "content": "Tool call failed: missing 'query' argument",
                        "tool_call_id": "call_m2", "name": "search_instar_wiki"}),
            ]
        );

        // The evaluator's language decision reached every step's prompt.
        let first_system = agent_bodies[0]["messages"][0]["content"].as_str().unwrap();
        assert!(first_system.contains("Always answer in German."));

        // Traffic audit: 1 evaluator + 3 agent steps on the LLM endpoint,
        // nothing else — the refused scrape and the broken search never hit
        // the network.
        let all = server.received_requests().await.unwrap_or_default();
        assert_eq!(all.len(), 4);
        assert!(all
            .iter()
            .all(|r| r.method == "POST" && r.url.as_str().ends_with("/v1/chat/completions")));
    }

    /// (e) no answer text → `done("")` (the UI shows "no answer"; still no
    /// phantom content).
    #[tokio::test]
    async fn run_stream_empty_answer_yields_done_with_empty_text() {
        let server = MockServer::start().await;
        mock_evaluator("en", &server, 1).await;
        mock_text_answer(&server, &[]).await; // only the finish chunk, no text

        let agent = Agent::new(client_for(&server));
        let mut sink = VecSink::default();
        agent
            .run_stream(AgentState::new("Mysterious question"), &mut sink)
            .await
            .expect("run finished");

        assert_eq!(
            sink.events,
            vec![Ev::Status { code: StatusKind::Thinking }, Ev::Done { text: String::new() }]
        );
    }

    /// (f) transport failure → `error` event with a readable description, no
    /// crash (parity: Python yields `("error", …)`).
    #[tokio::test]
    async fn run_stream_transport_failure_yields_error_event() {
        let agent = Agent::new(client_for_closed_port());
        let mut sink = VecSink::default();
        agent
            .run_stream(AgentState::new("hello"), &mut sink)
            .await
            .expect("run returns Ok — failure travels as the error event");

        assert_eq!(sink.events.len(), 2);
        assert_eq!(sink.events[0], Ev::Status { code: StatusKind::Thinking });
        match &sink.events[1] {
            Ev::Error { text } => assert!(text.contains("unreachable"), "readable reason: {text}"),
            other => panic!("expected terminal error event, got {other:?}"),
        }
    }

    fn client_for_closed_port() -> LlmClient {
        LlmClient::new("http://127.0.0.1:1/v1", "qwen3.8:latest")
    }

    /// A sink that rejects: the run must stop cleanly (no panic, no error
    /// event loop).
    #[tokio::test]
    async fn closed_sink_aborts_the_run_gracefully() {
        struct DeadSink;
        impl EventSink for DeadSink {
            fn send(&mut self, _event: AgentEvent) -> Result<(), String> {
                Err("ui closed".to_owned())
            }
        }
        let server = MockServer::start().await;
        mock_evaluator("en", &server, 1).await;
        mock_text_answer(&server, &["x"]).await;

        let agent = Agent::new(client_for(&server));
        let mut sink = DeadSink;
        agent
            .run_stream(AgentState::new("hi"), &mut sink)
            .await
            .expect("no panic on a dead sink");
    }

    // -- investigate_device (Phase 8, Step 2) -------------------------------------

    /// Wiremock-bound camera settings (the `no_camera_settings()` twin is a
    /// one-field flip below).
    fn camera_settings(base_url: &str) -> Settings {
        let mut settings = Settings::testing();
        settings.device = Some(Device {
            base_url: base_url.to_owned(),
            username: "admin".into(),
            password: "secret".into(),
            timeout: 5.0,
        });
        settings
    }

    fn no_camera_settings() -> Settings {
        let mut settings = Settings::testing();
        settings.device = None;
        settings
    }

    /// The camera's wire format, one field per line (same body as
    /// `camera.rs`'s `odattr_body` helper).
    fn odattr_body(enable: &str) -> String {
        format!("cmd=\"getodattr\";\nenable=\"{enable}\";\nresponse=\"200\";\n")
    }

    /// Parity: `tests/test_codebase.py::test_investigate_device_reports_missing_camera`
    /// — a camera-less app gets one structured, readable error, never a crash,
    /// and the message tells the user exactly which key fixes it.
    #[tokio::test]
    async fn investigate_unconfigured_camera_returns_structured_error_not_crash() {
        let agent = Agent::with_settings(LlmClient::default(), no_camera_settings());

        let raw = agent.investigate_device("odattr").await;
        let payload: Value = serde_json::from_str(&raw).expect("tool results are JSON strings");
        assert_eq!(payload["ok"], json!(false));
        let error = payload["error"].as_str().expect("error is a string");
        assert!(error.contains("No camera is configured"), "error: {error}");
        assert!(error.contains("INSTAR_DEVICE_URL"), "error: {error}");
    }

    /// The unknown-id branch lists the known ids verbatim — checked BEFORE
    /// the device state (same order as the Python tool), so even a
    /// camera-less build learns which commands exist.
    #[tokio::test]
    async fn investigate_unknown_id_reports_the_error_and_lists_known_ids() {
        let agent = Agent::with_settings(LlmClient::default(), no_camera_settings());

        let raw = agent.investigate_device("noseattr").await;
        let payload: Value = serde_json::from_str(&raw).expect("tool results are JSON strings");
        assert_eq!(payload["ok"], json!(false));

        let known = crate::core::commands::all()
            .iter()
            .map(|c| c.id.as_str())
            .collect::<std::collections::BTreeSet<_>>()
            .into_iter()
            .collect::<Vec<_>>()
            .join(", ");
        assert_eq!(payload["error"].as_str().unwrap(), format!("Unknown command id. Available: {known}"));
        assert_eq!(known.split(", ").count(), 20, "the registry holds the 20 commands");
    }

    /// Flat success shape: `{"ok": true, "command_id": …, "fields": {…}}` —
    /// the protocol noise (`cmd`, `response`) is already stripped upstream
    /// by the parser (pinned in `camera.rs`), the tool passes it through.
    #[tokio::test]
    async fn investigate_flat_command_returns_ok_and_fields() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/param.cgi"))
            .and(wiremock::matchers::query_param("cmd", "getodattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(odattr_body("1")))
            .expect(1)
            .mount(&server)
            .await;

        let agent = Agent::with_settings(LlmClient::default(), camera_settings(&server.uri()));
        let raw = agent.investigate_device("odattr").await;
        let payload: Value = serde_json::from_str(&raw).expect("tool results are JSON strings");
        assert_eq!(payload, json!({"ok": true, "command_id": "odattr", "fields": {"enable": "1"}}));
    }

    /// Group success shape: `key_field` + per-group entries `{"key": …, …fields}`,
    /// ordered like Python's `sorted()` — non-numeric keys first, numeric
    /// keys as ascending integers, so area "2" comes BEFORE "10".
    #[tokio::test]
    async fn investigate_group_command_sorts_numeric_area_keys_like_python() {
        let server = MockServer::start().await;
        let body = [
            "cmd=\"getmdattr\";",
            "enable[2]=\"1\";",
            "enable[10]=\"1\";",
            "enable[1]=\"0\";",
            "response=\"200\";",
        ]
        .join("\n")
        + "\n";
        Mock::given(method("GET"))
            .and(path("/param.cgi"))
            .and(wiremock::matchers::query_param("cmd", "getmdattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(body))
            .expect(1)
            .mount(&server)
            .await;

        let agent = Agent::with_settings(LlmClient::default(), camera_settings(&server.uri()));
        let raw = agent.investigate_device("mdattr").await;
        let payload: Value = serde_json::from_str(&raw).expect("tool results are JSON strings");

        assert_eq!(payload["ok"], json!(true));
        assert_eq!(payload["command_id"], json!("mdattr"));
        assert_eq!(payload["key_field"], json!("area"));
        let order: Vec<&str> = payload["groups"]
            .as_array()
            .expect("group scope returns a groups list")
            .iter()
            .map(|g| g["key"].as_str().expect("each entry carries its key"))
            .collect();
        assert_eq!(order, vec!["1", "2", "10"]);
        // `{"key": k, **fields}` — the key leads each entry (parity).
        assert_eq!(payload["groups"][0], json!({"key": "1", "enable": "0"}));
        assert_eq!(payload["groups"][2], json!({"key": "10", "enable": "1"}));
    }

    /// A device-side failure is a structured tool error, not a crash and not
    /// a loop-ender — the exact `{"ok": false, "command_id": …, "error": …}`
    /// shape the model is trained on.
    #[tokio::test]
    async fn investigate_camera_failure_returns_structured_error() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/param.cgi"))
            .respond_with(ResponseTemplate::new(500).set_body_string("boom"))
            .expect(1)
            .mount(&server)
            .await;

        let agent = Agent::with_settings(LlmClient::default(), camera_settings(&server.uri()));
        let raw = agent.investigate_device("odattr").await;
        let payload: Value = serde_json::from_str(&raw).expect("tool results are JSON strings");
        assert_eq!(payload, json!({"ok": false, "command_id": "odattr", "error": "Device returned HTTP 500"}));
    }

    /// End-to-end wiring of the step: the schema is offered alongside the
    /// wiki tools, the dispatch branch executes against a live (mock) camera,
    /// the result lands back in the model's context, and the loop completes.
    #[tokio::test]
    async fn run_loop_executes_investigate_device_from_the_model_call() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/param.cgi"))
            .and(wiremock::matchers::query_param("cmd", "getodattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(odattr_body("1")))
            .expect(1)
            .mount(&server)
            .await;
        mock_tool_decision(&server, "investigate_device", "call_inv", &[r#"{"command_id": "odattr"}"#])
            .await;
        mock_text_answer(&server, &["Object detection is currently enabled."]).await;

        let agent = Agent::with_settings(client_for(&server), camera_settings(&server.uri()));
        let mut state = AgentState::new("Is object detection switched on?");
        let mut sink = VecSink::default();
        let full = agent.run_loop(&mut state, &mut sink).await.expect("loop finished");
        assert_eq!(full, "Object detection is currently enabled.");

        // The tool result the model sees — structured, not a crash.
        let tool_message = state.messages.iter().find(|m| m.role == Role::Tool).expect("a tool message exists");
        let content: Value = serde_json::from_str(tool_message.text()).expect("JSON tool result");
        assert_eq!(content, json!({"ok": true, "command_id": "odattr", "fields": {"enable": "1"}}));

        // The schema was offered to the model together with the wiki tools.
        let body = &post_bodies(&server, true).await[0];
        let names: Vec<String> = body["tools"]
            .as_array()
            .expect("agent steps carry the tool list")
            .iter()
            .map(|t| t["function"]["name"].as_str().unwrap().to_owned())
            .collect();
        assert_eq!(names, vec!["search_instar_wiki", "scrape_wiki_page", "search_codebase", "get_code_context", "investigate_device", "propose_device_changes"]);

        // The system prompt steers the model into the camera rules + registry.
        let system_prompt = body["messages"][0]["content"].as_str().unwrap();
        assert!(system_prompt.contains("CAMERA SETTINGS"));
        assert!(system_prompt.contains("getodattr"), "the command reference is in the prompt");
        assert!(system_prompt.contains("Never bypass approval"), "the write-gate rule travels with the tool");
    }

    // -- propose_device_changes + the approval pause (Phase 8, Step 3) ------

    /// Parity: `tests/test_camera.py::test_propose_rejects_invalid_plan_and_writes_nothing`.
    /// The offending field name is in the error; a failed validation mints no plan.
    #[tokio::test]
    async fn propose_rejects_invalid_plan_and_writes_nothing() {
        let server = MockServer::start().await; // configured here, but nothing mounted — any write would 404
        let agent = Agent::with_settings(client_for(&server), camera_settings(&server.uri()));

        let raw = agent.propose_device_changes(r#"[{"command_id": "mdattr", "key": 1, "params": {"sensitivity": "50"}}]"#);
        let payload: Value = serde_json::from_str(&raw).expect("tool results are JSON strings");

        assert_eq!(payload["ok"], json!(false));
        assert!(payload["error"].as_str().expect("error is a string").contains("sensitivity"), "error names the unknown field: {raw}");
        assert!(payload.get("plan_id").is_none() && payload.get("plan").is_none(), "a failed plan mints no plan");
        assert_ne!(payload.get("status"), Some(&json!("awaiting_user_approval")));
    }

    /// Parity: `tests/test_camera.py::test_propose_returns_awaiting_approval_and_a_stored_plan`.
    /// `ok` + `awaiting_user_approval` + a 12-hex plan id, the *normalized*
    /// changes (group key preserved as a string), `created_at` set for the
    /// expiry gate — and, at tool level, the store sees nothing yet: parking
    /// belongs to the loop-end capture.
    #[tokio::test]
    async fn propose_returns_awaiting_approval_with_a_validated_plan() {
        let server = MockServer::start().await;
        let agent = Agent::with_settings(client_for(&server), camera_settings(&server.uri()));

        let raw = agent.propose_device_changes(r#"[{"command_id": "mdattr", "key": 1, "params": {"enable": "1"}}]"#);
        let payload: Value = serde_json::from_str(&raw).expect("tool results are JSON strings");

        assert_eq!(payload["ok"], json!(true));
        assert_eq!(payload["status"], json!("awaiting_user_approval"));

        let plan_id = payload["plan"]["plan_id"].as_str().expect("12-hex plan_id").to_owned();
        assert_eq!(plan_id.len(), 12);
        assert!(plan_id.bytes().all(|b| b.is_ascii_hexdigit()), "uuid4 hex, first 12 chars: {plan_id}");

        assert_eq!(
            payload["plan"]["changes"],
            json!([{"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}]),
            "validate_changes normalization (string key, string params)"
        );

        let created = payload["plan"]["created_at"].as_f64().expect("created_at is a number");
        assert!((crate::core::camera::now_epoch_f64() - created).abs() < 5.0, "created_at is 'now' (Step 4's expiry gate)");

        assert!(payload["message"]
            .as_str()
            .expect("message present")
            .starts_with("No device changes have been made"), "the freeze message is verbatim: {raw}");

        assert!(crate::core::approvals::peek(&plan_id).is_none(), "the tool level parks nothing");
    }

    /// Parity: `tests/test_camera.py`'s invalid-JSON propose case — the error
    /// keeps the Python phrasing (`changes_json is not valid JSON: …`).
    #[tokio::test]
    async fn propose_rejects_malformed_json() {
        let server = MockServer::start().await;
        let agent = Agent::with_settings(client_for(&server), camera_settings(&server.uri()));

        let raw = agent.propose_device_changes("[{command_id: odattr]");
        let payload: Value = serde_json::from_str(&raw).expect("tool results are JSON strings");
        assert_eq!(payload["ok"], json!(false));
        assert!(payload["error"].as_str().expect("error").starts_with("changes_json is not valid JSON"), "{raw}");
    }

    /// Parity: `tests/test_camera.py`'s missing-camera propose case — one
    /// structured NO_CAMERA_MESSAGE, no crash, no network traffic.
    #[tokio::test]
    async fn propose_without_camera_is_unconfigured_not_a_crash() {
        let server = MockServer::start().await;
        let agent = Agent::with_settings(client_for(&server), no_camera_settings());

        let raw = agent.propose_device_changes(r#"[{"command_id": "odattr", "params": {"enable": "1"}}]"#);
        let payload: Value = serde_json::from_str(&raw).expect("tool results are JSON strings");
        assert_eq!(payload["ok"], json!(false));
        assert_eq!(payload["error"], json!(config::NO_CAMERA_MESSAGE));
        assert!(server.received_requests().await.unwrap().is_empty(), "no camera traffic on a failed proposal");
    }

    /// The loop-end pause (parity: LangGraph's `interrupt()` after a captured
    /// `pending_plan`): a valid proposal ends the run with the terminal
    /// `approval` event — NOT `done` — parks the plan for Step 4's
    /// `resolve_approval`, and sends zero camera traffic.
    #[tokio::test]
    async fn run_stream_pauses_for_approval_instead_of_completing() {
        let _guard = crate::core::approvals::test_lock().await;
        let server = MockServer::start().await;
        mock_evaluator("en", &server, 1).await;
        mock_tool_decision(
            &server,
            "propose_device_changes",
            "call_plan",
            &[r#"{"changes_json": "[{\"command_id\": \"mdattr\", \"key\": 1, \"params\": {\"enable\": \"1\"}}]"}"#],
        )
        .await;
        mock_text_answer(&server, &["Here is a plan for your approval."]).await;

        let agent = Agent::with_settings(client_for(&server), camera_settings(&server.uri()));
        let mut sink = VecSink::default();
        agent
            .run_stream(AgentState::new("Please enable motion detection in area 1."), &mut sink)
            .await
            .expect("run_stream returns Ok even on a parked turn");

        // thinking → proposal cue → narration tokens → terminal approval.
        let events = &sink.events;
        assert_eq!(events.first(), Some(&Ev::Status { code: StatusKind::Thinking }));
        assert_eq!(events.get(1), Some(&Ev::Status { code: StatusKind::Search }));
        assert!(
            events.iter().any(|e| matches!(e, Ev::Token { .. })),
            "the model's narration still streams before the pause: {events:?}"
        );

        let Ev::Approval { plan_id, changes, expires_in_seconds } = events.last().cloned().expect("a terminal event") else {
            panic!("the turn must end with the approval event, got: {events:?}");
        };
        assert_eq!(expires_in_seconds, 600, "settings.max_plan_age_seconds verbatim");
        assert_eq!(changes, json!([{"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}]));

        // Parked exactly this plan, keyed by plan_id (Step 4's `take` target).
        let parked = crate::core::approvals::take(&plan_id).expect("parked under plan_id");
        assert_eq!(parked.plan.changes, changes);
        assert!(
            crate::core::approvals::take(&plan_id).is_none(),
            "a plan resolves exactly once"
        );

        // No `done`, no `error` — the turn is PARKED, not finished, not failed.
        assert!(events.iter().all(|e| !matches!(e, Ev::Done { .. } | Ev::Error { .. })), "{events:?}");

        // And NOTHING reached the camera: the traffic is the 3 LLM calls only.
        let requests = server.received_requests().await.expect("requests recorded");
        assert!(
            requests.iter().all(|r| r.method == wiremock::http::Method::POST),
            "zero camera traffic before an approval: {requests:?}"
        );
    }

    /// The full approve flow (parity:
    /// `tests/test_camera.py::test_graph_approve_flow_writes_exactly_once_and_verifies`):
    /// the loop parks the plan → `resolve("approve")` executes it EXACTLY once
    /// (read, write, read-back verify) → the actor's report lands in the paused
    /// state as the ground-truth message → `finish_turn` narrates the actual
    /// outcome → terminal `done`. A second decision finds nothing parked and
    /// cannot write again.
    #[tokio::test]
    async fn resume_flow_approves_executes_once_and_narrates_the_result() {
        let _guard = crate::core::approvals::test_lock().await;
        use wiremock::{Mock, ResponseTemplate};

        let server = MockServer::start().await;

        // Stateful camera: `enable=0` until the write, `enable=1` after (the
        // same AtomicBool toggle as `camera.rs`'s `stateful_camera`).
        let before = "cmd=\"getodattr\";\nenable=\"0\";\nresponse=\"200\";\n".to_owned();
        let after = "cmd=\"getodattr\";\nenable=\"1\";\nresponse=\"200\";\n".to_owned();
        let gate = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let g = gate.clone();
        Mock::given(method("GET"))
            .and(path("/param.cgi"))
            .respond_with(move |req: &Request| {
                let q = req.url.query().unwrap_or_default();
                if q.contains("cmd=set") {
                    g.store(true, std::sync::atomic::Ordering::SeqCst);
                    ResponseTemplate::new(200).set_body_string(r#"response="ok";"#)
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

        // LLM script — served in registration order (oldest available first):
        // 1. evaluator (non-stream), 2. propose tool call, 3. narration
        // before the pause, 4. narration of the actual outcome after the
        // resolve.
        mock_evaluator("en", &server, 1).await;
        mock_tool_decision(
            &server,
            "propose_device_changes",
            "call_p",
            &[r#"{"changes_json": "[{\"command_id\": \"odattr\", \"params\": {\"enable\": \"1\"}}]"}"#],
        )
        .await;
        mock_text_answer(&server, &["Here is a plan for your approval."]).await;
        mock_text_answer(&server, &["Applied: motion detection is now enabled."]).await;

        let agent = Agent::with_settings(client_for(&server), camera_settings(&server.uri()));
        let mut sink = VecSink::default();
        agent
            .run_stream(AgentState::new("Please enable motion detection."), &mut sink)
            .await
            .expect("the run returns Ok even though it parked");

        let Ev::Approval { plan_id, changes, .. } = sink.events.last().cloned().expect("terminal event") else {
            panic!("turn 1 must end parked at approval, got: {:?}", sink.events);
        };
        // Flat commands normalize to `key: null` (parity: Python's
        // `validate_changes` dict shape) — the plan the UI will render.
        assert_eq!(
            changes,
            json!([{"command_id": "odattr", "key": null, "params": {"enable": "1"}}])
        );

        // ── The decision (the only write path) ─────────────────────────────
        let settings = camera_settings(&server.uri());
        let crate::core::approvals::Resolution::Final { status, report, state } =
            crate::core::approvals::resolve("approve", &plan_id, &settings).await
        else {
            panic!("approve must resolve to a Final outcome");
        };
        assert_eq!(status, "approved");
        let report = report.expect("the actor's report is the ground truth");
        assert_eq!(report.get("ok"), Some(&json!(true)), "full report: {report}");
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
        assert_eq!(
            entry.get("got"),
            Some(&json!({"enable": "1"})),
            "the read-back verified the write"
        );
        let mut state = state.expect("the paused state continues the turn");

        // The shell (`resolve_approval_run`) hands the actor's report to the
        // model as the ground-truth user message (parity: `_finish_actor`) —
        // this test mirrors exactly what the shell does before `finish_turn`.
        let ground_truth = format!(
            "Device execution result (ground truth - report the actual outcome accurately to the user): {report}"
        );
        let ground_truth_msg = crate::core::messages::Message::user(ground_truth.clone());
        state.messages.push(ground_truth_msg);
        assert_eq!(
            state.messages.last(),
            Some(&crate::core::messages::Message::user(ground_truth)),
            "the ground truth is the last thing the model reads before narrating"
        );

        // …and the model narrates the ACTUAL outcome, terminal `done`.
        let mut sink2 = VecSink::default();
        agent.finish_turn(state, &mut sink2).await.expect("the resumed turn returns");
        assert_eq!(
            sink2.events,
            vec![
                Ev::Token { text: "Applied: motion detection is now enabled.".into() },
                Ev::Done { text: "Applied: motion detection is now enabled.".into() },
            ]
        );

        // The invariant that matters: exactly ONE write across the whole
        // flow (read → write → read-back), and a second decision — no matter
        // how loud — finds nothing parked and writes nothing more.
        let writes = |requests: &Vec<Request>| {
            requests
                .iter()
                .filter(|r| r.url.query().is_some_and(|q| q.contains("cmd=setodattr")))
                .count()
        };
        let requests = server.received_requests().await.expect("requests recorded");
        assert_eq!(writes(&requests), 1, "exactly one camera write: {requests:?}");

        let second = crate::core::approvals::resolve("approve", &plan_id, &settings).await;
        let (second_status, second_state) = match second {
            crate::core::approvals::Resolution::Final { status, state, .. } => (status, state),
            crate::core::approvals::Resolution::InvalidDecision => panic!("approve is a valid decision"),
        };
        assert_eq!(second_status, "rejected", "a plan resolves exactly once");
        assert!(second_state.is_none(), "nothing to continue");
        let requests = server.received_requests().await.expect("requests recorded");
        assert_eq!(writes(&requests), 1, "still exactly one write after the second decision");
    }

    // The wire query of a request, percent-decoded back to the camera's field
    // map — the same unescape rules as `camera.rs`'s test helper (the server
    // accepts both, the encoded one is what we send).
    fn parse_write_query(req: &Request) -> std::collections::BTreeMap<String, String> {
        let decode = |v: &str| {
            let b = v.as_bytes();
            let mut out = Vec::new();
            let mut i = 0;
            while i < b.len() {
                if b[i] == b'%' && i + 2 < b.len() {
                    let hi = (b[i + 1] as char).to_digit(16);
                    let lo = (b[i + 2] as char).to_digit(16);
                    if let (Some(hi), Some(lo)) = (hi, lo) {
                        out.push((hi * 16 + lo) as u8);
                        i += 3;
                        continue;
                    }
                }
                out.push(b[i]);
                i += 1;
            }
            String::from_utf8_lossy(&out).into_owned()
        };
        let qs = req.url.query().unwrap_or_default();
        qs.split('&')
            .filter(|kv| !kv.is_empty())
            .map(|kv| {
                let (k, v) = kv
                    .split_once('=')
                    .map_or((kv.to_string(), String::new()), |(k, v)| (k.to_string(), v.to_string()));
                (decode(&k), decode(&v))
            })
            .collect()
    }

    /// Mirrors `tests/test_camera.py::test_graph_approve_flow_writes_exactly_once_and_verifies`
    /// end-to-end: the GROUP command (`mdattr`/`area=1`) through the WHOLE flow —
    /// investigate → propose → pause → approve → a single merged write carrying
    /// the full field set (the override + everything carried through from the
    /// current read) → verified read-back → narration — with the read count
    /// asserted over the whole flow (investigate + current-state + read-back,
    /// exactly Python's `len(fake.reads) == 3`).
    #[tokio::test]
    async fn approve_flow_group_plan_merges_the_full_field_set_and_verifies() {
        let _guard = crate::core::approvals::test_lock().await;
        use wiremock::{Mock, ResponseTemplate};

        let server = MockServer::start().await;

        // Stateful camera, area 1: `enable=0` until the write, `enable=1`
        // after (the same body shape as `camera.rs`'s `mdattr_body`, inlined
        // because that helper is test-private there).
        fn mdattr(enable: &str) -> String {
            [
                "cmd=\"getmdattr\";",
                &format!("enable[1]=\"{enable}\";"),
                "rect[1]=\"1\";",
                "s[1]=\"80\";",
                "x[1]=\"0\";",
                "y[1]=\"0\";",
                "w[1]=\"960\";",
                "h[1]=\"1080\";",
                "polyX[1]=\"0,960,960,0\";",
                "polyY[1]=\"0,0,1080,1080\";",
                "name[1]=\"\";",
                "response=\"200\";",
            ]
            .join("\n")
                + "\n"
        }
        let gate = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let g = gate.clone();
        Mock::given(method("GET"))
            .and(path("/param.cgi"))
            .respond_with(move |req: &Request| {
                let q = req.url.query().unwrap_or_default();
                if q.contains("cmd=set") {
                    g.store(true, std::sync::atomic::Ordering::SeqCst);
                    ResponseTemplate::new(200).set_body_string(r#"response="ok";"#)
                } else {
                    let body = if g.load(std::sync::atomic::Ordering::SeqCst) {
                        mdattr("1")
                    } else {
                        mdattr("0")
                    };
                    ResponseTemplate::new(200).set_body_string(body)
                }
            })
            .mount(&server)
            .await;

        // 5-mock LLM script in wiremock registration order (oldest available
        // first): evaluator → investigate → propose → pre-pause narration →
        // result narration after the approval.
        mock_evaluator("en", &server, 1).await;
        mock_tool_decision(&server, "investigate_device", "call_inv", &[r#"{"command_id": "mdattr"}"#])
            .await;
        mock_tool_decision(
            &server,
            "propose_device_changes",
            "call_p",
            &[r#"{"changes_json": "[{\"command_id\": \"mdattr\", \"key\": \"1\", \"params\": {\"enable\": \"1\"}}]"}"#],
        )
        .await;
        mock_text_answer(&server, &["Here is the plan for your approval."]).await;
        mock_text_answer(&server, &["Applied: the motion alarm in area 1 is now active."]).await;

        let agent = Agent::with_settings(client_for(&server), camera_settings(&server.uri()));
        let mut sink = VecSink::default();
        agent
            .run_stream(AgentState::new("Enable motion alarm in area 1."), &mut sink)
            .await
            .expect("the run returns Ok even though it parked");

        let Ev::Approval { plan_id, changes, .. } = sink.events.last().cloned().expect("terminal event") else {
            panic!("turn 1 must end parked at approval, got: {:?}", sink.events);
        };
        assert_eq!(
            changes,
            json!([{"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}])
        );

        // The Step 6 invariant, measured on the wire: NOTHING may be written
        // before the decision, and the only camera traffic so far is the
        // investigation read.
        let requests = server.received_requests().await.expect("requests recorded");
        assert!(
            requests
                .iter()
                .all(|r| r.url.query().is_none_or(|q| !q.contains("cmd=set"))),
            "zero set* requests before a decision: {requests:?}"
        );
        let reads = |rs: &Vec<Request>| {
            rs.iter()
                .filter(|r| r.url.query().is_some_and(|q| q.contains("cmd=getmdattr")))
                .count()
        };
        assert_eq!(reads(&requests), 1, "only the investigation read so far: {requests:?}");

        // ── The decision (the only write path) ─────────────────────────────
        let settings = camera_settings(&server.uri());
        let crate::core::approvals::Resolution::Final { status, report, state } =
            crate::core::approvals::resolve("approve", &plan_id, &settings).await
        else {
            panic!("approve must resolve to a Final outcome");
        };
        assert_eq!(status, "approved");
        let report = report.expect("the actor's report is the ground truth");
        assert_eq!(report.get("ok"), Some(&json!(true)), "full report: {report}");
        assert_eq!(
            report.get("results"),
            Some(&json!([{"command": "mdattr/1", "applied": true}])),
        );
        let entry = report
            .get("verification")
            .and_then(Value::as_object)
            .and_then(|v| v.get("mdattr/1"))
            .expect("the verification entry for mdattr/1");
        assert_eq!(entry.get("verified"), Some(&json!(true)));
        assert_eq!(entry.get("expected"), Some(&json!({"enable": "1"})));
        assert_eq!(entry.get("got"), Some(&json!({"enable": "1"})));
        let mut state = state.expect("the paused state continues the turn");

        // The shell (`resolve_approval_run`) pushes the actor's report as
        // ground truth before `finish_turn` — mirrored exactly here.
        let ground_truth = format!(
            "Device execution result (ground truth - report the actual outcome accurately to the user): {report}"
        );
        state.messages.push(crate::core::messages::Message::user(ground_truth));

        let mut sink2 = VecSink::default();
        agent.finish_turn(state, &mut sink2).await.expect("the resumed turn returns");
        assert_eq!(
            sink2.events,
            vec![
                Ev::Token { text: "Applied: the motion alarm in area 1 is now active.".into() },
                Ev::Done { text: "Applied: the motion alarm in area 1 is now active.".into() },
            ]
        );

        // The invariants, measured against the wire: exactly ONE write, and
        // it carries EXACTLY the full merged field set (the approved override
        // plus everything carried through from the current read) — the golden
        // param set is asserted byte-for-byte, parity
        // `test_graph_approve_flow_writes_exactly_once_and_verifies`.
        let requests = server.received_requests().await.expect("requests recorded");
        let writes: Vec<&Request> = requests
            .iter()
            .filter(|r| r.url.query().is_some_and(|q| q.contains("cmd=setmdattr")))
            .collect();
        assert_eq!(writes.len(), 1, "exactly one camera write in the whole flow: {requests:?}");
        assert_eq!(
            parse_write_query(writes[0]),
            std::collections::BTreeMap::from([
                ("area".into(), "1".into()),
                ("cmd".into(), "setmdattr".into()),
                ("enable".into(), "1".into()), // the approved override
                ("h".into(), "1080".into()),   // carried through from the read
                ("name".into(), String::new()),
                ("polyX".into(), "0,960,960,0".into()),
                ("polyY".into(), "0,0,1080,1080".into()),
                ("rect".into(), "1".into()),
                ("s".into(), "80".into()),
                ("w".into(), "960".into()),
                ("x".into(), "0".into()),
                ("y".into(), "0".into()),
            ]),
            "the write is the full merged field set"
        );
        // And the flow's total reads are exactly three: the investigation,
        // the actor's current-state read, the verification read-back.
        assert_eq!(reads(&requests), 3, "investigate + current-state + read-back: {requests:?}");

        // A second decision — any — finds nothing parked and never writes.
        let second = crate::core::approvals::resolve("approve", &plan_id, &settings).await;
        let (second_status, second_state) = match second {
            crate::core::approvals::Resolution::Final { status, state, .. } => (status, state),
            crate::core::approvals::Resolution::InvalidDecision => panic!("approve is a valid decision"),
        };
        assert_eq!(second_status, "rejected", "a plan resolves exactly once");
        assert!(second_state.is_none(), "nothing to continue");
        let requests = server.received_requests().await.expect("requests recorded");
        let still_one = requests
            .iter()
            .filter(|r| r.url.query().is_some_and(|q| q.contains("cmd=setmdattr")))
            .count();
        assert_eq!(still_one, 1, "still exactly one write after the second decision");
    }

    /// Mirrors `tests/test_camera.py::test_graph_reject_flow_writes_nothing`
    /// end-to-end: the SAME group plan, decided `reject` — the actor never
    /// runs, so NOTHING is written, the only camera traffic in the whole flow
    /// is the investigation read, the plan is consumed, and the resume still
    /// ends in a proper `done` narration.
    #[tokio::test]
    async fn reject_flow_never_writes_and_narrates_the_decline() {
        let _guard = crate::core::approvals::test_lock().await;
        use wiremock::{Mock, ResponseTemplate};

        let server = MockServer::start().await;

        // Static camera (area 1, disabled, unchanged for the whole test).
        let body = [
            "cmd=\"getmdattr\";",
            "enable[1]=\"0\";",
            "rect[1]=\"1\";",
            "s[1]=\"80\";",
            "x[1]=\"0\";",
            "y[1]=\"0\";",
            "w[1]=\"960\";",
            "h[1]=\"1080\";",
            "polyX[1]=\"0,960,960,0\";",
            "polyY[1]=\"0,0,1080,1080\";",
            "name[1]=\"\";",
            "response=\"200\";",
        ]
        .join("\n")
            + "\n";
        Mock::given(method("GET"))
            .and(path("/param.cgi"))
            .respond_with(ResponseTemplate::new(200).set_body_string(body))
            .mount(&server)
            .await;

        // 5-mock script, registration order: evaluator → investigate →
        // propose → pre-pause narration → the refusal narration.
        mock_evaluator("en", &server, 1).await;
        mock_tool_decision(&server, "investigate_device", "call_inv", &[r#"{"command_id": "mdattr"}"#])
            .await;
        mock_tool_decision(
            &server,
            "propose_device_changes",
            "call_p",
            &[r#"{"changes_json": "[{\"command_id\": \"mdattr\", \"key\": \"1\", \"params\": {\"enable\": \"1\"}}]"}"#],
        )
        .await;
        mock_text_answer(&server, &["Here is the plan for your approval."]).await;
        mock_text_answer(&server, &["Rejected — no changes were written to the camera."]).await;

        let agent = Agent::with_settings(client_for(&server), camera_settings(&server.uri()));
        let mut sink = VecSink::default();
        agent
            .run_stream(AgentState::new("Enable motion alarm in area 1."), &mut sink)
            .await
            .expect("the run returns Ok even though it parked");

        let Ev::Approval { plan_id, changes, .. } = sink.events.last().cloned().expect("terminal event") else {
            panic!("turn 1 must end parked at approval, got: {:?}", sink.events);
        };
        assert_eq!(
            changes,
            json!([{"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}])
        );

        // ── The decision: REJECT ───────────────────────────────────────────
        let settings = camera_settings(&server.uri());
        let crate::core::approvals::Resolution::Final { status, report, state } =
            crate::core::approvals::resolve("reject", &plan_id, &settings).await
        else {
            panic!("reject must resolve to a Final outcome");
        };
        assert_eq!(status, "rejected");
        assert!(report.is_none(), "no report — nothing was executed");
        let mut state = state.expect("the paused state continues the turn");

        // The shell pushes the ground-truth report on the APPROVED path only;
        // on a reject the model just narrates the decline — no extra message
        // is handed to it (mirrors `resolve_approval_run`).
        let mut sink2 = VecSink::default();
        agent.finish_turn(state, &mut sink2).await.expect("the resumed turn returns");
        assert_eq!(
            sink2.events,
            vec![
                Ev::Token { text: "Rejected — no changes were written to the camera.".into() },
                Ev::Done { text: "Rejected — no changes were written to the camera.".into() },
            ]
        );

        // The invariants: ZERO writes in the entire flow, and the only camera
        // traffic is the one investigation read (the actor never ran).
        let requests = server.received_requests().await.expect("requests recorded");
        assert!(
            requests
                .iter()
                .all(|r| r.url.query().is_none_or(|q| !q.contains("cmd=set"))),
            "a rejection writes nothing: {requests:?}"
        );
        let reads = requests
            .iter()
            .filter(|r| r.url.query().is_some_and(|q| q.contains("cmd=getmdattr")))
            .count();
        assert_eq!(reads, 1, "only the investigation read: {requests:?}");

        // And the plan is CONSUMED by the rejection — a second decision finds
        // nothing, no matter what it says.
        let second = crate::core::approvals::resolve("approve", &plan_id, &settings).await;
        let (second_status, second_state) = match second {
            crate::core::approvals::Resolution::Final { status, state, .. } => (status, state),
            crate::core::approvals::Resolution::InvalidDecision => panic!("approve is a valid decision"),
        };
        assert_eq!(second_status, "rejected", "a plan resolves exactly once");
        assert!(second_state.is_none(), "nothing to continue");
        let requests = server.received_requests().await.expect("requests recorded");
        assert!(
            requests
                .iter()
                .all(|r| r.url.query().is_none_or(|q| !q.contains("cmd=set"))),
            "still zero writes after the second decision: {requests:?}"
        );
    }
}
