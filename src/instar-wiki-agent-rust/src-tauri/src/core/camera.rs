//! Camera HTTP layer: read the device, and write / verify an approved plan.
//! 1:1 port of `camera.py`.
//!
//! Two entry points cover everything (per the "one function per direction"
//! rule in the Python file, carried over verbatim):
//!
//! * `read_command(settings, command_id)` — the ONLY way to read the camera.
//! * `execute_plan(settings, changes)`     — the ONLY way to write the camera.
//!
//! The LLM never constructs a device URL and never reaches `execute_plan`
//! directly; only the approval flow (the Tauri `resolve_approval` command)
//! calls it, and only after the user approved THIS exact plan.
//!
//! GET responses use one of three line shapes, all handled here:
//!
//! ```text
//! key="value";                 flat                 (getodattr)
//! key[N]="value";              indexed by int       (getmdattr, getcoverattr)
//! key['label']="value";        indexed by string    (setscheduleex, setsdaction)
//! ```

use std::collections::BTreeMap;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use regex::Regex;
use serde_json::{json, Value};

/// The JSON object map (`Value::Object` is `Map<String, Value>`; alias it so
/// `JsonMap::new()` reads like the local container it is).
type JsonMap = serde_json::Map<String, Value>;

use crate::core::commands::{all, by_id, validate_changes, CameraCommand, Scope};
use crate::core::config::{NO_CAMERA_MESSAGE, Settings};

/// All device traffic uses this fixed CGI path. The parameter name/value come
/// from the static registry — never from the model.
pub const CGI_PATH: &str = "/param.cgi";

/// The "partial failure" warning (verbatim from `camera.py::_failure`).
const PARTIAL_WARNING: &str = "Some writes may have already landed; inspect the camera.";
/// Phase-2 stop message (verbatim from `camera.py::execute_plan`).
const STOPPED_WARNING: &str = "Stopped on the first failed write; earlier writes may have landed.";
/// Phase-3 mismatch warning (verbatim from `camera.py::execute_plan`).
const MISMATCH_WARNING: &str =
    "The camera read back different values than proposed. Inspect the camera before retrying.";

/// `time.time()` equivalent (epoch seconds, float).
#[must_use]
pub fn now_epoch_f64() -> f64 {
    SystemTime::now().duration_since(UNIX_EPOCH).map(|d| d.as_secs_f64()).unwrap_or(0.0)
}

/// Flat fields parsed from a device read (field name → raw string value).
///
/// `BTreeMap` (not `serde_json::Map`): we need real map operations, and the
/// key order only matters for readability — the model compares field→value
/// pairs, exactly like the Python dict-equality golden tests do.
pub type Fields = BTreeMap<String, String>;
/// Groups parsed from a device read (key → fields).
pub type Groups = BTreeMap<String, Fields>;

// ── response line shapes (verbatim patterns from `camera.py`) ──────────────

fn flat_re() -> &'static Regex {
    static RE: std::sync::OnceLock<Regex> = std::sync::OnceLock::new();
    RE.get_or_init(|| Regex::new(r##"(?m)^(?<k>[A-Za-z_]+)="(?<v>[^"]*)";"##).expect("static regex"))
}

fn idx_int_re() -> &'static Regex {
    static RE: std::sync::OnceLock<Regex> = std::sync::OnceLock::new();
    RE.get_or_init(|| Regex::new(r##"(?m)^(?<k>[A-Za-z_]+)\[(?<i>\d+)\]="(?<v>[^"]*)";"##).expect("static regex"))
}

fn idx_str_re() -> &'static Regex {
    static RE: std::sync::OnceLock<Regex> = std::sync::OnceLock::new();
    RE.get_or_init(|| Regex::new(r##"(?m)^(?<k>[A-Za-z_]+)\['(?<l>[^']*)'\]="(?<v>[^"]*)";"##).expect("static regex"))
}

fn response_code_re() -> &'static Regex {
    static RE: std::sync::OnceLock<Regex> = std::sync::OnceLock::new();
    RE.get_or_init(|| Regex::new(r##"(?m)^response="(?<code>[^"]*)";"##).expect("static regex"))
}

// ---------------------------------------------------------------------------
// Parsers
// ---------------------------------------------------------------------------

/// Parse `key="value";` lines (the flat command shape). Later lines with the
/// same field win, like Python's dict comprehension over `findall`.
#[must_use]
pub fn parse_flat(body: &str) -> Fields {
    let mut out = Fields::new();
    for caps in flat_re().captures_iter(body) {
        out.insert(caps[1].to_owned(), caps[2].to_owned());
    }
    out
}

/// Parse indexed lines into `{key: {field: value}}`.
///
/// Handles both integer indices (`enable[1]="0";`) and string section labels
/// (`week0['planrec']="PP..";`). Keys are strings. The two passes (int first,
/// then label) mirror `camera.py::parse_group` exactly, which keeps the
/// group order identical to Python.
#[must_use]
pub fn parse_group(body: &str) -> Groups {
    let mut groups: Groups = BTreeMap::new();
    for caps in idx_int_re().captures_iter(body) {
        groups.entry(caps[2].to_owned()).or_default().insert(caps[1].to_owned(), caps[3].to_owned());
    }
    for caps in idx_str_re().captures_iter(body) {
        groups.entry(caps[2].to_owned()).or_default().insert(caps[1].to_owned(), caps[3].to_owned());
    }
    groups
}

/// The normalized current state of one command (parity with `current_state`):
/// group commands → `{"key_field", "groups"}`; flat commands → `{"fields"}`.
///
/// Returns a `Value` because the caller (the `investigate_device` tool)
/// serializes it straight into the tool result, exactly like Python's
/// `json.dumps(current_state(...), ensure_ascii=False)`.
pub async fn current_state(settings: &Settings, command_id: &str) -> Result<Value, String> {
    let Some(command) = by_id(command_id) else {
        let known = all().iter().map(|c| c.id.as_str()).collect::<Vec<_>>().join(", ");
        return Err(format!("Unknown command '{command_id}'. Known: {known}"));
    };
    let body = read_command(settings, command_id).await?;
    if command.scope == Scope::Group {
        let key_field = command.key_field.clone().unwrap_or_default();
        let groups = parse_group(&body);
        Ok(json!({"key_field": key_field, "groups": groups_value(&groups)}))
    } else {
        // `flat`: `cmd` / `response` are protocol noise, not settings.
        let fields: Fields = parse_flat(&body).into_iter()
            .filter(|(k, _)| !matches!(k.as_str(), "cmd" | "response"))
            .collect();
        Ok(json!({"fields": fields_value(&fields)}))
    }
}

/// `BTreeMap<String, String>` → JSON object (string values).
fn fields_value(fields: &Fields) -> Value {
    let mut obj = JsonMap::new();
    for (k, v) in fields {
        obj.insert(k.clone(), Value::String(v.clone()));
    }
    Value::Object(obj)
}

/// `BTreeMap<String, Fields>` (groups) → nested JSON object.
fn groups_value(groups: &Groups) -> Value {
    let mut obj = JsonMap::new();
    for (k, v) in groups {
        obj.insert(k.clone(), fields_value(v));
    }
    Value::Object(obj)
}

// ---------------------------------------------------------------------------
// HTTP
// ---------------------------------------------------------------------------

/// All camera traffic shares one client (connection reuse; the timeout is
/// per request, exactly like Python's `urlopen(timeout=…)`).
fn client() -> &'static reqwest::Client {
    static CLIENT: std::sync::OnceLock<reqwest::Client> = std::sync::OnceLock::new();
    CLIENT.get_or_init(reqwest::Client::new)
}

/// GET a fixed CGI path on the camera with basic auth (parity with
/// `_device_request`).
///
/// Fails with `NO_CAMERA_MESSAGE` on an unconfigured camera and with a
/// readable message on empty / non-200 responses — the camera answers
/// unauthenticated requests with an empty 200 body, which must be treated
/// as a failure instead of fed to callers as empty state.
async fn device_request(settings: &Settings, path: &str, params: &[(String, String)]) -> Result<String, String> {
    let Some(device) = settings.device.as_ref() else {
        return Err(NO_CAMERA_MESSAGE.to_owned());
    };
    if !path.starts_with('/') || path.starts_with("//") {
        return Err(format!("Invalid CGI path: '{path}'"));
    }

    let url = format!("{}{path}", device.base_url);
    let mut request =
        client().get(&url).timeout(Duration::from_secs_f64(device.timeout)).header("User-Agent", "INSTAR-Config-Agent/1.0");
    if !device.username.is_empty() && !device.password.is_empty() {
        request = request
            .basic_auth(device.username.clone(), Some(device.password.clone()));
    }
    if !params.is_empty() {
        request = request.query(params);
    }

    let response = request.send().await.map_err(|e| e.to_string())?;
    let status = response.status();
    let body = response.text().await.map_err(|e| e.to_string())?;

    if !status.is_success() {
        return Err(format!("Device returned HTTP {}", status.as_u16()));
    }
    if body.trim().is_empty() {
        return Err("Device returned an empty response (check URL and credentials)".to_owned());
    }
    // The camera refuses some requests with an HTTP 200 body that carries its
    // own status line (verified live: a write it rejects answers
    // `response="301"`). Trusting HTTP status alone reported the refusal as
    // "applied" and the read-back silently failed — surface it as an error.
    if let Some(caps) = response_code_re().captures(&body) {
        let code = &caps["code"];
        if code != "200" {
            return Err(format!("Device rejected the request (response='{code}')"));
        }
    }
    Ok(body)
}

// ---------------------------------------------------------------------------
// The single GET entry point
// ---------------------------------------------------------------------------

/// Read one command's current state from the camera.
///
/// This is the ONLY function that performs a device read. `command_id` must
/// be a registered command id (e.g. `mdattr`, `odattr`); the get CGI
/// (`get<id>`) is resolved from the registry.
pub async fn read_command(settings: &Settings, command_id: &str) -> Result<String, String> {
    let Some(command) = by_id(command_id) else {
        let known = all().iter().map(|c| c.id.as_str()).collect::<Vec<_>>().join(", ");
        return Err(format!("Unknown command '{command_id}'. Known: {known}"));
    };
    device_request(settings, CGI_PATH, &[("cmd".to_owned(), command.get_cgi())]).await
}

// ---------------------------------------------------------------------------
// The single SET entry point: execute the approved plan
// ---------------------------------------------------------------------------

/// The query of one prepared write, **in wire order**.
///
/// Order is part of the protocol, not cosmetics: the camera's CGI handler
/// requires `cmd` to be the FIRST query parameter (verified live — the exact
/// same request with `cmd` mid-query is refused with `response="301"` and the
/// value silently not applied). Python builds the same order by construction
/// (`_build_write` inserts `cmd` first and `urlencode` preserves dict order);
/// this list mirrors that insertion order 1:1.
pub type WriteParams = Vec<(String, String)>;

/// Build the full-field write params for one change.
///
/// INSTAR set commands expect a coherent field set, so we carry through every
/// registered field present in the current read, then apply the approved
/// overrides on top. Fields outside the registry are never sent.
pub fn build_write(
    command: &CameraCommand,
    key: Option<&str>,
    current: &Fields,
    overrides: &Fields,
) -> Result<WriteParams, String> {
    let mut params = WriteParams::new();
    params.push(("cmd".to_owned(), command.set_cgi()));
    if command.scope == Scope::Group {
        let (key_field, key_value) = match (command.key_field.as_deref(), key) {
            (Some(kf), Some(kv)) => (kf, kv),
            // validated upstream; keep the guard for defence in depth (parity)
            _ => return Err(format!("{}: group command is missing its key", command.id)),
        };
        params.push((key_field.to_owned(), key_value.to_owned()));
    }
    for field in &command.fields {
        if let Some(value) = current.get(&field.name) {
            params.push((field.name.clone(), value.clone()));
        }
    }
    // Overrides: `dict.update()` parity — an existing field keeps its position
    // with its value replaced; a new field is appended in override order.
    for (name, value) in overrides {
        match params.iter_mut().find(|(k, _)| k == name) {
            Some(slot) => slot.1 = value.clone(),
            None => params.push((name.clone(), value.clone())),
        }
    }
    Ok(params)
}

/// One prepared write (phase-1 output consumed by phases 2 and 3).
struct PendingWrite {
    command_id: String,
    label: String,
    params: WriteParams,
    overrides: Fields,
}

/// Execute a validated plan against the camera: write each change, then read
/// the settings back to verify. Returns a JSON-serialisable result.
///
/// `changes` is a raw plan (re-validated here as a defence in depth). This
/// is the ONLY function that writes to the device. Nothing is written until
/// a specific change has been read + built successfully, and a malformed
/// change aborts the whole plan before any further write.
pub async fn execute_plan(settings: &Settings, changes: &Value) -> Value {
    let validated = match validate_changes(changes) {
        Ok(v) => v,
        Err(e) => return json!({"ok": false, "error": format!("Plan validation failed: {}", e.message)}),
    };

    let mut writes: Vec<PendingWrite> = Vec::with_capacity(validated.len());

    // Phase 1: read + build every write up front so a bad later change is
    // discovered before ANY write is sent.
    for change in &validated {
        let Some(command) = by_id(&change.command_id) else {
            // validate_changes only passes registered ids through.
            continue;
        };
        let body = match read_command(settings, &change.command_id).await {
            Ok(b) => b,
            Err(exc) => {
                return json!({
                    "ok": false,
                    "error": format!("Could not read current state of {}: {}. Nothing was written.", command.id, exc),
                })
            }
        };

        let current: Fields = if command.scope == Scope::Group {
            let key = change.key.clone().unwrap_or_default();
            let groups = parse_group(&body);
            let current = groups.get(&key).cloned().unwrap_or_default();
            if current.is_empty() {
                let key_field = command.key_field.clone().unwrap_or_default();
                return json!({
                    "ok": false,
                    "error": format!("{}: no current state found for {key_field}='{key}'. Nothing was written.", command.id),
                    "warning": PARTIAL_WARNING,
                });
            }
            current
        } else {
            parse_flat(&body)
        };

        let params = match build_write(command, change.key.as_deref(), &current, &change.params) {
            Ok(p) => p,
            Err(exc) => return json!({"ok": false, "error": exc, "warning": PARTIAL_WARNING}),
        };

        let label = match &change.key {
            Some(k) => format!("{}/{}", command.id, k),
            None => command.id.clone(),
        };
        writes.push(PendingWrite { command_id: change.command_id.clone(), label, params, overrides: change.params.clone() });
    }

    // Phase 2: send the writes.
    let mut results: Vec<Value> = Vec::with_capacity(writes.len());
    for write in &writes {
        match device_request(settings, CGI_PATH, &write.params).await {
            Ok(_) => results.push(json!({"command": write.label, "applied": true})),
            Err(exc) => {
                results.push(json!({"command": write.label, "applied": false, "error": exc}));
                return json!({
                    "ok": false,
                    "results": results,
                    "warning": STOPPED_WARNING,
                });
            }
        }
    }

    // Phase 3: read back and verify the overwritten fields.
    let mut verification = JsonMap::new();
    for write in &writes {
        let scope_is_group = by_id(&write.command_id).is_some_and(|c| c.scope == Scope::Group);
        // recover the key from the label ("id/key" or "id")
        let key: Option<&str> = write.label.split_once('/').map(|(_, k)| k);
        match read_command(settings, &write.command_id).await {
            Ok(after_body) => {
                let after: Fields = if scope_is_group {
                    parse_group(&after_body).get(key.expect("group writes carry keys")).cloned().unwrap_or_default()
                } else {
                    parse_flat(&after_body)
                };
                verify_entry(&mut verification, &write.label, &after, &write.overrides);
            }
            Err(exc) => {
                verification.insert(
                    write.label.clone(),
                    json!({"verified": false, "error": format!("unable to read back: {exc}")}),
                );
            }
        }
    }

    let all_verified = verification.values().all(|item| item.get("verified").and_then(Value::as_bool) == Some(true));
    let mut result = json!({"ok": all_verified, "results": results, "verification": verification});
    if all_verified {
        result["executed_at"] = json!(now_epoch_f64());
    } else {
        result["warning"] = json!(MISMATCH_WARNING);
    }
    result
}

fn verify_entry(verification: &mut JsonMap, label: &str, after: &Fields, overrides: &Fields) {
    let matches = overrides.iter().all(|(field, value)| after.get(field.as_str()).is_some_and(|a| a == value));
    let mut got = JsonMap::new();
    for field in overrides.keys() {
        got.insert(field.clone(), Value::from(after.get(field.as_str()).cloned()));
    }
    verification.insert(label.to_owned(), json!({"verified": matches, "expected": fields_value(overrides), "got": Value::Object(got)}));
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;

    use wiremock::matchers::{method, path, query_param};
    use wiremock::{Mock, MockServer, Request, ResponseTemplate};

    use crate::core::config::{Codebase, Device, Llm, Wiki};

    fn test_settings(base_url: &str, username: &str, password: &str) -> Settings {
        Settings {
            device: Some(Device { base_url: base_url.to_owned(), username: username.to_owned(), password: password.to_owned(), timeout: 5.0 }),
            wiki: Wiki {
                en_base: "https://wiki.instar.com/en".into(),
                de_base: "https://wiki.instar.com/de".into(),
                en_search: "https://search.instar.wiki/wiki_en/_search".into(),
                de_search: "https://search.instar.wiki/wiki_de/_search".into(),
            },
            llm: Llm {
                model: "test-model".into(),
                temperature: 0.6,
                top_p: 0.95,
                base_url: "http://localhost:11434/v1".into(),
                api_key: "ollama".into(),
            },
            codebase: Codebase {
                collection: "test".into(),
                db_dir: PathBuf::from("data"),
                assets_dir: PathBuf::from("assets"),
                embedding_model: "test".into(),
                embedding_base_url: String::new(),
            },
            max_plan_age_seconds: 600,
            max_response_length: 10_000,
        }
    }

    fn no_camera_settings() -> Settings {
        let mut s = test_settings("http://127.0.0.1:9", "admin", "x");
        s.device = None;
        s
    }

    /// Wire-format body with one field per line (the real camera's shape).
    fn odattr_body(enable: &str) -> String {
        format!("cmd=\"getodattr\";\nenable=\"{enable}\";\nresponse=\"200\";\n")
    }

    fn mdattr_body(area1_enable: &str) -> String {
        [
            "cmd=\"getmdattr\";",
            &format!("enable[1]=\"{area1_enable}\";"),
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

    /// The query component of a wiremock `Request` (None when the URL has none).
    fn query_of(req: &wiremock::Request) -> Option<String> {
        req.url.query().map(str::to_owned)
    }

    fn parse_query(qs: &str) -> Fields {
        // percent-decode the wire form (`%2C` → `,` — servers unescape both)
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
        qs.split('&')
            .filter(|kv| !kv.is_empty())
            .map(|kv| {
                let (k, v) = kv.split_once('=').map_or((kv.to_string(), String::new()), |(k, v)| (k.to_string(), v.to_string()));
                (decode(&k), decode(&v))
            })
            .collect()
    }

    /// Stateful camera simulation: reads reflect the current state, and the
    /// first `set*` write flips it (write-then-read-back). wiremock has no
    /// response queue, and the pre- and post-write read requests are
    /// byte-identical, so a dynamic `Respond` is the only faithful way to
    /// line them up. The write's successful response uses the REAL camera's
    /// body (`response="200"` — confirmed wire capture).
    async fn stateful_camera(server: &MockServer, before: &str, after: &str) {
        let before = before.to_owned();
        let after = after.to_owned();
        let applied = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let gate = applied.clone();
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .respond_with(move |req: &Request| {
                let q = req.url.query().unwrap_or_default();
                if q.contains("cmd=set") {
                    gate.store(true, std::sync::atomic::Ordering::SeqCst);
                    ResponseTemplate::new(200).set_body_string(r#"response="200";"#)
                } else {
                    let body = if gate.load(std::sync::atomic::Ordering::SeqCst) { &after } else { &before };
                    ResponseTemplate::new(200).set_body_string(body.clone())
                }
            })
            .mount(server)
            .await;
    }

    #[tokio::test]
    async fn read_command_sends_cgi_name_user_agent_and_basic_auth() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "getodattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(odattr_body("0")))
            .expect(1)
            .mount(&server)
            .await;

        let settings = test_settings(&server.uri(), "admin", "secret");
        let body = read_command(&settings, "odattr").await.expect("read");
        assert!(body.contains(r#"cmd="getodattr""#));

        let received = server.received_requests().await.unwrap();
        assert_eq!(received.len(), 1);
        let headers = &received[0].headers;
        assert_eq!(
            headers.get("user-agent").and_then(|v| v.to_str().ok()),
            Some("INSTAR-Config-Agent/1.0"),
        );
        // `base64.b64encode(b"admin:secret")` (verified against the Python
        // reference implementation, so this is the exact wire string).
        assert_eq!(
            headers.get("authorization").and_then(|v| v.to_str().ok()),
            Some("Basic YWRtaW46c2VjcmV0"),
        );
    }

    #[tokio::test]
    async fn read_command_unknown_id_lists_known_commands_in_registry_order() {
        let settings = no_camera_settings(); // no HTTP can be attempted
        let err = read_command(&settings, "nope").await.expect_err("unknown id");
        let known = all().iter().map(|c| c.id.as_str()).collect::<Vec<_>>().join(", ");
        assert_eq!(err, format!("Unknown command 'nope'. Known: {known}"));
    }

    #[tokio::test]
    async fn read_command_unconfigured_camera_reports_no_camera_message() {
        let settings = no_camera_settings();
        let err = read_command(&settings, "odattr").await.expect_err("no camera");
        assert_eq!(err, NO_CAMERA_MESSAGE);
    }

    #[tokio::test]
    async fn device_request_tolerates_non_200_and_empty_body() {
        // non-200 → readable status error
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .respond_with(ResponseTemplate::new(500))
            .mount(&server)
            .await;
        let settings = test_settings(&server.uri(), "admin", "x");
        let err = read_command(&settings, "odattr").await.expect_err("non-200");
        assert_eq!(err, "Device returned HTTP 500");

        // empty 200 body → treated as a failure, never fed up as empty state
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .respond_with(ResponseTemplate::new(200)) // 200 + empty body
            .mount(&server)
            .await;
        let settings = test_settings(&server.uri(), "admin", "x");
        let err = read_command(&settings, "odattr").await.expect_err("empty body");
        assert_eq!(err, "Device returned an empty response (check URL and credentials)");
    }

    #[tokio::test]
    async fn device_request_refuses_bad_cgi_paths() {
        let settings = test_settings("http://127.0.0.1:9", "admin", "x");
        let err = device_request(&settings, "param.cgi", &[]).await.expect_err("no leading slash");
        assert_eq!(err, "Invalid CGI path: 'param.cgi'");
        let err = device_request(&settings, "//param.cgi", &[]).await.expect_err("double slash");
        assert_eq!(err, "Invalid CGI path: '//param.cgi'");
    }

    #[tokio::test]
    async fn current_state_flat_strips_protocol_noise() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "getodattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(odattr_body("0")))
            .mount(&server)
            .await;

        let settings = test_settings(&server.uri(), "admin", "x");
        let state = current_state(&settings, "odattr").await.expect("read");
        assert_eq!(state, json!({"fields": {"enable": "0"}}));
    }

    #[tokio::test]
    async fn current_state_group_returns_key_field_and_groups() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "getmdattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(mdattr_body("0")))
            .mount(&server)
            .await;

        let settings = test_settings(&server.uri(), "admin", "x");
        let state = current_state(&settings, "mdattr").await.expect("read");
        let groups = state.get("groups").and_then(Value::as_object).expect("groups object");
        assert_eq!(state.get("key_field"), Some(&json!("area")));
        let area1 = groups.get("1").and_then(Value::as_object).expect("area 1");
        assert_eq!(area1.get("enable"), Some(&json!("0")));
        assert_eq!(area1.get("rect"), Some(&json!("1")));
        assert!(!groups.contains_key("response"));
    }

    // ── execute_plan ────────────────────────────────────────────────────────

    #[tokio::test]
    async fn execute_plan_happy_path_writes_once_and_verifies() {
        let server = MockServer::start().await;
        // the camera's state: `enable=0` until the write, `enable=1` after
        stateful_camera(&server, &mdattr_body("0"), &mdattr_body("1")).await;

        let settings = test_settings(&server.uri(), "admin", "x");
        let result = execute_plan(&settings, &json!([
            {"command_id": "mdattr", "key": 1, "params": {"enable": "1"}}
        ]))
        .await;

        assert_eq!(result.get("ok"), Some(&json!(true)), "full result: {result}");
        assert_eq!(
            result.get("results"),
            Some(&json!([{"command": "mdattr/1", "applied": true}])),
        );
        let verification = result.get("verification").and_then(Value::as_object).expect("verification");
        let entry = verification.get("mdattr/1").expect("entry");
        assert_eq!(entry.get("verified"), Some(&json!(true)));
        assert_eq!(entry.get("expected"), Some(&json!({"enable": "1"})));
        assert_eq!(entry.get("got"), Some(&json!({"enable": "1"})));
        assert!(result.get("executed_at").is_some(), "success carries executed_at");
        assert!(result.get("warning").is_none());

        // the write carries EXACTLY the full merged field set (golden)
        let received = server.received_requests().await.unwrap();
        let write = received
            .iter()
            .find(|r| query_of(r).is_some_and(|q| q.contains("cmd=setmdattr")))
            .expect("one write reached the device");
        let params = parse_query(query_of(write).expect("query").as_str());
        // The map equality below is ORDER-BLIND; the order itself is the
        // protocol contract (the camera refuses a write whose query doesn't
        // lead with `cmd` — live-verified), so it's pinned separately.
        assert_eq!(
            params,
            Fields::from_iter([
                ("area".into(), "1".into()),
                ("cmd".into(), "setmdattr".into()),
                ("enable".into(), "1".into()),
                ("h".into(), "1080".into()),
                ("name".into(), String::new()),
                ("polyX".into(), "0,960,960,0".into()),
                ("polyY".into(), "0,0,1080,1080".into()),
                ("rect".into(), "1".into()),
                ("s".into(), "80".into()),
                ("w".into(), "960".into()),
                ("x".into(), "0".into()),
                ("y".into(), "0".into()),
            ])
        );
        let wire_query = query_of(write).expect("query on the write");
        assert!(wire_query.starts_with("cmd=setmdattr"), "cmd must lead the query: {wire_query}");
        // exactly two reads (current state + read-back), one write
        assert_eq!(received.len(), 3, "read, write, read-back: {received:?}");
    }

    #[tokio::test]
    async fn execute_plan_flat_writes_the_minimal_param_set() {
        let server = MockServer::start().await;
        // the camera's state: `enable=0` until the write, `enable=1` after
        stateful_camera(&server, &odattr_body("0"), &odattr_body("1")).await;

        let settings = test_settings(&server.uri(), "admin", "x");
        let result = execute_plan(&settings, &json!([
            {"command_id": "odattr", "params": {"enable": "1"}}
        ]))
        .await;

        assert_eq!(result.get("ok"), Some(&json!(true)), "full result: {result}");
        let verification = result.get("verification").and_then(Value::as_object).expect("verification");
        let entry = verification.get("odattr").expect("flat entry, no key in the label");
        assert_eq!(entry.get("verified"), Some(&json!(true)));

        let received = server.received_requests().await.unwrap();
        let write = received
            .iter()
            .find(|r| query_of(r).is_some_and(|q| q.contains("cmd=setodattr")))
            .expect("write reached the device");
        assert_eq!(
            parse_query(query_of(write).expect("query").as_str()),
            Fields::from_iter([("cmd".into(), "setodattr".into()), ("enable".into(), "1".into())]),
        );
        assert!(
            query_of(write).expect("query").starts_with("cmd=setodattr"),
            "cmd must lead flat writes too: {:?}",
            query_of(write)
        );
    }

    #[tokio::test]
    async fn execute_plan_rejects_an_invalid_plan_before_any_io() {
        let server = MockServer::start().await;
        let settings = test_settings(&server.uri(), "admin", "x");
        let result = execute_plan(&settings, &json!([
            {"command_id": "set_firmware", "params": {"version": "2.0"}}
        ]))
        .await;
        assert_eq!(result.get("ok"), Some(&json!(false)));
        let error = result.get("error").and_then(Value::as_str).expect("error");
        assert!(error.starts_with("Plan validation failed:"), "got: {error}");
        assert!(server.received_requests().await.unwrap().is_empty(), "no device IO");
    }

    #[tokio::test]
    async fn execute_plan_without_current_state_aborts_before_any_write() {
        let server = MockServer::start().await;
        // the camera answers with an area-1-only body: proposed area 2 has
        // no current state
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "getmdattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(mdattr_body("0")))
            .mount(&server)
            .await;

        let settings = test_settings(&server.uri(), "admin", "x");
        let result = execute_plan(&settings, &json!([
            {"command_id": "mdattr", "key": 2, "params": {"enable": "1"}}
        ]))
        .await;

        assert_eq!(result.get("ok"), Some(&json!(false)));
        assert_eq!(
            result.get("error"),
            Some(&json!("mdattr: no current state found for area='2'. Nothing was written.")),
            "full result: {result}"
        );
        assert_eq!(result.get("warning").and_then(Value::as_str), Some(PARTIAL_WARNING));
        let received = server.received_requests().await.unwrap();
        assert_eq!(received.len(), 1, "only the read happened, no write");
    }

    #[tokio::test]
    async fn execute_plan_read_failure_reports_and_writes_nothing() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .respond_with(ResponseTemplate::new(500))
            .mount(&server)
            .await;

        let settings = test_settings(&server.uri(), "admin", "x");
        let result = execute_plan(&settings, &json!([
            {"command_id": "odattr", "params": {"enable": "1"}}
        ]))
        .await;

        assert_eq!(result.get("ok"), Some(&json!(false)));
        assert_eq!(
            result.get("error"),
            Some(&json!("Could not read current state of odattr: Device returned HTTP 500. Nothing was written.")),
            "full result: {result}"
        );
    }

    #[tokio::test]
    async fn execute_plan_write_failure_stops_and_flags_partial() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "getmdattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(mdattr_body("0")))
            .mount(&server)
            .await;
        // the write itself is refused by the device
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "setmdattr"))
            .respond_with(ResponseTemplate::new(500))
            .mount(&server)
            .await;

        let settings = test_settings(&server.uri(), "admin", "x");
        let result = execute_plan(&settings, &json!([
            {"command_id": "mdattr", "key": 1, "params": {"enable": "1"}}
        ]))
        .await;

        assert_eq!(result.get("ok"), Some(&json!(false)));
        assert_eq!(
            result.get("results"),
            Some(&json!([
                {"command": "mdattr/1", "applied": false, "error": "Device returned HTTP 500"}
            ])),
            "full result: {result}"
        );
        assert_eq!(result.get("warning").and_then(Value::as_str), Some(STOPPED_WARNING));
        assert!(result.get("verification").is_none(), "no verification after a failed write");
    }

    #[tokio::test]
    async fn execute_plan_verification_mismatch_warns() {
        let server = MockServer::start().await;
        // both reads return the OLD value: the write landed (per the mock)
        // but the camera disagrees with the proposal
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "getodattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(odattr_body("0")))
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "setodattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string("response=\"200\";"))
            .mount(&server)
            .await;

        let settings = test_settings(&server.uri(), "admin", "x");
        let result = execute_plan(&settings, &json!([
            {"command_id": "odattr", "params": {"enable": "1"}}
        ]))
        .await;

        assert_eq!(result.get("ok"), Some(&json!(false)));
        let verification = result.get("verification").and_then(Value::as_object).expect("verification");
        let entry = verification.get("odattr").expect("entry");
        assert_eq!(entry.get("verified"), Some(&json!(false)));
        assert_eq!(entry.get("expected"), Some(&json!({"enable": "1"})));
        assert_eq!(entry.get("got"), Some(&json!({"enable": "0"})));
        assert_eq!(result.get("warning").and_then(Value::as_str), Some(MISMATCH_WARNING));
        assert!(result.get("executed_at").is_none());
    }

    /// The real incident: the camera accepted the HTTP request (200) but
    /// REFUSED the write, signalling it in the body (`response="301"`) and
    /// leaving the value unchanged. The client must surface that as a failed
    /// write — never `applied: true` followed by a baffling read-back.
    #[tokio::test]
    async fn execute_plan_surfaces_a_camera_refused_write() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "getodattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(odattr_body("0")))
            .mount(&server)
            .await;
        // the camera's REAL refusal shape (wire-captured against the device)
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "setodattr"))
            .respond_with(ResponseTemplate::new(200)
                .insert_header("Content-Type", "text/plain; charset=utf-8")
                .set_body_string(r#"cmd="";
response="301";"#))
            .mount(&server)
            .await;

        let settings = test_settings(&server.uri(), "admin", "x");
        let result = execute_plan(&settings, &json!([
            {"command_id": "odattr", "params": {"enable": "1"}}
        ]))
        .await;

        assert_eq!(result.get("ok"), Some(&json!(false)));
        assert_eq!(
            result.get("results"),
            Some(&json!([
                {"command": "odattr", "applied": false, "error": "Device rejected the request (response='301')"}
            ])),
            "the refusal is reported as a failed write: {result}"
        );
        assert_eq!(result.get("warning").and_then(Value::as_str), Some(STOPPED_WARNING));
        assert!(result.get("verification").is_none(), "no verification after a refused write");
    }

    #[tokio::test]
    async fn execute_plan_unconfigured_camera_reports_the_no_camera_error() {
        let settings = no_camera_settings();
        let result = execute_plan(&settings, &json!([
            {"command_id": "odattr", "params": {"enable": "1"}}
        ]))
        .await;
        assert_eq!(result.get("ok"), Some(&json!(false)));
        assert_eq!(
            result.get("error"),
            Some(&json!(format!("Could not read current state of odattr: {NO_CAMERA_MESSAGE}. Nothing was written."))),
            "full result: {result}"
        );
    }

    #[tokio::test]
    async fn read_command_with_a_single_credential_sends_no_authorization() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(CGI_PATH))
            .and(query_param("cmd", "getodattr"))
            .respond_with(ResponseTemplate::new(200).set_body_string(odattr_body("0")))
            .expect(1)
            .mount(&server)
            .await;

        // username without a password (Python: `if username and password`)
        let settings = test_settings(&server.uri(), "admin", "");
        read_command(&settings, "odattr").await.expect("read");

        let received = server.received_requests().await.unwrap();
        assert!(
            received[0].headers.get("authorization").is_none(),
            "no Authorization header expected with a single credential: {:?}",
            received[0].headers
        );
    }

    /// The real wire format is one field per line (see the Python tests).
    fn md_body(enables: &[&str]) -> String {
        let mut lines = String::from("cmd=\"getmdattr\";\n");
        for (area, enable) in enables.iter().enumerate().map(|(i, e)| (i + 1, e)) {
            lines.push_str(&format!(
                "enable[{area}]=\"{enable}\";\nrect[{area}]=\"1\";\ns[{area}]=\"80\";\n"
            ));
        }
        lines.push_str("response=\"200\";\n");
        lines
    }

    #[test]
    fn parse_flat_extracts_fields_and_ignores_indexed_lines() {
        let body = "cmd=\"getodattr\";\nenable=\"0\";\nresponse=\"200\";\n";
        let fields = parse_flat(body);
        assert_eq!(fields.get("cmd"), Some(&"getodattr".to_owned()));
        assert_eq!(fields.get("enable"), Some(&"0".to_owned()));
        assert_eq!(fields.get("response"), Some(&"200".to_owned()));
        assert_eq!(fields.len(), 3);

        // an indexed line must not be folded into the flat map
        let body2 = "enable=\"1\";\nenable[2]=\"0\";\n";
        let flat = parse_flat(body2);
        assert_eq!(flat, Fields::from_iter([("enable".to_owned(), "1".to_owned())]));
    }

    #[test]
    fn parse_group_parses_areas_and_ignores_response_line() {
        let body = md_body(&["0", "0", "1"]);
        let groups = parse_group(&body);
        assert_eq!(
            groups.keys().cloned().collect::<Vec<_>>(),
            ["1", "2", "3"],
            "areas 1..3, no response leak"
        );
        let area3 = &groups["3"];
        assert_eq!(area3.get("enable"), Some(&"1".to_owned()));
        assert_eq!(area3.get("rect"), Some(&"1".to_owned()));
        assert_eq!(area3.get("s"), Some(&"80".to_owned()));
        assert!(!area3.contains_key("response"));
    }

    #[test]
    fn parse_group_handles_string_sections() {
        let body = "cmd=\"getsdaction\";\nenable['snap']=\"0\";\ninterval['snap']=\"15\";\nenable['rec']=\"1\";\ninterval['rec']=\"0\";\nresponse=\"200\";\n";
        let groups = parse_group(body);
        assert_eq!(groups["snap"], Fields::from_iter([("enable".to_owned(), "0".to_owned()), ("interval".to_owned(), "15".to_owned())]));
        assert_eq!(groups["rec"], Fields::from_iter([("enable".to_owned(), "1".to_owned()), ("interval".to_owned(), "0".to_owned())]));
        assert!(!groups.contains_key("response"));
    }

    #[test]
    fn build_write_flat_omits_key_and_merges_overrides_in_order() {
        let command = by_id("odattr").expect("odattr registered");
        let current: Fields = [("enable".to_owned(), "0".to_owned())].into_iter().collect();
        let overrides: Fields = [("enable".to_owned(), "1".to_owned())].into_iter().collect();
        let params = build_write(command, None, &current, &overrides).expect("flat build");
        // ordered (cmd first, override applied in place):
        assert_eq!(
            params,
            vec![("cmd".to_owned(), "setodattr".to_owned()), ("enable".to_owned(), "1".to_owned())]
        );
    }

    #[test]
    fn build_write_group_puts_cmd_before_the_key_in_wire_order() {
        // `area` sorts ALPHABETICALLY before `cmd` — the exact case the original
        // bug tripped on (an unordered map put `cmd` mid-query and the camera
        // refused the write with response="301").
        let command = by_id("mdattr").expect("mdattr registered");
        let current: Fields = [("enable".to_owned(), "0".to_owned()), ("s".to_owned(), "80".to_owned())].into_iter().collect();
        let overrides: Fields = [("s".to_owned(), "85".to_owned())].into_iter().collect();
        let params = build_write(command, Some("3"), &current, &overrides).expect("group build");
        assert_eq!(
            params,
            vec![
                ("cmd".to_owned(), "setmdattr".to_owned()),
                ("area".to_owned(), "3".to_owned()),
                ("enable".to_owned(), "0".to_owned()),
                ("s".to_owned(), "85".to_owned()),
            ]
        );
    }

    #[test]
    fn build_write_group_requires_key() {
        let command = by_id("mdattr").expect("mdattr registered");
        let current: Fields = [("enable".to_owned(), "0".to_owned())].into_iter().collect();
        let overrides: Fields = [("enable".to_owned(), "1".to_owned())].into_iter().collect();
        let err = build_write(command, None, &current, &overrides).expect_err("no key");
        assert!(err.contains("missing its key"), "got: {err}");
    }
}
