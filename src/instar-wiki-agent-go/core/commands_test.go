package core

// Mirrors tests/test_camera.py — the step-1 surface: parsers, the
// validate_changes happy/rejection suite (byte-pinned fragments), and
// buildWrite. Fixture data is shaped like the real camera's getmdattr
// response, verbatim from the Python fixture block.

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Fixture data shaped like the real camera's getmdattr response
// ---------------------------------------------------------------------------

var areaGeometry = map[int]map[string]string{
	1: {"x": "0", "y": "0", "w": "960", "h": "1080",
		"polyX": "0,960,960,0", "polyY": "0,0,1080,1080"},
	2: {"x": "960", "y": "0", "w": "960", "h": "1080",
		"polyX": "960,1920,1920,960", "polyY": "0,0,1080,1080"},
	3: {"x": "1920", "y": "0", "w": "960", "h": "1080",
		"polyX": "1920,2880,2880,1920", "polyY": "0,0,1080,1080"},
	4: {"x": "2880", "y": "0", "w": "960", "h": "1080",
		"polyX": "2880,3840,3840,2880", "polyY": "0,0,1080,1080"},
	5: {"x": "0", "y": "1080", "w": "960", "h": "1080",
		"polyX": "0,960,960,0", "polyY": "1080,1080,2160,2160"},
	6: {"x": "960", "y": "1080", "w": "960", "h": "1080",
		"polyX": "960,1920,1920,960", "polyY": "1080,1080,2160,2160"},
	7: {"x": "1920", "y": "1080", "w": "960", "h": "1080",
		"polyX": "1920,2880,2880,1920", "polyY": "1080,1080,2160,2160"},
	8: {"x": "2880", "y": "1080", "w": "960", "h": "1080",
		"polyX": "2880,3840,3840,2880", "polyY": "1080,1080,2160,2160"},
}

// makeMdattrBody — a getmdattr body with one field per line (the real wire format).
func makeMdattrBody(enables map[int]string) string {
	lines := []string{`cmd="getmdattr";`}
	for area := 1; area <= 8; area++ {
		geom := areaGeometry[area]
		lines = append(lines,
			fmt.Sprintf(`enable[%d]="%s";`, area, enables[area]),
			fmt.Sprintf(`rect[%d]="1";`, area),
			fmt.Sprintf(`s[%d]="80";`, area),
			fmt.Sprintf(`x[%d]="%s";`, area, geom["x"]),
			fmt.Sprintf(`y[%d]="%s";`, area, geom["y"]),
			fmt.Sprintf(`w[%d]="%s";`, area, geom["w"]),
			fmt.Sprintf(`h[%d]="%s";`, area, geom["h"]),
			fmt.Sprintf(`polyX[%d]="%s";`, area, geom["polyX"]),
			fmt.Sprintf(`polyY[%d]="%s";`, area, geom["polyY"]),
			fmt.Sprintf(`name[%d]="";`, area),
		)
	}
	lines = append(lines, `response="200";`)
	return strings.Join(lines, "\n")
}

var (
	allDisabled  = makeMdattrBody(map[int]string{1: "0", 2: "0", 3: "0", 4: "0", 5: "0", 6: "0", 7: "0", 8: "0"})
	area1Enabled = makeMdattrBody(map[int]string{1: "1", 2: "0", 3: "0", 4: "0", 5: "0", 6: "0", 7: "0", 8: "0"})
	odDisabled   = `cmd="getodattr";` + "\n" + `enable="0";` + "\n" + `response="200";` + "\n"
	odEnabled    = `cmd="getodattr";` + "\n" + `enable="1";` + "\n" + `response="200";` + "\n"
)

var _ = area1Enabled // fixture parity: the actor-flow tests (later steps) use it

// ---------------------------------------------------------------------------
// Parsers (parity: test_parse_group_* / test_parse_flat_*)
// ---------------------------------------------------------------------------

func TestParseGroupParsesAllAreasAndIgnoresResponseLine(t *testing.T) {
	parsed := ParseGroup(allDisabled)

	if len(parsed) != 8 {
		t.Fatalf("expected 8 areas, got %d", len(parsed))
	}
	area1 := parsed["1"]
	want := map[string]string{
		"enable": "0", "rect": "1", "s": "80", "x": "0", "y": "0",
		"w": "960", "h": "1080", "polyX": "0,960,960,0", "polyY": "0,0,1080,1080",
		"name": "",
	}
	for k, v := range want {
		if area1[k] != v {
			t.Errorf("area1[%q] = %q, want %q", k, area1[k], v)
		}
	}
	// response="200" must not be picked up as an area entry
	if _, ok := parsed["response"]; ok {
		t.Error("response line leaked into the parsed areas")
	}
}

func TestParseFlatExtractsFieldsAndIgnoresIndexedLines(t *testing.T) {
	body := `cmd="getodattr";` + "\n" + `enable="0";` + "\n" + `response="200";` + "\n"
	parsed := ParseFlat(body)

	if parsed["enable"] != "0" {
		t.Errorf("enable = %q, want %q", parsed["enable"], "0")
	}
	if _, ok := parsed["cmd"]; !ok {
		t.Error("cmd was not parsed (parity: it is, in Python)")
	}
	if _, ok := parsed["response"]; !ok {
		t.Error("response was not parsed (parity: it is, in Python)")
	}
	// an indexed line must not be folded into the flat map
	body2 := `enable="1";` + "\n" + `enable[2]="0";` + "\n"
	flat := ParseFlat(body2)
	if len(flat) != 1 || flat["enable"] != "1" {
		t.Errorf("indexed line folded into the flat map: %v", flat)
	}
}

func TestParseGroupHandlesStringSections(t *testing.T) {
	body := `cmd="getsdaction";` + "\n" +
		`enable['snap']="0";` + "\n" +
		`interval['snap']="15";` + "\n" +
		`enable['rec']="1";` + "\n" +
		`interval['rec']="0";` + "\n" +
		`response="200";` + "\n"
	parsed := ParseGroup(body)

	if len(parsed["snap"]) != 2 || parsed["snap"]["enable"] != "0" || parsed["snap"]["interval"] != "15" {
		t.Errorf("snap section wrong: %v", parsed["snap"])
	}
	if len(parsed["rec"]) != 2 || parsed["rec"]["enable"] != "1" || parsed["rec"]["interval"] != "0" {
		t.Errorf("rec section wrong: %v", parsed["rec"])
	}
	if _, ok := parsed["response"]; ok {
		t.Error("response line leaked into the parsed sections")
	}
}

// ---------------------------------------------------------------------------
// validate_changes: happy + rejection paths (registry is the source of truth)
// ---------------------------------------------------------------------------

// planParam is a raw plan entry as JSON decoding would produce it: ints arrive
// as float64 (Python's json gives int — both must pass the same validators).
func planParam(entries ...map[string]any) []any {
	list := make([]any, 0, len(entries))
	for _, e := range entries {
		list = append(list, e)
	}
	return list
}

func TestValidateChangesAcceptsAValidEnableChange(t *testing.T) {
	valid, err := ValidateChanges(planParam(map[string]any{
		"command_id": "mdattr",
		"key":        float64(3),
		"params":     map[string]any{"enable": "0"},
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(valid) != 1 {
		t.Fatalf("expected 1 change, got %d", len(valid))
	}
	if valid[0].CommandID != "mdattr" || valid[0].Key == nil || *valid[0].Key != "3" {
		t.Fatalf("bad change: %+v", valid[0])
	}
	if valid[0].Params["enable"] != "0" || len(valid[0].Params) != 1 {
		t.Fatalf("bad params: %v", valid[0].Params)
	}
}

func TestValidateChangesAcceptsAFlatCommandChange(t *testing.T) {
	valid, err := ValidateChanges(planParam(map[string]any{
		"command_id": "odattr",
		"params":     map[string]any{"enable": "1"},
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(valid) != 1 || valid[0].CommandID != "odattr" || valid[0].Key != nil {
		t.Fatalf("bad change: %+v", valid[0])
	}
	if valid[0].Params["enable"] != "1" {
		t.Fatalf("bad params: %v", valid[0].Params)
	}
}

func TestValidateChangesAcceptsASectionCommandChange(t *testing.T) {
	week := strings.Repeat("P", 96)
	valid, err := ValidateChanges(planParam(map[string]any{
		"command_id": "scheduleex",
		"key":        "planrec",
		"params":     map[string]any{"week0": week},
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(valid) != 1 || valid[0].Key == nil || *valid[0].Key != "planrec" {
		t.Fatalf("bad change: %+v", valid[0])
	}
	if valid[0].Params["week0"] != week {
		t.Fatalf("bad params: %v", valid[0].Params)
	}
}

// The 12 parametrized rejections from tests/test_camera.py, byte-pinned to
// the same fragments the pytest suite asserts.
func TestValidateChangesRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name     string
		changes  any
		fragment string
	}{
		{"out-of-range area key",
			planParam(map[string]any{"command_id": "mdattr", "key": float64(9), "params": map[string]any{"enable": "0"}}),
			"must be 1..8"},
		{"unsupported field",
			planParam(map[string]any{"command_id": "odattr", "params": map[string]any{"sensitivity": "50"}}),
			"unsupported field"},
		{"polygon with wrong coordinate count",
			planParam(map[string]any{"command_id": "mdattr", "key": float64(1), "params": map[string]any{"polyX": "0,0,1"}}),
			"comma-separated"},
		{"value outside its deterministic range",
			planParam(map[string]any{"command_id": "mdattr", "key": float64(1), "params": map[string]any{"s": "150"}}),
			"1..100"},
		{"toggle given a non-boolean value",
			planParam(map[string]any{"command_id": "mdattr", "key": float64(1), "params": map[string]any{"enable": "2"}}),
			"0 or 1"},
		{"schedule slot with wrong length",
			planParam(map[string]any{"command_id": "scheduleex", "key": "planrec", "params": map[string]any{"week0": strings.Repeat("P", 90)}}),
			"96"},
		{"section command with an unknown ename",
			planParam(map[string]any{"command_id": "scheduleex", "key": "bogus", "params": map[string]any{"week0": strings.Repeat("P", 96)}}),
			"ename"},
		{"empty params object",
			planParam(map[string]any{"command_id": "mdattr", "key": float64(1), "params": map[string]any{}}),
			"at least one param"},
		{"group command missing its required key",
			planParam(map[string]any{"command_id": "mdattr", "params": map[string]any{"enable": "0"}}),
			"missing required key"},
		{"command not in the registry at all",
			planParam(map[string]any{"command_id": "set_firmware", "key": float64(1), "params": map[string]any{"enable": "0"}}),
			"not allowed"},
		{"same area proposed twice in one plan",
			planParam(
				map[string]any{"command_id": "mdattr", "key": float64(2), "params": map[string]any{"enable": "0"}},
				map[string]any{"command_id": "mdattr", "key": float64(2), "params": map[string]any{"s": "10"}},
			),
			"duplicate"},
		{"same flat command proposed twice",
			planParam(
				map[string]any{"command_id": "alarmattr", "params": map[string]any{"linkperson": "1"}},
				map[string]any{"command_id": "alarmattr", "params": map[string]any{"armed": "1"}},
			),
			"duplicate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateChanges(tc.changes)
			if err == nil {
				t.Fatalf("expected error containing %q, got none", tc.fragment)
			}
			if !strings.Contains(err.Error(), tc.fragment) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.fragment)
			}
		})
	}

	// not a list at all (parity: "not a list" -> JSON array error)
	if _, err := ValidateChanges("not a list"); err == nil ||
		!strings.Contains(err.Error(), "JSON array") {
		t.Fatalf("expected JSON array error for a non-list plan")
	}
}

func TestValidateChangesAcceptsMultipleFieldsInOneFlatEntry(t *testing.T) {
	valid, err := ValidateChanges(planParam(
		map[string]any{"command_id": "odattr", "params": map[string]any{"enable": "1"}},
		map[string]any{"command_id": "alarmattr", "params": map[string]any{"linkperson": "1", "armed": "1"}},
	))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(valid) != 2 {
		t.Fatalf("expected 2 changes, got %d", len(valid))
	}
	if valid[1].Key != nil || valid[1].Params["linkperson"] != "1" || valid[1].Params["armed"] != "1" {
		t.Fatalf("bad second change: %+v", valid[1])
	}
}

func TestValidateChangesRejectsBoolValues(t *testing.T) {
	// bool passes isinstance(x, int) in Python, so it must be rejected
	// explicitly: JSON true would otherwise validate as "True".
	_, err := ValidateChanges(planParam(map[string]any{
		"command_id": "odattr",
		"params":     map[string]any{"enable": true},
	}))
	if err == nil || !strings.Contains(err.Error(), "number or string") {
		t.Fatalf("expected a 'number or string' error, got: %v", err)
	}
}

func TestValidateChangesRejectsAFlatCommandThatCarriesAKey(t *testing.T) {
	// flat commands have no key; passing one is a scope mistake
	_, err := ValidateChanges(planParam(map[string]any{
		"command_id": "odattr",
		"key":        float64(1),
		"params":     map[string]any{"enable": "1"},
	}))
	if err == nil || !strings.Contains(err.Error(), "flat command") {
		t.Fatalf("expected a 'flat command' error, got: %v", err)
	}
}

func TestValidateChangesRejectsABadNonDictChange(t *testing.T) {
	_, err := ValidateChanges([]any{"just a string"})
	if err == nil || !strings.Contains(err.Error(), "must be a JSON object") {
		t.Fatalf("expected a 'JSON object' error, got: %v", err)
	}
}

func TestValidateChangesRejectsTooManyChanges(t *testing.T) {
	// The cap fires before any per-entry validation, so plain entries do.
	entries := []any{}
	for i := 0; i < 17; i++ {
		entries = append(entries, map[string]any{
			"command_id": "mdattr",
			"key":        float64(1),
			"params":     map[string]any{"s": "10"},
		})
	}
	_, err := ValidateChanges(entries)
	if err == nil || !strings.Contains(err.Error(), "at most 16 changes") {
		t.Fatalf("expected the plan-cap error, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// buildWrite: full field set, merged with the current state (group + flat)
// ---------------------------------------------------------------------------

func TestBuildWriteMergesOverridesOverCurrentState(t *testing.T) {
	command := CommandsByID["mdattr"]
	current := ParseGroup(allDisabled)["1"]

	params, err := buildWrite(command, strPtr("1"), current, map[string]string{"enable": "1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []Param{
		{"cmd", "setmdattr"},
		{"area", "1"},
		{"enable", "1"}, // override applied
		{"rect", "1"},   // kept from current state
		{"s", "80"},
		{"x", "0"},
		{"y", "0"},
		{"w", "960"},
		{"h", "1080"},
		{"polyX", "0,960,960,0"},
		{"polyY", "0,0,1080,1080"},
		{"name", ""},
	}
	if len(params) != len(want) {
		t.Fatalf("expected %d params, got %d: %v", len(want), len(params), params)
	}
	for i := range want {
		if params[i] != want[i] {
			t.Fatalf("param %d = %v, want %v", i, params[i], want[i])
		}
	}
}

func TestBuildWriteForFlatCommandOmitsTheKey(t *testing.T) {
	command := CommandsByID["odattr"]
	params, err := buildWrite(command, nil, map[string]string{"enable": "0"}, map[string]string{"enable": "1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []Param{{"cmd", "setodattr"}, {"enable", "1"}}
	if len(params) != len(want) {
		t.Fatalf("expected %v, got %v", want, params)
	}
	for _, p := range params {
		if p == want[0] || p == want[1] {
			continue
		}
		t.Fatalf("unexpected param %v", p)
	}
	for _, p := range params {
		if p.Name == "key" {
			t.Fatal("flat command carried a section key")
		}
	}
}

func TestBuildWriteForGroupRequiresAKey(t *testing.T) {
	// group commands must always be written for a specific key
	command := CommandsByID["mdattr"]
	_, err := buildWrite(command, nil, map[string]string{"enable": "0"}, map[string]string{"enable": "0"})
	if err == nil || !strings.Contains(err.Error(), "missing its key") {
		t.Fatalf("expected a 'missing its key' error, got: %v", err)
	}
}

func TestValidateKeyRejectsOutOfRangeArea(t *testing.T) {
	command := CommandsByID["mdattr"]
	if _, err := command.ValidateKey(float64(9)); err == nil ||
		!strings.Contains(err.Error(), "1..8") {
		t.Fatalf("expected a '1..8' error, got: %v", err)
	}
}

func TestValidateKeyAcceptsValidAreaAndLabel(t *testing.T) {
	key, err := CommandsByID["mdattr"].ValidateKey("1")
	if err != nil || key != "1" {
		t.Fatalf("mdattr key '1' -> %q, %v", key, err)
	}
	key, err = CommandsByID["sdaction"].ValidateKey("snap")
	if err != nil || key != "snap" {
		t.Fatalf("sdaction key 'snap' -> %q, %v", key, err)
	}
}

func TestValidateKeyRejectsABool(t *testing.T) {
	if _, err := CommandsByID["mdattr"].ValidateKey(true); err == nil ||
		!strings.Contains(err.Error(), "got True") {
		t.Fatalf("bool key must be rejected with Python's repr, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Registry surface: reference rendering, change lines, plan id
// ---------------------------------------------------------------------------

func TestCommandReferenceListsAllTwentyCommands(t *testing.T) {
	ref := CommandReference()
	// 20 commands, 20 leading bullets
	if n := strings.Count(ref, "\n- "); n != 19 {
		t.Fatalf("expected 20 top-level entries, got %d", n+1)
	}
	if !strings.HasPrefix(ref, "- alarmattr (set: setalarmattr, get: getalarmattr)") {
		t.Fatalf("first entry wrong: %q", ref[:80])
	}
	if !strings.Contains(ref, "key: area = 1..8") {
		t.Fatal("group key line missing for the area commands")
	}
}

func TestFormatChangeLinesRendersKeyedAndFlatEntries(t *testing.T) {
	lines := FormatChangeLines([]any{
		map[string]any{
			"command_id": "mdattr",
			"key":        "1",
			"params":     map[string]any{"s": "85", "enable": "1"},
		},
	})
	if len(lines) != 1 || lines[0] != "- mdattr/area=1: enable=1, s=85" { // sorted field order
		t.Fatalf("got %v", lines)
	}
	lines = FormatChangeLines([]any{
		map[string]any{"command_id": "odattr", "params": map[string]any{}},
	})
	if len(lines) != 1 || lines[0] != "- odattr: (no fields)" {
		t.Fatalf("got %v", lines)
	}
}

func TestNewPlanIDIs12HexDigits(t *testing.T) {
	if ok := regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(NewPlanID()); !ok {
		t.Fatal("plan id is not 12 lowercase hex digits")
	}
	if NewPlanID() == NewPlanID() {
		t.Fatal("plan ids must be unique-random")
	}
}
