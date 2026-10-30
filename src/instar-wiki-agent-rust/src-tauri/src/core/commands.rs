//! Static registry of the CGI commands the agent may read and set, ported 1:1
//! from `commands.py` (the model-visible error strings are identical, so the
//! LLM's behavior matches the Python app).
//!
//! Pure module: no I/O, no network. It describes every allowed command, its
//! fields, and the deterministic value ranges each field accepts, so the LLM
//! can never build a malformed write and validation is total and predictable.
//!
//! Command families (three "scopes"):
//!
//! * `flat`  — a single set of fields, e.g. setodattr (enable).
//! * `group` — fields are grouped under a key:
//!   * by integer area  — setmdattr (area 1..8), setcoverattr (area 1..8)
//!   * by string label  — setsdaction (type snap/rec/timersnap),
//!   setscheduleex (ename planrec/snap)
//!
//! Reads are the same command with the `get` prefix and no parameters
//! (e.g. `getmdattr`).

use serde_json::Value;
use thiserror::Error;

/// This camera's 4K frame. Coordinate/polygon/geometry bounds are resolved
/// from these (the INSTAR reference expresses them as FRAME_MAX_SIZE_W/_H).
pub const FRAME_WIDTH: i64 = 3840;
pub const FRAME_HEIGHT: i64 = 2160;

/// A valid INSTAR area number (1..8).
pub const AREA_MIN: i64 = 1;
pub const AREA_MAX: i64 = 8;

/// A single plan may bundle several changes; cap it so one bad batch can't
/// balloon.
pub const MAX_CHANGES_PER_PLAN: usize = 16;

/// A validation failure (the message is shown to the model — parity with the
/// Python `ValueError` messages is a requirement).
#[derive(Debug, Clone, PartialEq, Error)]
#[error("{message}")]
pub struct CommandError {
    pub message: String,
}

impl CommandError {
    fn new(message: impl Into<String>) -> Self {
        Self { message: message.into() }
    }
}

fn err(message: impl Into<String>) -> CommandError {
    CommandError::new(message)
}

/// Python-`repr()` equivalent for JSON values in error messages (bools read
/// `True`/`False`, strings single-quoted), so a rejected value renders the
/// same way the model saw it in Python.
fn py_repr(value: &Value) -> String {
    match value {
        Value::Bool(b) => if *b { "True".into() } else { "False".into() },
        Value::String(s) => format!("'{s}'"),
        Value::Number(n) => n.to_string(),
        Value::Null => "None".into(),
        Value::Array(items) => format!("[{}]", items.iter().map(py_repr).collect::<Vec<_>>().join(", ")),
        other => other.to_string(),
    }
}

/// Python-`str()` equivalent for rendering values inside `f"{v}"` fragments
/// (used by `format_change_lines`).
fn py_str(value: &Value) -> String {
    match value {
        Value::Bool(b) => if *b { "True".into() } else { "False".into() },
        Value::String(s) => s.clone(),
        Value::Number(n) => n.to_string(),
        Value::Null => "None".into(),
        other => other.to_string(),
    }
}

// ── Field kinds ──────────────────────────────────────────────────────────────

/// The deterministic value classes a field can take.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    /// "0" | "1"
    Toggle,
    /// int within [min_value, max_value]
    Integer,
    /// one of `choices`
    Choice,
    /// free text, length <= max_length
    Text,
    /// 6 hex digits (e.g. a colour)
    Hex,
    /// exactly 4 comma-separated ints, each within [0, max_value]
    Polygon,
    /// exactly 96 "P"/"N" characters (15-minute slots)
    Schedule,
}

/// One settable field of a command, with deterministic allowed values.
#[derive(Debug, Clone, PartialEq)]
pub struct FieldSpec {
    pub name: String,
    pub description: String,
    pub kind: Kind,
    pub min_value: Option<i64>,
    pub max_value: Option<i64>,
    pub choices: Vec<String>,
    pub max_length: Option<usize>,
}

impl FieldSpec {
    /// Human-readable bounds for errors/prompts (verbatim shapes from
    /// `FieldSpec.bounds_text`).
    #[must_use]
    pub fn bounds_text(&self) -> String {
        match self.kind {
            Kind::Toggle => "0 or 1".into(),
            Kind::Choice => self.choices.join(" / "),
            Kind::Integer => {
                let lo = self.min_value.unwrap_or(0);
                let hi = self.max_value.map(|v| v.to_string()).unwrap_or_else(|| "∞".into());
                format!("{lo}..{hi}")
            }
            Kind::Text => format!("up to {} characters", self.max_length.map(|v| v.to_string()).unwrap_or_else(|| "?".into())),
            Kind::Hex => "6 hex digits, e.g. 000000".into(),
            Kind::Polygon => {
                let hi = self.max_value.map(|v| v.to_string()).unwrap_or_else(|| "∞".into());
                format!("4 comma-separated ints, each 0..{hi}")
            }
            Kind::Schedule => "exactly 96 characters of \"P\" (armed) / \"N\" (disarmed)".into(),
        }
    }

    /// Validate a proposed value and return its canonical string form.
    pub fn validate(&self, raw: &Value) -> Result<String, CommandError> {
        // `isinstance(raw, bool) or not isinstance(raw, (str, int))` — bool is
        // an int in Python, so it must be rejected before the number check.
        let is_int = matches!(raw, Value::Number(n) if n.is_i64() || n.is_u64());
        if raw.is_boolean() || !(raw.is_string() || is_int) {
            return Err(err(format!(
                "{}: value must be a number or string (allowed: {}), got {}",
                self.name,
                self.bounds_text(),
                py_repr(raw)
            )));
        }
        let value = if let Some(s) = raw.as_str() {
            let s = s.trim();
            if s.is_empty() {
                return Err(err(format!("{}: value must not be empty", self.name)));
            }
            s.to_owned()
        } else {
            // Checked above to be an integer.
            (raw.as_i64().or_else(|| raw.as_u64().map(|u| i64::try_from(u).unwrap_or_default())))
                .expect("numeric branch")
                .to_string()
        };

        match self.kind {
            Kind::Toggle => {
                if value != "0" && value != "1" {
                    return Err(err(format!("{}: must be 0 or 1, got '{value}'", self.name)));
                }
                Ok(value)
            }
            Kind::Integer => {
                let number: i64 = value.parse().map_err(|_| {
                    err(format!(
                        "{}: must be an integer ({}), got '{value}'",
                        self.name,
                        self.bounds_text()
                    ))
                })?;
                let lo = self.min_value.unwrap_or(number);
                let hi = self.max_value.unwrap_or(number);
                if number < lo || number > hi {
                    return Err(err(format!("{}: must be {}, got '{value}'", self.name, self.bounds_text())));
                }
                Ok(number.to_string())
            }
            Kind::Choice => {
                if !self.choices.iter().any(|c| c == &value) {
                    return Err(err(format!("{}: must be one of {}, got '{value}'", self.name, self.bounds_text())));
                }
                Ok(value)
            }
            Kind::Text => {
                if let Some(max) = self.max_length {
                    if value.chars().count() > max {
                        return Err(err(format!("{}: must be {}, got '{value}'", self.name, self.bounds_text())));
                    }
                }
                Ok(value)
            }
            Kind::Hex => {
                let six_hex = value.len() == 6
                    && value
                        .bytes()
                        .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f' | b'A'..=b'F'));
                if !six_hex {
                    return Err(err(format!("{}: must be 6 hex digits (e.g. 000000), got '{value}'", self.name)));
                }
                Ok(value.to_lowercase())
            }
            Kind::Polygon => {
                let parts: Vec<String> = value.split(',').map(str::trim).map(str::to_owned).collect();
                if parts.len() != 4 {
                    return Err(err(format!("{}: needs exactly 4 comma-separated ints, got '{value}'", self.name)));
                }
                let hi = self.max_value.unwrap_or(1_000_000_000);
                let mut coords = Vec::with_capacity(4);
                for part in &parts {
                    let coord: i64 = part.parse().map_err(|_| {
                        err(format!("{}: needs exactly 4 comma-separated ints, got '{value}'", self.name))
                    })?;
                    if coord < 0 || coord > hi {
                        return Err(err(format!("{}: coordinate out of range 0..{hi}: {coord}", self.name)));
                    }
                    coords.push(coord.to_string());
                }
                Ok(coords.join(","))
            }
            Kind::Schedule => {
                let valid = value.chars().count() == 96
                    && value.bytes().all(|b| b == b'P' || b == b'N');
                if !valid {
                    return Err(err(format!(
                        "{}: must be exactly 96 'P'/'N' characters, got a value of length {}",
                        self.name,
                        value.chars().count()
                    )));
                }
                Ok(value)
            }
        }
    }
}

// ── Command ──────────────────────────────────────────────────────────────────

/// flat = a single set of fields, group = fields grouped under a key.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Scope {
    Flat,
    Group,
}

/// A single allowed CGI command (its set + get forms).
#[derive(Debug, Clone, PartialEq)]
pub struct CameraCommand {
    /// Stable id used in plans and the prompt, e.g. "mdattr".
    pub id: String,
    pub description: String,
    pub scope: Scope,
    /// Present only for group-scoped commands: "area" (int), "type" or
    /// "ename" (string labels).
    pub key_field: Option<String>,
    pub key_choices: Vec<String>,
    pub key_min: Option<i64>,
    pub key_max: Option<i64>,
    pub fields: Vec<FieldSpec>,
}

impl CameraCommand {
    #[must_use]
    pub fn set_cgi(&self) -> String {
        format!("set{}", self.id)
    }

    #[must_use]
    pub fn get_cgi(&self) -> String {
        format!("get{}", self.id)
    }

    fn field(&self, name: &str) -> Option<&FieldSpec> {
        self.fields.iter().find(|f| f.name == name)
    }

    /// Validate + normalize the group key (area number or section label).
    pub fn validate_key(&self, raw: &Value) -> Result<String, CommandError> {
        if self.scope != Scope::Group {
            return Err(err(format!("{}: is not a group command, no key expected", self.id)));
        }
        let key_field = self.key_field.clone().unwrap_or_default();
        let is_int = matches!(raw, Value::Number(n) if n.is_i64() || n.is_u64());
        if raw.is_boolean() || !(raw.is_string() || is_int) {
            return Err(err(format!("{}.{}: got {}", self.id, key_field, py_repr(raw))));
        }
        let value = if let Some(s) = raw.as_str() {
            s.trim().to_owned()
        } else {
            (raw.as_i64().or_else(|| raw.as_u64().map(|u| i64::try_from(u).unwrap_or_default())))
                .expect("numeric branch")
                .to_string()
        };
        if let Some(choice) = self.key_choices.iter().find(|c| **c == value) {
            return Ok(choice.clone());
        }
        let number: i64 = match value.parse() {
            Ok(n) => n,
            Err(_) => {
                let allowed = if self.key_choices.is_empty() {
                    format!("{}..{}", self.key_min.unwrap_or_default(), self.key_max.unwrap_or_default())
                } else {
                    self.key_choices.join(" / ")
                };
                return Err(err(format!("{}.{}: must be {allowed}, got '{value}'", self.id, key_field)));
            }
        };
        let lo = self.key_min.unwrap_or(number);
        let hi = self.key_max.unwrap_or(number);
        if number < lo || number > hi {
            return Err(err(format!("{}.{}: must be {lo}..{hi}, got '{value}'", self.id, key_field)));
        }
        Ok(number.to_string())
    }

    /// Validate a field→value mapping and return canonical, sorted (field,
    /// value) pairs.
    pub fn validate_params(
        &self,
        params: &Value,
    ) -> Result<Vec<(String, String)>, CommandError> {
        let Some(map) = params.as_object() else {
            let known = self.fields.iter().map(|f| f.name.clone()).collect::<Vec<_>>().join(", ");
            return Err(err(format!("{}: need at least one param (allowed: {known})", self.id)));
        };
        if map.is_empty() {
            let known = self.fields.iter().map(|f| f.name.clone()).collect::<Vec<_>>().join(", ");
            return Err(err(format!("{}: need at least one param (allowed: {known})", self.id)));
        }
        let known_names: Vec<&str> = self.fields.iter().map(|f| f.name.as_str()).collect();
        let mut unknown: Vec<&String> = map
            .keys()
            .filter(|k| !known_names.contains(&k.as_str()))
            .collect();
        unknown.sort();
        if !unknown.is_empty() {
            let allowed = known_names.join(", ");
            let names = unknown.iter().map(|s| s.as_str()).collect::<Vec<_>>().join(", ");
            return Err(err(format!("{}: unsupported field(s): {names}. Allowed: {allowed}", self.id)));
        }
        // Validate in the model's field order (first bad field wins, like
        // Python's dict iteration), then sort the result.
        let mut clean = Vec::with_capacity(map.len());
        for (name, value) in map {
            let field = self.field(name).expect("checked above");
            clean.push((name.clone(), field.validate(value)?));
        }
        clean.sort_by(|a, b| a.0.cmp(&b.0));
        Ok(clean)
    }

    /// One-line-per-command rendering for the system prompt / tool docs.
    #[must_use]
    pub fn brief(&self) -> String {
        let mut lines = vec![format!(
            "- {} (set: {}, get: {}) - {}",
            self.id,
            self.set_cgi(),
            self.get_cgi(),
            self.description
        )];
        if self.scope == Scope::Group {
            if let Some(key_field) = &self.key_field {
                let key_desc = if self.key_choices.is_empty() {
                    format!("{}..{}", self.key_min.unwrap_or(0), self.key_max.map(|v| v.to_string()).unwrap_or_else(|| "?".into()))
                } else {
                    self.key_choices.join(" / ")
                };
                lines.push(format!("    key: {key_field} = {key_desc}"));
            }
        }
        for field in &self.fields {
            lines.push(format!(
                "    {} [{}]: {}",
                field.name,
                field.bounds_text(),
                field.description
            ));
        }
        lines.join("\n")
    }
}

// ── The registry ─────────────────────────────────────────────────────────────

fn toggle(name: &str, description: &str) -> FieldSpec {
    FieldSpec { name: name.into(), description: description.into(), kind: Kind::Toggle, min_value: None, max_value: None, choices: Vec::new(), max_length: None }
}

fn int_field(name: &str, description: &str, lo: i64, hi: i64) -> FieldSpec {
    FieldSpec { name: name.into(), description: description.into(), kind: Kind::Integer, min_value: Some(lo), max_value: Some(hi), choices: Vec::new(), max_length: None }
}

fn choice(name: &str, description: &str, choices: &[&str]) -> FieldSpec {
    FieldSpec { name: name.into(), description: description.into(), kind: Kind::Choice, min_value: None, max_value: None, choices: choices.iter().map(|c| c.to_string()).collect(), max_length: None }
}

fn hex_field(name: &str, description: &str) -> FieldSpec {
    FieldSpec { name: name.into(), description: description.into(), kind: Kind::Hex, min_value: None, max_value: None, choices: Vec::new(), max_length: None }
}

fn polygon(name: &str, description: &str, hi: i64) -> FieldSpec {
    FieldSpec { name: name.into(), description: description.into(), kind: Kind::Polygon, min_value: None, max_value: Some(hi), choices: Vec::new(), max_length: None }
}

fn schedule(name: &str, description: &str) -> FieldSpec {
    FieldSpec { name: name.into(), description: description.into(), kind: Kind::Schedule, min_value: None, max_value: None, choices: Vec::new(), max_length: None }
}

fn text_field(name: &str, description: &str, max_length: usize) -> FieldSpec {
    FieldSpec { name: name.into(), description: description.into(), kind: Kind::Text, min_value: None, max_value: None, choices: Vec::new(), max_length: Some(max_length) }
}

fn command(id: &str, description: &str, fields: Vec<FieldSpec>) -> CameraCommand {
    CameraCommand { id: id.into(), description: description.into(), scope: Scope::Flat, key_field: None, key_choices: Vec::new(), key_min: None, key_max: None, fields }
}

fn key_group(
    id: &str,
    description: &str,
    key_field: &str,
    key_choices: Option<Vec<String>>,
    key_min: Option<i64>,
    key_max: Option<i64>,
    fields: Vec<FieldSpec>,
) -> CameraCommand {
    CameraCommand { id: id.into(), description: description.into(), scope: Scope::Group, key_field: Some(key_field.into()), key_choices: key_choices.unwrap_or_default(), key_min, key_max, fields }
}

/// The full registry, in the same order as `commands.py::COMMANDS`.
static COMMANDS: std::sync::OnceLock<Vec<CameraCommand>> = std::sync::OnceLock::new();

fn build_registry() -> Vec<CameraCommand> {
    let out = vec![
        command(
            "alarmattr",
            "Master alarm settings: arm state and object/PIR linking.",
            vec![
                toggle("armed", "Arm or completely disable the alarm."),
                toggle("linkperson", "Link alarm with person detection (AND)."),
                toggle("linkvehicle", "Link alarm with vehicle detection (AND)."),
                toggle("linkanimal", "Link alarm with animal detection (AND)."),
                toggle("linkpir", "Link alarm with the PIR sensor (AND)."),
                int_field("linkpirareas", "PIR areas to link: 0 = all, or a specific area.", 0, 15),
            ],
        ),
        command(
            "odattr",
            "Enable or disable Object Detection (person/vehicle/animal).",
            vec![toggle("enable", "Enable / disable Object Detection.")],
        ),
        command(
            "maaction",
            "Motion-alarm Email action: enable and cooldown interval.",
            vec![
                toggle("enable", "Activate alarm Email notifications."),
                choice("interval", "Cooldown between Emails (seconds).", &["15", "30", "45", "60"]),
            ],
        ),
        key_group(
            "sdaction",
            "Alarm-to-SD action, per recording type.",
            "type",
            Some(vec!["snap".into(), "rec".into(), "timersnap".into()]),
            None,
            None,
            vec![
                toggle("enable", "Activate alarm recording to SD for this type."),
                int_field("interval", "Cooldown / recording interval in seconds (0 for 'rec').", 0, 3600),
            ],
        ),
        key_group(
            "ftpaction",
            "Alarm-to-FTP action, per recording type.",
            "type",
            Some(vec!["snap".into(), "rec".into(), "timersnap".into()]),
            None,
            None,
            vec![
                toggle("enable", "Activate alarm recording to FTP for this type."),
                int_field("interval", "Cooldown / recording interval in seconds (0 for 'rec').", 0, 3600),
            ],
        ),
        command(
            "audioaction",
            "Alarm tone (speaker / line-out) action settings.",
            vec![
                toggle("enable", "Play an alarm tone on the speaker / line-out."),
                int_field("interval", "Alarm cooldown in seconds.", 5, 60),
                int_field("duration", "Alarm tone duration; 0 plays the file once in full.", 0, 60),
            ],
        ),
        command(
            "audioalarmattr",
            "Audio (sound) alarm detection settings.",
            vec![
                toggle("enable", "Enable / disable Audio Detection."),
                int_field("threshold", "Detection sensitivity (higher = more sensitive).", 1, 10),
                int_field("duration", "Minimum noise duration in 0.1s steps to trigger.", 1, 100),
            ],
        ),
        command(
            "ioattr",
            "Alarm input (IO) settings.",
            vec![
                toggle("enable", "Enable / disable the alarm input."),
                toggle("idle", "Circuit type: 0 = normally closed (NC), 1 = normally open (NO)."),
            ],
        ),
        command(
            "relayaction",
            "Alarm relay output settings.",
            vec![
                toggle("enable", "Activate the alarm relay output."),
                int_field(
                    "interval",
                    "Keep the relay active for N seconds (field name on this device).",
                    5,
                    600,
                ),
                toggle("idle", "Relay type: 0 = NC, 1 = NO."),
            ],
        ),
        command(
            "pirattr",
            "PIR motion sensor settings.",
            vec![toggle("enable", "Enable / disable the PIR sensor.")],
        ),
        command(
            "alarmsnapattr",
            "Alarm snapshot resolution.",
            vec![choice(
                "resolution",
                "Snapshot resolution channel: 11 = full, 12/13 = reduced.",
                &["11", "12", "13"],
            )],
        ),
        command(
            "sdactionattr",
            "Number of snapshots stored to SD per alarm event.",
            vec![int_field("snapcount", "Snapshots per alarm event.", 1, 10)],
        ),
        command(
            "ftpactionattr",
            "Number of snapshots uploaded to FTP per alarm event.",
            vec![int_field("snapcount", "Snapshots per alarm event.", 1, 10)],
        ),
        command(
            "maactionattr",
            "Number of snapshots attached to the alarm Email.",
            vec![int_field("snapcount", "Snapshots attached to the Email.", 0, 10)],
        ),
        command(
            "alarmrecattr",
            "Alarm recording: length, pre-roll, and resolution.",
            vec![
                choice("time", "Alert recording length in seconds.", &["15", "30", "45", "60"]),
                int_field("pre", "Pre-recording seconds before the trigger.", 0, 30),
                choice(
                    "resolution",
                    "Recording resolution: 11 = full, 12/13 = reduced.",
                    &["11", "12", "13"],
                ),
            ],
        ),
        key_group(
            "coverattr",
            "Privacy masks (black-out areas) on a 1..8 grid.",
            "area",
            None,
            Some(AREA_MIN),
            Some(AREA_MAX),
            vec![
                toggle("enable", "Display the mask (1) or hide it (0)."),
                toggle("rect", "1 = rectangle x/y/w/h, 0 = polygon corners x1..y4."),
                int_field("x", "Rectangle origin X (pixels).", 0, FRAME_WIDTH),
                int_field("y", "Rectangle origin Y (pixels).", 0, FRAME_HEIGHT),
                int_field("w", "Rectangle width (pixels).", 1, FRAME_WIDTH),
                int_field("h", "Rectangle height (pixels).", 1, FRAME_HEIGHT),
                int_field("x1", "Corner 1 X.", 0, FRAME_WIDTH - 1),
                int_field("y1", "Corner 1 Y.", 0, FRAME_HEIGHT - 1),
                int_field("x2", "Corner 2 X.", 0, FRAME_WIDTH - 1),
                int_field("y2", "Corner 2 Y.", 0, FRAME_HEIGHT - 1),
                int_field("x3", "Corner 3 X.", 0, FRAME_WIDTH - 1),
                int_field("y3", "Corner 3 Y.", 0, FRAME_HEIGHT - 1),
                int_field("x4", "Corner 4 X.", 0, FRAME_WIDTH - 1),
                int_field("y4", "Corner 4 Y.", 0, FRAME_HEIGHT - 1),
                hex_field("color", "Mask fill colour."),
            ],
        ),
        key_group(
            "mdattr",
            "Motion-detection alarm areas on a 1..8 grid.",
            "area",
            None,
            Some(AREA_MIN),
            Some(AREA_MAX),
            vec![
                toggle("enable", "Arm / disarm this motion area."),
                toggle("rect", "1 = rectangle x/y/w/h, 0 = polygon polyX/polyY."),
                int_field("s", "Detection sensitivity.", 1, 100),
                int_field("x", "Area origin X offset.", 0, FRAME_WIDTH - 101),
                int_field("y", "Area origin Y offset.", 0, FRAME_HEIGHT - 101),
                int_field("w", "Area width (pixels).", 100, FRAME_WIDTH),
                int_field("h", "Area height (pixels).", 100, FRAME_HEIGHT),
                polygon("polyX", "Polygon X coordinates (4 corners).", FRAME_WIDTH - 1),
                polygon("polyY", "Polygon Y coordinates (4 corners).", FRAME_HEIGHT - 1),
                text_field("name", "Optional area name.", 32),
            ],
        ),
        command(
            "planrecattr",
            "Planned (scheduled) SD recording settings.",
            vec![
                toggle("enable", "Enable planned SD recording."),
                int_field("chn", "Video channel to record (11-13).", 11, 13),
                int_field("duration", "Recording length in seconds.", 15, 600),
            ],
        ),
        key_group(
            "scheduleex",
            "Weekly schedule for a named alarm (enable/disable by 15-minute slot).",
            "ename",
            Some(vec!["planrec".into(), "snap".into()]),
            None,
            None,
            (0..7)
                .map(|d| {
                    let day_w = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"][d];
                    schedule(&format!("week{d}"), &format!("Weekday {day_w}: 96 P/N slots."))
                })
                .collect(),
        ),
        command(
            "matimersnap",
            "Scheduled (timed) motion snapshot Email settings.",
            vec![
                toggle("enable", "Enable scheduled snapshot Email."),
                int_field("interval", "Cooldown interval between snapshots (seconds).", 60, 86400),
            ],
        ),
    ];
    out
}

/// Accessor for the (lazily built) registry.
#[must_use]
pub fn all() -> &'static [CameraCommand] {
    COMMANDS.get_or_init(build_registry)
}

#[must_use]
pub fn by_id(id: &str) -> Option<&'static CameraCommand> {
    all().iter().find(|c| c.id == id)
}


// ── Plans ────────────────────────────────────────────────────────────────────

/// One validated change; the JSON shape of `params` matches the Python
/// normalized dicts (field→canonical-string, sorted by field name).
#[derive(Debug, Clone, PartialEq)]
pub struct Change {
    pub command_id: String,
    /// Group key (area number or section label); `None` for flat commands.
    pub key: Option<String>,
    pub params: std::collections::BTreeMap<String, String>,
}

impl serde::Serialize for Change {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: serde::Serializer,
    {
        use serde::ser::SerializeMap;
        let mut map = serializer.serialize_map(Some(3))?;
        map.serialize_entry("command_id", &self.command_id)?;
        match &self.key {
            Some(k) => map.serialize_entry("key", k)?,
            None => map.serialize_entry("key", &serde_json::Value::Null)?,
        }
        map.serialize_entry("params", &self.params)?;
        map.end()
    }
}

/// Validate a raw plan of proposed changes and return the normalized entries.
///
/// Each raw change is `{"command_id": id, "key"?: k, "params": {field: val}}`.
/// Group-scoped commands require a valid `key`; flat commands must not carry
/// one. A command may appear once per key (flat commands once total) per plan.
pub fn validate_changes(changes: &Value) -> Result<Vec<Change>, CommandError> {
    let arr = changes
        .as_array()
        .filter(|a| !a.is_empty())
        .ok_or_else(|| err("Plan must be a non-empty JSON array of changes"))?;
    if arr.len() > MAX_CHANGES_PER_PLAN {
        return Err(err(format!("A plan may contain at most {MAX_CHANGES_PER_PLAN} changes")));
    }

    let mut validated = Vec::with_capacity(arr.len());
    let mut seen: Vec<(String, Option<String>)> = Vec::new();

    for (index, change) in arr.iter().enumerate() {
        let index = index + 1;
        let Some(obj) = change.as_object() else {
            return Err(err(format!("Change {index} must be a JSON object")));
        };

        // `COMMANDS_BY_ID.get(command_id) if isinstance(command_id, str)`
        let command_id_value = obj.get("command_id").cloned().unwrap_or(Value::Null);
        let command = command_id_value.as_str().and_then(by_id);
        let Some(command) = command else {
            let mut ids: Vec<&str> = all().iter().map(|c| c.id.as_str()).collect();
            ids.sort();
            return Err(err(format!(
                "Write command not allowed: {}. Allowed: {}",
                py_repr(&command_id_value),
                ids.join(", ")
            )));
        };
        let command_id = command_id_value.as_str().unwrap().to_owned();

        // `change.get("key")` — an explicit null counts as "not given".
        let raw_key = obj.get("key").cloned();
        let has_key = raw_key.as_ref().is_some_and(|v| !v.is_null());
        let key: Option<String> = if command.scope == Scope::Group {
            if !has_key {
                let key_field = command.key_field.clone().unwrap_or_default();
                return Err(err(format!(
                    "Change {index} ({command_id}): missing required key '{key_field}'"
                )));
            }
            let key = command.validate_key(&raw_key.as_ref().expect("checked"))?;
            let pair = (command_id.clone(), Some(key.clone()));
            if seen.contains(&pair) {
                let key_field = command.key_field.clone().unwrap_or_default();
                return Err(err(format!(
                    "Change {index}: duplicate change for {command_id} {key_field}={key} - put all fields for that key into one entry's \"params\""
                )));
            }
            seen.push(pair);
            Some(key)
        } else {
            if has_key {
                return Err(err(format!(
                    "Change {index} ({command_id}): is a flat command and takes no key"
                )));
            }
            let pair = (command_id.clone(), None);
            if seen.contains(&pair) {
                return Err(err(format!(
                    "Change {index}: duplicate change for {command_id} - put all its fields into one entry's \"params\""
                )));
            }
            seen.push(pair);
            None
        };

        let params_value = obj.get("params").cloned().unwrap_or(Value::Null);
        let params = command.validate_params(&params_value)?;
        validated.push(Change { command_id, key, params: params.into_iter().collect() });
    }

    Ok(validated)
}

/// Render the full command list for the system prompt / tool docs.
#[must_use]
pub fn command_reference() -> String {
    all().iter().map(|c| c.brief()).collect::<Vec<_>>().join("\n")
}

/// Render a pending plan as human-readable lines for the approval UI.
///
/// Each line names the command (and its group key, when applicable) plus the
/// exact field values that would be written, e.g.
/// `- mdattr/area=1: enable=1, s=85`.
#[must_use]
pub fn format_change_lines(changes: &[Value]) -> Vec<String> {
    let mut lines = Vec::new();
    for change in changes {
        let Some(obj) = change.as_object() else {
            lines.push(format!("- {}", py_repr(change)));
            continue;
        };
        // `change.get("command_id", "?")` — a null value renders as "None".
        let command_id = match obj.get("command_id") {
            None => "?".to_owned(),
            Some(v) => py_str(v),
        };
        let key = obj.get("key");
        let command = obj.get("command_id").and_then(Value::as_str).and_then(by_id);
        let key_name = command
            .filter(|c| c.scope == Scope::Group)
            .and_then(|c| c.key_field.clone());
        let prefix = if let (Some(key_name), Some(k)) = (&key_name, key) {
            if key_name.is_empty() {
                command_id.clone()
            } else {
                format!("{command_id}/{key_name}={}", py_str(k))
            }
        } else {
            command_id.clone()
        };
        // `change.get("params") or {}` — non-mappings render as empty.
        let fields = obj
            .get("params")
            .and_then(Value::as_object)
            .map(|map| {
                let mut keys: Vec<&String> = map.keys().collect();
                keys.sort();
                keys.iter()
                    .map(|k| format!("{}={}", k, py_str(map.get(&**k).expect("checked"))))
                    .collect::<Vec<_>>()
                    .join(", ")
            })
            .unwrap_or_default();
        lines.push(if fields.is_empty() {
            format!("- {prefix}: (no fields)")
        } else {
            format!("- {prefix}: {fields}")
        });
    }
    lines
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn changes_err(changes: &Value) -> String {
        validate_changes(changes).expect_err("must fail").message
    }

    #[test]
    fn registry_contains_all_20_commands_in_python_order() {
        let ids: Vec<&str> = all().iter().map(|c| c.id.as_str()).collect();
        assert_eq!(
            ids,
            vec![
                "alarmattr", "odattr", "maaction", "sdaction", "ftpaction",
                "audioaction", "audioalarmattr", "ioattr", "relayaction", "pirattr",
                "alarmsnapattr", "sdactionattr", "ftpactionattr", "maactionattr",
                "alarmrecattr", "coverattr", "mdattr", "planrecattr", "scheduleex",
                "matimersnap",
            ]
        );

        let mdattr = by_id("mdattr").expect("mdattr registered");
        assert_eq!(mdattr.scope, Scope::Group);
        let x = mdattr.field("x").expect("x field");
        assert_eq!((x.min_value, x.max_value), (Some(0), Some(FRAME_WIDTH - 101)));
        let week6 = by_id("scheduleex").expect("scheduleex").field("week6").expect("week6");
        assert_eq!(week6.description, "Weekday Sat: 96 P/N slots.");
        let color = by_id("coverattr").expect("coverattr").field("color").expect("color");
        assert_eq!(color.kind, Kind::Hex);
    }

    #[test]
    fn bounds_text_renders_the_python_strings() {
        let mdattr = by_id("mdattr").expect("mdattr");
        assert_eq!(mdattr.field("enable").expect("enable").bounds_text(), "0 or 1");
        assert_eq!(mdattr.field("s").expect("s").bounds_text(), "1..100");
        assert_eq!(mdattr.field("polyX").expect("polyX").bounds_text(), "4 comma-separated ints, each 0..3839");
        assert_eq!(mdattr.field("name").expect("name").bounds_text(), "up to 32 characters");
        let cover = by_id("coverattr").expect("coverattr");
        assert_eq!(cover.field("color").expect("color").bounds_text(), "6 hex digits, e.g. 000000");
        let sched = by_id("scheduleex").expect("scheduleex");
        assert_eq!(
            sched.field("week0").expect("week0").bounds_text(),
            "exactly 96 characters of \"P\" (armed) / \"N\" (disarmed)"
        );
        let ma = by_id("maaction").expect("maaction");
        assert_eq!(ma.field("interval").expect("interval").bounds_text(), "15 / 30 / 45 / 60");
    }

    #[test]
    fn validate_changes_accepts_valid_group_flat_and_schedule_plans() {
        let valid = validate_changes(&json!([
            {"command_id": "mdattr", "key": 3, "params": {"enable": "0"}}
        ]))
        .expect("valid group change");
        assert_eq!(valid[0].command_id, "mdattr");
        assert_eq!(valid[0].key.as_deref(), Some("3"));
        assert_eq!(valid[0].params.get("enable"), Some(&"0".to_owned()));

        let valid = validate_changes(&json!([
            {"command_id": "odattr", "params": {"enable": "1"}}
        ]))
        .expect("valid flat change");
        assert_eq!(valid[0].key, None);

        let week = "P".repeat(96);
        let value = validate_changes(&json!([
            {"command_id": "scheduleex", "key": "planrec", "params": {"week0": week}}
        ]))
        .expect("valid schedule change");
        assert_eq!(value[0].params.get("week0"), Some(&"P".repeat(96)));

        // One flat command plus a sibling with several fields, as in the
        // Python happy-path test.
        let value = validate_changes(&json!([
            {"command_id": "odattr", "params": {"enable": "1"}},
            {"command_id": "alarmattr", "params": {"linkperson": "1", "armed": "1"}},
        ]))
        .expect("multi-entry plan");
        assert_eq!(value.len(), 2);
        assert_eq!(value[1].params.len(), 2);
        // `params` serializes sorted, like Python's dict(sorted(...)).
        let serialized = serde_json::to_value(&value[1]).expect("serialize");
        let keys: Vec<_> = serialized["params"].as_object().expect("object").keys().collect();
        assert_eq!(keys, vec!["armed", "linkperson"]);
    }

    #[test]
    fn validate_changes_rejections_match_the_python_suite() {
        let week96 = "P".repeat(96);
        let cases: Vec<(Value, &str)> = vec![
            // out-of-range area key
            (json!([{"command_id": "mdattr", "key": 9, "params": {"enable": "0"}}]), "must be 1..8"),
            // unsupported field
            (json!([{"command_id": "odattr", "params": {"sensitivity": "50"}}]), "unsupported field"),
            // a polygon field with the wrong number of coordinates
            (json!([{"command_id": "mdattr", "key": 1, "params": {"polyX": "0,0,1"}}]), "comma-separated"),
            // a value outside its deterministic range
            (json!([{"command_id": "mdattr", "key": 1, "params": {"s": "150"}}]), "1..100"),
            // a toggle given a non-boolean value
            (json!([{"command_id": "mdattr", "key": 1, "params": {"enable": "2"}}]), "0 or 1"),
            // a schedule slot with the wrong length
            (json!([{"command_id": "scheduleex", "key": "planrec", "params": {"week0": "P".repeat(90)}}]), "96"),
            // section command with an unknown ename
            (json!([{"command_id": "scheduleex", "key": "bogus", "params": {"week0": week96}}]), "ename"),
            // an empty params object
            (json!([{"command_id": "mdattr", "key": 1, "params": {}}]), "at least one param"),
            // a group command missing its required key
            (json!([{"command_id": "mdattr", "params": {"enable": "0"}}]), "missing required key"),
            // a command that is not in the registry at all
            (json!([{"command_id": "set_firmware", "key": 1, "params": {"enable": "0"}}]), "not allowed"),
            // the same area proposed twice in one plan
            (json!([
                {"command_id": "mdattr", "key": 2, "params": {"enable": "0"}},
                {"command_id": "mdattr", "key": 2, "params": {"s": "10"}},
            ]), "duplicate"),
            // the same flat command proposed twice (fields belong in ONE entry)
            (json!([
                {"command_id": "alarmattr", "params": {"linkperson": "1"}},
                {"command_id": "alarmattr", "params": {"armed": "1"}},
            ]), "duplicate"),
            // not a list at all
            (json!("not a list"), "JSON array"),
        ];
        for (changes, fragment) in cases {
            let message = changes_err(&changes);
            assert!(message.contains(fragment), "expected {fragment:?} in: {message}");
        }
    }

    #[test]
    fn validate_changes_rejects_bool_values_and_flat_command_keys() {
        let message = changes_err(&json!([{"command_id": "odattr", "params": {"enable": true}}]));
        assert!(message.contains("number or string"), "{message}");
        assert!(message.contains("True"), "{message}");

        let message = changes_err(&json!([{"command_id": "odattr", "key": 1, "params": {"enable": "1"}}]));
        assert!(message.contains("flat command"), "{message}");
    }

    #[test]
    fn validate_changes_rejects_overlong_plans_before_anything_else() {
        let changes: Vec<Value> = (0..17)
            .map(|_| json!({"command_id": "odattr", "params": {"enable": "1"}}))
            .collect();
        let message = changes_err(&Value::Array(changes));
        assert!(message.contains("at most 16 changes"), "{message}");
    }

    #[test]
    fn non_object_changes_are_reported_by_one_based_index() {
        let message = changes_err(&json!([42]));
        assert_eq!(message, "Change 1 must be a JSON object");
    }

    #[test]
    fn unknown_commands_report_the_verbatim_error_and_allowed_ids() {
        let message = changes_err(&json!([{"command_id": "set_firmware", "params": {"enable": "1"}}]));
        assert!(message.contains("Write command not allowed: 'set_firmware'. Allowed:"), "{message}");
        assert!(message.contains("alarmattr, "), "{message}");
        assert!(message.ends_with("sdactionattr"), "{message}");
    }

    #[test]
    fn integers_are_accepted_and_normalised() {
        let valid = validate_changes(&json!([
            {"command_id": "mdattr", "key": 1, "params": {"enable": 1, "s": 85}}
        ]))
        .expect("integer values are fine");
        assert_eq!(valid[0].params.get("enable"), Some(&"1".to_owned()));
        assert_eq!(valid[0].params.get("s"), Some(&"85".to_owned()));
    }

    #[test]
    fn hex_is_lowercased_and_polygons_canonicalised() {
        let valid = validate_changes(&json!([
            {"command_id": "coverattr", "key": "2", "params": {"color": "ABCDEF", "enable": "1"}}
        ]))
        .expect("hex ok");
        assert_eq!(valid[0].params.get("color"), Some(&"abcdef".to_owned()));

        let valid = validate_changes(&json!([
            {"command_id": "mdattr", "key": 1, "params": {"polyX": " 0 , 960 , 960, 0 "}}
        ]))
        .expect("polygon ok");
        assert_eq!(valid[0].params.get("polyX"), Some(&"0,960,960,0".to_owned()));
    }

    #[test]
    fn exact_error_messages_for_blank_toggle_and_out_of_range_integer() {
        let message = changes_err(&json!([{"command_id": "odattr", "params": {"enable": "  "}}]));
        assert_eq!(message, "enable: value must not be empty");

        let message = changes_err(&json!([{"command_id": "matimersnap", "params": {"interval": "30"}}]));
        assert_eq!(message, "interval: must be 60..86400, got '30'");
    }

    #[test]
    fn command_reference_contains_verbatim_briefs() {
        let reference = command_reference();
        assert!(
            reference.contains(
                "- odattr (set: setodattr, get: getodattr) - Enable or disable Object Detection (person/vehicle/animal)."
            ),
            "{reference}"
        );
        assert!(
            reference.contains("    enable [0 or 1]: Enable / disable Object Detection."),
            "{reference}"
        );
        let mdattr_brief = by_id("mdattr").expect("mdattr").brief();
        assert!(mdattr_brief.contains("    key: area = 1..8"), "{mdattr_brief}");
        let scheduleex_brief = by_id("scheduleex").expect("scheduleex").brief();
        assert!(scheduleex_brief.contains("    key: ename = planrec / snap"), "{scheduleex_brief}");
    }

    #[test]
    fn format_change_lines_matches_the_python_rendering() {
        let lines = format_change_lines(&[
            json!({"command_id": "mdattr", "key": "1", "params": {"enable": "1", "s": "85"}}),
            json!({"command_id": "odattr", "key": null, "params": {"enable": 1}}),
            json!({"command_id": "odattr", "key": null, "params": null}),
        ]);
        assert_eq!(
            lines,
            vec![
                "- mdattr/area=1: enable=1, s=85",
                "- odattr: enable=1",
                "- odattr: (no fields)",
            ]
        );
    }
}
