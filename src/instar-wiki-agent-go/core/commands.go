// The static registry of the CGI commands the agent may read and set —
// a 1:1 port of commands.py (Phase 8, step 1). Pure: no I/O, no network.
// It describes every allowed command, its fields, and the deterministic
// value ranges each field accepts, so the LLM can never build a malformed
// write and validation is total and predictable.
//
// Command families (three "scopes"):
//   - flat  — a single set of fields, e.g. setodattr (enable).
//   - group — fields are grouped under a key:
//   - by integer area   — setmdattr (area 1..8), setcoverattr (area 1..8)
//   - by string label   — setsdaction (type snap/rec/timersnap),
//     setscheduleex (ename planrec/snap)
//
// Reads are the same command with the get prefix and no parameters
// (e.g. getmdattr).
//
// Error messages mirror commands.py verbatim, including Python repr()
// rendering of values (True/False with capitals, single-quoted strings) —
// the tests pin these strings byte-for-byte.
package core

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// This camera's 4K frame. Coordinate/polygon/geometry bounds are resolved
// from these (the INSTAR reference expresses them as FRAME_MAX_SIZE_W/_H).
// Change these to match a different sensor resolution.
const (
	FrameWidth  = 3840
	FrameHeight = 2160
)

// A valid INSTAR area number (1..8) and its upper bound of an area index.
const (
	AreaMin = 1
	AreaMax = 8
)

// A single plan may bundle several changes (e.g. 8 motion areas, or a mix of
// commands). Cap it so one bad batch can't balloon.
const MaxChangesPerPlan = 16

var (
	hexDigitsRe   = regexp.MustCompile(`^[0-9a-fA-F]{6}$`)
	scheduleSlots = regexp.MustCompile(`^[PN]{96}$`)
)

// ---------------------------------------------------------------------------
// Python repr() / str() shims
//
// The byte-pinned error strings embed {raw!r} and {value} exactly as Python
// would render them, so decoded JSON values must round-trip through the same
// rendering (50.5 not 50.0; "True" not "true" for JSON booleans).
// ---------------------------------------------------------------------------

// pyRepr renders v the way Python's repr() would for the JSON value types
// this codebase accepts.
func pyRepr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case string:
		// Python repr prefers single quotes; it switches to double quotes
		// only when the string contains a single quote and no double one.
		if strings.Contains(t, "'") && !strings.Contains(t, `"`) {
			return `"` + t + `"`
		}
		return `'` + t + `'`
	case float64:
		if math.IsNaN(t) {
			return "nan"
		}
		if math.IsInf(t, 1) {
			return "inf"
		}
		if math.IsInf(t, -1) {
			return "-inf"
		}
		if t == math.Trunc(t) {
			return strconv.FormatFloat(t, 'f', 1, 64) // 50 -> "50.0"
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// pyStr renders v the way Python's str() would (no quotes, no repr).
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case string:
		return t
	case float64:
		if t == math.Trunc(t) && !math.IsInf(t, 0) && !math.IsNaN(t) {
			return strconv.FormatInt(int64(t), 10) // JSON 50 -> "50", not "50.0"
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// isPyStrOrInt mirrors `isinstance(raw, (str, int))` for decoded JSON values:
// a string, or an integer-valued number (JSON numbers decode to float64 in
// Go but to int in Python's json). Fractional floats, booleans and null do
// NOT qualify — bool is an int subclass in Python, so it is excluded
// explicitly on the Python side too.
func isPyStrOrInt(v any) bool {
	switch t := v.(type) {
	case string:
		return true
	case float64:
		return t == math.Trunc(t) && !math.IsInf(t, 0) && !math.IsNaN(t)
	case int:
		return true
	}
	return false
}

// pyInt mirrors Python's int() on an already-stripped string: optional sign,
// decimal digits only. (Underscore separators, which Python allows, are
// rejected here — a documented micro-deviation; no fixture or camera value
// uses them.)
func pyInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("no digits")
	}
	body := s
	neg := false
	switch {
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	case strings.HasPrefix(s, "-"):
		neg = true
		s = s[1:]
	}
	if s == "" {
		return 0, errors.New("no digits")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not an integer")
		}
	}
	n, err := strconv.Atoi(body)
	if err != nil {
		return 0, err
	}
	if neg {
		n = -n
	}
	return n, nil
}

// ---------------------------------------------------------------------------
// FieldSpec — one settable field of a command, with deterministic values
// ---------------------------------------------------------------------------

type FieldSpec struct {
	Name        string
	Description string
	Kind        string // toggle | integer | choice | text | hex | polygon | schedule
	MinValue    *int
	MaxValue    *int
	Choices     []string
	MaxLength   *int
}

// BoundsText — human-readable bounds for errors/prompts (parity: bounds_text).
func (f FieldSpec) BoundsText() string {
	switch f.Kind {
	case "toggle":
		return "0 or 1"
	case "choice":
		return strings.Join(f.Choices, " / ")
	case "integer":
		lo := 0
		if f.MinValue != nil {
			lo = *f.MinValue
		}
		hi := "∞"
		if f.MaxValue != nil {
			hi = strconv.Itoa(*f.MaxValue)
		}
		return fmt.Sprintf("%d..%s", lo, hi)
	case "text":
		// Python: f"up to {self.max_length or '?'} characters"
		ml := "?"
		if f.MaxLength != nil && *f.MaxLength != 0 {
			ml = strconv.Itoa(*f.MaxLength)
		}
		return "up to " + ml + " characters"
	case "hex":
		return "6 hex digits, e.g. 000000"
	case "polygon":
		hi := "∞"
		if f.MaxValue != nil {
			hi = strconv.Itoa(*f.MaxValue)
		}
		return "4 comma-separated ints, each 0.." + hi
	case "schedule":
		return `exactly 96 characters of "P" (armed) / "N" (disarmed)`
	}
	return ""
}

// Validate a proposed value and return its canonical string form.
// Mirrors FieldSpec.validate — error messages byte-pinned.
func (f *FieldSpec) Validate(raw any) (string, error) {
	if _, isBool := raw.(bool); isBool || !isPyStrOrInt(raw) {
		return "", fmt.Errorf("%s: value must be a number or string (allowed: %s), got %s",
			f.Name, f.BoundsText(), pyRepr(raw))
	}
	value := strings.TrimSpace(pyStr(raw))
	if value == "" {
		return "", fmt.Errorf("%s: value must not be empty", f.Name)
	}

	switch f.Kind {
	case "toggle":
		if value != "0" && value != "1" {
			return "", fmt.Errorf("%s: must be 0 or 1, got %s", f.Name, pyRepr(value))
		}
		return value, nil

	case "integer":
		n, err := pyInt(value)
		if err != nil {
			return "", fmt.Errorf("%s: must be an integer (%s), got %s",
				f.Name, f.BoundsText(), pyRepr(value))
		}
		low := n
		if f.MinValue != nil {
			low = *f.MinValue
		}
		high := n
		if f.MaxValue != nil {
			high = *f.MaxValue
		}
		if n < low || n > high {
			return "", fmt.Errorf("%s: must be %s, got %s", f.Name, f.BoundsText(), pyRepr(value))
		}
		return strconv.Itoa(n), nil

	case "choice":
		ok := false
		for _, c := range f.Choices {
			if value == c {
				ok = true
				break
			}
		}
		if !ok {
			return "", fmt.Errorf("%s: must be one of %s, got %s",
				f.Name, f.BoundsText(), pyRepr(value))
		}
		return value, nil

	case "text":
		if f.MaxLength != nil && len([]rune(value)) > *f.MaxLength {
			return "", fmt.Errorf("%s: must be %s, got %s", f.Name, f.BoundsText(), pyRepr(value))
		}
		return value, nil

	case "hex":
		if !hexDigitsRe.MatchString(value) {
			return "", fmt.Errorf("%s: must be 6 hex digits (e.g. 000000), got %s",
				f.Name, pyRepr(value))
		}
		return strings.ToLower(value), nil

	case "polygon":
		parts := strings.Split(value, ",")
		for i, p := range parts {
			parts[i] = strings.TrimSpace(p)
		}
		if len(parts) != 4 {
			return "", fmt.Errorf("%s: needs exactly 4 comma-separated ints, got %s",
				f.Name, pyRepr(value))
		}
		hi := 1000000000
		if f.MaxValue != nil {
			hi = *f.MaxValue
		}
		coords := make([]string, 0, 4)
		for _, part := range parts {
			coord, err := pyInt(part)
			if err != nil {
				return "", fmt.Errorf("%s: needs exactly 4 comma-separated ints, got %s",
					f.Name, pyRepr(value))
			}
			if coord < 0 || coord > hi {
				return "", fmt.Errorf("%s: coordinate out of range 0..%d: %s",
					f.Name, hi, pyRepr(coord))
			}
			coords = append(coords, strconv.Itoa(coord))
		}
		return strings.Join(coords, ","), nil

	case "schedule":
		if !scheduleSlots.MatchString(value) {
			return "", fmt.Errorf("%s: must be exactly 96 'P'/'N' characters, got a value of length %d",
				f.Name, len([]rune(value)))
		}
		return value, nil
	}

	return "", fmt.Errorf("%s: unknown field kind %s", f.Name, pyRepr(f.Kind))
}

// ---------------------------------------------------------------------------
// CameraCommand — a single allowed CGI command (its set + get forms)
// ---------------------------------------------------------------------------

type CameraCommand struct {
	ID          string
	Description string
	Scope       string  // "flat" | "group"
	KeyField    *string // "area" (int), "type", or "ename" (string labels); nil for flat
	KeyChoices  []string
	KeyMin      *int
	KeyMax      *int
	Fields      []FieldSpec
}

// SetCGI — the write CGI name (parity: set_cgi).
func (c *CameraCommand) SetCGI() string { return "set" + c.ID }

// GetCGI — the read CGI name (parity: get_cgi).
func (c *CameraCommand) GetCGI() string { return "get" + c.ID }

func (c *CameraCommand) fieldByName(name string) *FieldSpec {
	for i := range c.Fields {
		if c.Fields[i].Name == name {
			return &c.Fields[i]
		}
	}
	return nil
}

// ValidateKey — validate + normalize the group key (area number or section
// label). Error messages byte-pinned.
func (c *CameraCommand) ValidateKey(raw any) (string, error) {
	if c.Scope != "group" || c.KeyField == nil {
		return "", fmt.Errorf("%s: is not a group command, no key expected", c.ID)
	}
	if _, isBool := raw.(bool); isBool || !isPyStrOrInt(raw) {
		return "", fmt.Errorf("%s.%s: got %s", c.ID, *c.KeyField, pyRepr(raw))
	}
	value := strings.TrimSpace(pyStr(raw))
	for _, choice := range c.KeyChoices {
		if value == choice {
			return value, nil
		}
	}
	n, err := pyInt(value)
	if err != nil {
		allowed := ""
		if len(c.KeyChoices) > 0 {
			allowed = strings.Join(c.KeyChoices, " / ")
		} else {
			// Python: f"{self.key_min}..{self.key_max}" — the registered bounds.
			allowed = fmt.Sprintf("%d..%d", *c.KeyMin, *c.KeyMax)
		}
		return "", fmt.Errorf("%s.%s: must be %s, got %s", c.ID, *c.KeyField, allowed, pyRepr(value))
	}
	low := n
	if c.KeyMin != nil {
		low = *c.KeyMin
	}
	high := n
	if c.KeyMax != nil {
		high = *c.KeyMax
	}
	if n < low || n > high {
		return "", fmt.Errorf("%s.%s: must be %d..%d, got %s", c.ID, *c.KeyField, low, high, pyRepr(value))
	}
	return strconv.Itoa(n), nil
}

func valueIntOrZero(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// ValidateParams — validate a mapping of field->value and return canonical
// strings (parity: validate_params). Returned map keys are sorted, like
// Python's dict(sorted(clean.items())).
//
// Deviation (documented in the report): a parameter with more than one bad
// field reports the FIRST failing field in REGISTRY order, not JSON
// insertion order. No pinned test exercises multi-field failure, so model-
// and camera-visible behavior is unaffected.
func (c *CameraCommand) ValidateParams(params any) (map[string]string, error) {
	m, ok := params.(map[string]any)
	if !ok || len(m) == 0 {
		names := make([]string, len(c.Fields))
		for i, f := range c.Fields {
			names[i] = f.Name
		}
		return nil, fmt.Errorf("%s: need at least one param (allowed: %s)", c.ID, strings.Join(names, ", "))
	}
	unknown := []string{}
	for name := range m {
		if c.fieldByName(name) == nil {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown) // Python: sorted(unknown)
		names := make([]string, len(c.Fields))
		for i, f := range c.Fields {
			names[i] = f.Name
		}
		return nil, fmt.Errorf("%s: unsupported field(s): %s. Allowed: %s",
			c.ID, strings.Join(unknown, ", "), strings.Join(names, ", "))
	}
	clean := make(map[string]string, len(m))
	for _, f := range c.Fields {
		v, present := m[f.Name]
		if !present {
			continue // validate ONLY the fields the caller proposed (parity)
		}
		val, err := f.Validate(v)
		if err != nil {
			return nil, err
		}
		clean[f.Name] = val
	}
	return clean, nil
}

// Brief — one-line-per-command rendering for the system prompt / tool docs.
func (c *CameraCommand) Brief() string {
	lines := []string{
		fmt.Sprintf("- %s (set: %s, get: %s) - %s", c.ID, c.SetCGI(), c.GetCGI(), c.Description),
	}
	if c.Scope == "group" && c.KeyField != nil {
		keyDesc := ""
		if len(c.KeyChoices) > 0 {
			keyDesc = strings.Join(c.KeyChoices, " / ")
		} else {
			// Python: f"{self.key_min or 0}..{self.key_max or '?'}"
			lo := valueIntOrZero(c.KeyMin)
			hi := "?"
			if c.KeyMax != nil && *c.KeyMax != 0 {
				hi = strconv.Itoa(*c.KeyMax)
			}
			keyDesc = fmt.Sprintf("%d..%s", lo, hi)
		}
		lines = append(lines, fmt.Sprintf("    key: %s = %s", *c.KeyField, keyDesc))
	}
	for i := range c.Fields {
		f := &c.Fields[i]
		lines = append(lines, fmt.Sprintf("    %s [%s]: %s", f.Name, f.BoundsText(), f.Description))
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// Compact field-spec helpers (parity: _toggle/_int/_choice/_hex/_poly/_sched)
// ---------------------------------------------------------------------------

func toggleSpec(name, description string) FieldSpec {
	return FieldSpec{Name: name, Description: description, Kind: "toggle"}
}

func intSpec(name, description string, lo, hi int) FieldSpec {
	vlo, vhi := lo, hi
	return FieldSpec{Name: name, Description: description, Kind: "integer", MinValue: &vlo, MaxValue: &vhi}
}

func choiceSpec(name, description string, choices ...string) FieldSpec {
	return FieldSpec{Name: name, Description: description, Kind: "choice", Choices: choices}
}

func hexSpec(name, description string) FieldSpec {
	return FieldSpec{Name: name, Description: description, Kind: "hex"}
}

func polySpec(name, description string, hi int) FieldSpec {
	vhi := hi
	return FieldSpec{Name: name, Description: description, Kind: "polygon", MaxValue: &vhi}
}

func schedSpec(name, description string) FieldSpec {
	return FieldSpec{Name: name, Description: description, Kind: "schedule"}
}

// ---------------------------------------------------------------------------
// The registry (the 20 commands to support, order and values verbatim)
// ---------------------------------------------------------------------------

var commands = []CameraCommand{
	{
		ID:          "alarmattr",
		Description: "Master alarm settings: arm state and object/PIR linking.",
		Fields: []FieldSpec{
			toggleSpec("armed", "Arm or completely disable the alarm."),
			toggleSpec("linkperson", "Link alarm with person detection (AND)."),
			toggleSpec("linkvehicle", "Link alarm with vehicle detection (AND)."),
			toggleSpec("linkanimal", "Link alarm with animal detection (AND)."),
			toggleSpec("linkpir", "Link alarm with the PIR sensor (AND)."),
			intSpec("linkpirareas", "PIR areas to link: 0 = all, or a specific area.", 0, 15),
		},
	},
	{
		ID:          "odattr",
		Description: "Enable or disable Object Detection (person/vehicle/animal).",
		Fields:      []FieldSpec{toggleSpec("enable", "Enable / disable Object Detection.")},
	},
	{
		ID:          "maaction",
		Description: "Motion-alarm Email action: enable and cooldown interval.",
		Fields: []FieldSpec{
			toggleSpec("enable", "Activate alarm Email notifications."),
			choiceSpec("interval", "Cooldown between Emails (seconds).", "15", "30", "45", "60"),
		},
	},
	{
		ID:          "sdaction",
		Description: "Alarm-to-SD action, per recording type.",
		Scope:       "group",
		KeyField:    strPtr("type"),
		KeyChoices:  []string{"snap", "rec", "timersnap"},
		Fields: []FieldSpec{
			toggleSpec("enable", "Activate alarm recording to SD for this type."),
			intSpec("interval", "Cooldown / recording interval in seconds (0 for 'rec').", 0, 3600),
		},
	},
	{
		ID:          "ftpaction",
		Description: "Alarm-to-FTP action, per recording type.",
		Scope:       "group",
		KeyField:    strPtr("type"),
		KeyChoices:  []string{"snap", "rec", "timersnap"},
		Fields: []FieldSpec{
			toggleSpec("enable", "Activate alarm recording to FTP for this type."),
			intSpec("interval", "Cooldown / recording interval in seconds (0 for 'rec').", 0, 3600),
		},
	},
	{
		ID:          "audioaction",
		Description: "Alarm tone (speaker / line-out) action settings.",
		Fields: []FieldSpec{
			toggleSpec("enable", "Play an alarm tone on the speaker / line-out."),
			intSpec("interval", "Alarm cooldown in seconds.", 5, 60),
			intSpec("duration", "Alarm tone duration; 0 plays the file once in full.", 0, 60),
		},
	},
	{
		ID:          "audioalarmattr",
		Description: "Audio (sound) alarm detection settings.",
		Fields: []FieldSpec{
			toggleSpec("enable", "Enable / disable Audio Detection."),
			intSpec("threshold", "Detection sensitivity (higher = more sensitive).", 1, 10),
			intSpec("duration", "Minimum noise duration in 0.1s steps to trigger.", 1, 100),
		},
	},
	{
		ID:          "ioattr",
		Description: "Alarm input (IO) settings.",
		Fields: []FieldSpec{
			toggleSpec("enable", "Enable / disable the alarm input."),
			toggleSpec("idle", "Circuit type: 0 = normally closed (NC), 1 = normally open (NO)."),
		},
	},
	{
		ID:          "relayaction",
		Description: "Alarm relay output settings.",
		Fields: []FieldSpec{
			toggleSpec("enable", "Activate the alarm relay output."),
			intSpec("interval", "Keep the relay active for N seconds (field name on this device).", 5, 600),
			toggleSpec("idle", "Relay type: 0 = NC, 1 = NO."),
		},
	},
	{
		ID:          "pirattr",
		Description: "PIR motion sensor settings.",
		Fields:      []FieldSpec{toggleSpec("enable", "Enable / disable the PIR sensor.")},
	},
	{
		ID:          "alarmsnapattr",
		Description: "Alarm snapshot resolution.",
		Fields: []FieldSpec{
			choiceSpec("resolution", "Snapshot resolution channel: 11 = full, 12/13 = reduced.", "11", "12", "13"),
		},
	},
	{
		ID:          "sdactionattr",
		Description: "Number of snapshots stored to SD per alarm event.",
		Fields:      []FieldSpec{intSpec("snapcount", "Snapshots per alarm event.", 1, 10)},
	},
	{
		ID:          "ftpactionattr",
		Description: "Number of snapshots uploaded to FTP per alarm event.",
		Fields:      []FieldSpec{intSpec("snapcount", "Snapshots per alarm event.", 1, 10)},
	},
	{
		ID:          "maactionattr",
		Description: "Number of snapshots attached to the alarm Email.",
		Fields:      []FieldSpec{intSpec("snapcount", "Snapshots attached to the Email.", 0, 10)},
	},
	{
		ID:          "alarmrecattr",
		Description: "Alarm recording: length, pre-roll, and resolution.",
		Fields: []FieldSpec{
			choiceSpec("time", "Alert recording length in seconds.", "15", "30", "45", "60"),
			intSpec("pre", "Pre-recording seconds before the trigger.", 0, 30),
			choiceSpec("resolution", "Recording resolution: 11 = full, 12/13 = reduced.", "11", "12", "13"),
		},
	},
	{
		ID:          "coverattr",
		Description: "Privacy masks (black-out areas) on a 1..8 grid.",
		Scope:       "group",
		KeyField:    strPtr("area"),
		KeyMin:      intPtr(AreaMin),
		KeyMax:      intPtr(AreaMax),
		Fields: []FieldSpec{
			toggleSpec("enable", "Display the mask (1) or hide it (0)."),
			toggleSpec("rect", "1 = rectangle x/y/w/h, 0 = polygon corners x1..y4."),
			intSpec("x", "Rectangle origin X (pixels).", 0, FrameWidth),
			intSpec("y", "Rectangle origin Y (pixels).", 0, FrameHeight),
			intSpec("w", "Rectangle width (pixels).", 1, FrameWidth),
			intSpec("h", "Rectangle height (pixels).", 1, FrameHeight),
			intSpec("x1", "Corner 1 X.", 0, FrameWidth-1),
			intSpec("y1", "Corner 1 Y.", 0, FrameHeight-1),
			intSpec("x2", "Corner 2 X.", 0, FrameWidth-1),
			intSpec("y2", "Corner 2 Y.", 0, FrameHeight-1),
			intSpec("x3", "Corner 3 X.", 0, FrameWidth-1),
			intSpec("y3", "Corner 3 Y.", 0, FrameHeight-1),
			intSpec("x4", "Corner 4 X.", 0, FrameWidth-1),
			intSpec("y4", "Corner 4 Y.", 0, FrameHeight-1),
			hexSpec("color", "Mask fill colour."),
		},
	},
	{
		ID:          "mdattr",
		Description: "Motion-detection alarm areas on a 1..8 grid.",
		Scope:       "group",
		KeyField:    strPtr("area"),
		KeyMin:      intPtr(AreaMin),
		KeyMax:      intPtr(AreaMax),
		Fields: []FieldSpec{
			toggleSpec("enable", "Arm / disarm this motion area."),
			toggleSpec("rect", "1 = rectangle x/y/w/h, 0 = polygon polyX/polyY."),
			intSpec("s", "Detection sensitivity.", 1, 100),
			intSpec("x", "Area origin X offset.", 0, FrameWidth-101),
			intSpec("y", "Area origin Y offset.", 0, FrameHeight-101),
			intSpec("w", "Area width (pixels).", 100, FrameWidth),
			intSpec("h", "Area height (pixels).", 100, FrameHeight),
			polySpec("polyX", "Polygon X coordinates (4 corners).", FrameWidth-1),
			polySpec("polyY", "Polygon Y coordinates (4 corners).", FrameHeight-1),
			{Name: "name", Description: "Optional area name.", Kind: "text", MaxLength: intPtr(32)},
		},
	},
	{
		ID:          "planrecattr",
		Description: "Planned (scheduled) SD recording settings.",
		Fields: []FieldSpec{
			toggleSpec("enable", "Enable planned SD recording."),
			intSpec("chn", "Video channel to record (11-13).", 11, 13),
			intSpec("duration", "Recording length in seconds.", 15, 600),
		},
	},
	{
		ID:          "scheduleex",
		Description: "Weekly schedule for a named alarm (enable/disable by 15-minute slot).",
		Scope:       "group",
		KeyField:    strPtr("ename"),
		KeyChoices:  []string{"planrec", "snap"},
		Fields: []FieldSpec{
			schedSpec("week0", "Weekday Sun: 96 P/N slots."),
			schedSpec("week1", "Weekday Mon: 96 P/N slots."),
			schedSpec("week2", "Weekday Tue: 96 P/N slots."),
			schedSpec("week3", "Weekday Wed: 96 P/N slots."),
			schedSpec("week4", "Weekday Thu: 96 P/N slots."),
			schedSpec("week5", "Weekday Fri: 96 P/N slots."),
			schedSpec("week6", "Weekday Sat: 96 P/N slots."),
		},
	},
	{
		ID:          "matimersnap",
		Description: "Scheduled (timed) motion snapshot Email settings.",
		Fields: []FieldSpec{
			toggleSpec("enable", "Enable scheduled snapshot Email."),
			intSpec("interval", "Cooldown interval between snapshots (seconds).", 60, 86400),
		},
	},
}

// strPtr already lives in messages.go for the package.
func intPtr(i int) *int { return &i }

// Commands returns the full registry in definition order (parity: COMMANDS).
func Commands() []CameraCommand { return commands }

// CommandsByID mirrors COMMANDS_BY_ID — the lookup map for every registered
// command, in the same (definition) order.
var CommandsByID = func() map[string]*CameraCommand {
	m := make(map[string]*CameraCommand, len(commands))
	for i := range commands {
		m[commands[i].ID] = &commands[i]
	}
	return m
}()

// GetCommand — registry lookup. Non-registered ids return nil, including
// non-string ids (parity: the isinstance(command_id, str) gate in
// validate_changes).
func GetCommand(id any) *CameraCommand {
	s, ok := id.(string)
	if !ok {
		return nil
	}
	return CommandsByID[s]
}

// sortedCommandIDs — parity: sorted(COMMANDS_BY_ID).
func sortedCommandIDs() []string {
	ids := make([]string, 0, len(CommandsByID))
	for id := range CommandsByID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// writableIDs / readableIDs (parity: WRITABLE_IDS / READABLE_IDS — here both
// cover the whole registry).
var (
	writableIDs = commandIDSlice(commands)
	readableIDs = commandIDSlice(commands)
)

func commandIDSlice(list []CameraCommand) []string {
	ids := make([]string, len(list))
	for i, c := range list {
		ids[i] = c.ID
	}
	return ids
}

// WritableIDs — command ids the LLM may PROPOSE.
func WritableIDs() []string { return writableIDs }

// ReadableIDs — command ids the LLM may INQUIRE (reads).
func ReadableIDs() []string { return readableIDs }

// ---------------------------------------------------------------------------
// Plan validation (the propose side of the approval gate)
// ---------------------------------------------------------------------------

// Change is one validated entry of a plan: the target command, its group key
// (flat commands carry none), and canonical field strings.
type Change struct {
	CommandID string
	Key       *string
	Params    map[string]string
}

// ValidateChanges — validate a raw plan of proposed changes and return
// normalized entries. Error messages byte-pinned to commands.py.
//
// A raw plan is `[]any` of maps as decoded from JSON:
// [{"command_id": id, "key"?: k, "params": {field: val}}, ...].
// Group-scoped commands require a valid key (area number or section label);
// flat commands must not carry one. A command may appear once per key (flat
// commands once total) per plan — bundle all of a command's fields into that
// single entry's params.
func ValidateChanges(changes any) ([]Change, error) {
	list, ok := changes.([]any)
	if !ok || len(list) == 0 {
		return nil, errors.New("Plan must be a non-empty JSON array of changes")
	}
	if len(list) > MaxChangesPerPlan {
		return nil, fmt.Errorf("A plan may contain at most %d changes", MaxChangesPerPlan)
	}

	seen := map[string]bool{} // "id" for flat, "id/key" for group
	validated := []Change{}
	for i, item := range list {
		index := i + 1
		change, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("Change %d must be a JSON object", index)
		}

		var commandID any
		if v, present := change["command_id"]; present {
			commandID = v
		}
		cmd := GetCommand(commandID)
		if cmd == nil {
			return nil, fmt.Errorf("Write command not allowed: %s. Allowed: %s",
				pyRepr(commandID), strings.Join(sortedCommandIDs(), ", "))
		}
		cid := cmd.ID

		keyVal, hasKey := change["key"]
		if cmd.Scope == "group" {
			if !hasKey || keyVal == nil {
				return nil, fmt.Errorf("Change %d (%s): missing required key '%s'",
					index, cid, *cmd.KeyField)
			}
			key, err := cmd.ValidateKey(keyVal)
			if err != nil {
				return nil, err
			}
			pair := cid + "/" + key
			if seen[pair] {
				return nil, fmt.Errorf("Change %d: duplicate change for %s %s=%s - put all fields for that key into one entry's \"params\"",
					index, cid, *cmd.KeyField, key)
			}
			seen[pair] = true
			ks := key
			params, err := cmd.ValidateParams(change["params"])
			if err != nil {
				return nil, err
			}
			validated = append(validated, Change{CommandID: cid, Key: &ks, Params: params})
		} else {
			if hasKey && keyVal != nil {
				return nil, fmt.Errorf("Change %d (%s): is a flat command and takes no key", index, cid)
			}
			if seen[cid] {
				return nil, fmt.Errorf("Change %d: duplicate change for %s - put all its fields into one entry's \"params\"",
					index, cid)
			}
			seen[cid] = true
			params, err := cmd.ValidateParams(change["params"])
			if err != nil {
				return nil, err
			}
			validated = append(validated, Change{CommandID: cid, Key: nil, Params: params})
		}
	}

	return validated, nil
}

// CommandReference — the full command list for the system prompt / tool docs.
func CommandReference() string {
	parts := make([]string, len(commands))
	for i := range commands {
		parts[i] = commands[i].Brief()
	}
	return strings.Join(parts, "\n")
}

// FormatChangeLines — render a pending plan as human-readable lines for the
// approval UI. Each line names the command (and its group key, when
// applicable) plus the exact field values that would be written, e.g.
// "- mdattr/area=1: enable=1, s=85". Parity: format_change_lines — `changes`
// is the raw JSON-decoded list ([]any of maps).
func FormatChangeLines(changes any) []string {
	lines := []string{}
	list, ok := changes.([]any)
	if !ok {
		return lines
	}
	for _, item := range list {
		change, ok := item.(map[string]any)
		if !ok {
			lines = append(lines, fmt.Sprintf("- %s", pyRepr(item)))
			continue
		}
		commandID := "?"
		if v, present := change["command_id"]; present {
			commandID = pyStr(v)
		}
		var key any
		if v, present := change["key"]; present {
			key = v
		}
		keyName := ""
		if cmd, ok := change["command_id"].(string); ok {
			if c := CommandsByID[cmd]; c != nil && c.Scope == "group" {
				if c.KeyField != nil {
					keyName = *c.KeyField
				}
			}
		}
		var prefix string
		if keyName != "" && key != nil {
			prefix = fmt.Sprintf("%s/%s=%s", commandID, keyName, pyStr(key))
		} else {
			prefix = commandID
		}
		params, ok := change["params"].(map[string]any)
		if !ok {
			params = map[string]any{}
		}
		keys := make([]string, 0, len(params))
		for k := range params {
			keys = append(keys, k)
		}
		sort.Strings(keys) // Python: sorted(params.items())
		fields := make([]string, 0, len(keys))
		for _, k := range keys {
			fields = append(fields, fmt.Sprintf("%s=%s", k, pyStr(params[k])))
		}
		if len(fields) > 0 {
			lines = append(lines, "- "+prefix+": "+strings.Join(fields, ", "))
		} else {
			lines = append(lines, "- "+prefix+": (no fields)")
		}
	}
	return lines
}
