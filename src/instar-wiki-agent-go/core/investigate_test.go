package core

// Step 2, investigate_device: the byte contract the LLM sees, pinned
// against the live Python reference (agent.py::investigate_device,
// camera.py::parse_flat / parse_group / current_state / _device_request)
// verified in this repo's .venv. Key ORDER, separators, escape mode and
// codepoint slicing are all part of the pinned bytes.

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
)

// fakeCamera stands up one scripted camera endpoint (parity: the inline
// Settings(...) + httptest idiom in settings_test.go). Every request is
// checked for the exact wire shape the tool must send: GET /param.cgi,
// cmd=get<id> FIRST in the query, the pinned User-Agent, and Basic auth for
// the deviceSettings account.
func fakeCamera(t *testing.T, bodies map[string]string) (*Settings, string) {
	t.Helper()
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:test-password"))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/param.cgi" {
			t.Fatalf("expected GET /param.cgi, got %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("User-Agent") != "INSTAR-Config-Agent/1.0" {
			t.Fatalf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		if r.Header.Get("Authorization") != wantAuth {
			t.Fatalf("Authorization = %q", r.Header.Get("Authorization"))
		}
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			t.Fatalf("unparseable query %q: %v", r.URL.RawQuery, err)
		}
		cmd := values.Get("cmd")
		id := strings.TrimPrefix(cmd, "get")
		if cmd == "" || id == cmd || !strings.HasPrefix(cmd, "get") {
			t.Fatalf("query must lead with cmd=get<id>, got %q", r.URL.RawQuery)
		}
		body, known := bodies[id]
		if !known {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return deviceSettings(ts.URL), wantAuth
}

// Branch 1 — unknown id: the failure text is Python's
// ", ".join(sorted(COMMANDS_BY_ID)), byte-pinned (20 ids, no trailing
// space). A drift in the registry or the join shows up as a diff.
func TestInvestigateDeviceUnknownIDByteExact(t *testing.T) {
	got := (&Agent{}).investigateDevice(map[string]any{"command_id": "bogus"})
	want := `{"ok": false, "error": "Unknown command id. Available: alarmattr, alarmrecattr, alarmsnapattr, audioaction, audioalarmattr, coverattr, ftpaction, ftpactionattr, ioattr, maaction, maactionattr, matimersnap, mdattr, odattr, pirattr, planrecattr, relayaction, scheduleex, sdaction, sdactionattr"}`
	if got != want {
		t.Errorf("unknown-id branch drifted:\n got %s\nwant %s", got, want)
	}
	// The listing must be the registry's ids, sorted.
	marker := "Available: "
	available := strings.Split(got[strings.Index(got, marker)+len(marker):strings.LastIndex(got, `"`)], ", ")
	if !sort.StringsAreSorted(available) || len(available) != len(CommandsByID) {
		t.Errorf("available list mismatch: %v (registry has %d)", available, len(CommandsByID))
	}
}

// Branch 2 — no camera configured: the pinned message, whether Settings is
// nil (shell never built one) or the device section is empty.
func TestInvestigateDeviceNoCameraByteExact(t *testing.T) {
	want := `{"ok": false, "error": "No camera is configured. Set INSTAR_DEVICE_URL (and optionally INSTAR_DEVICE_USERNAME / INSTAR_DEVICE_PASSWORD) in the environment, then restart the app to enable camera inspection."}`
	for name, a := range map[string]*Agent{
		"nil settings":     &Agent{},
		"empty device":     &Agent{Settings: &Settings{}},
		"nil baseref only": &Agent{Settings: &Settings{MaxResponseLength: 5}},
	} {
		if got := a.investigateDevice(map[string]any{"command_id": "pirattr"}); got != want {
			t.Errorf("%s: no-camera branch drifted:\n got %s\nwant %s", name, got, want)
		}
	}
}

// Branch 3 — the read failed: the exception string verbatim, not sliced,
// ensure_ascii=True. The LLM sees exactly these bytes and should report
// them, so pin the whole shape.
func TestInvestigateDeviceReadFailuresByteExact(t *testing.T) {
	// 401: Python's str(HTTPError) — "HTTP Error 401: Unauthorized".
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)
	s := deviceSettings(ts.URL)
	if got := (&Agent{Settings: s}).investigateDevice(map[string]any{"command_id": "pirattr"}); got !=
		`{"ok": false, "command_id": "pirattr", "error": "HTTP Error 401: Unauthorized"}` {
		t.Errorf("401 branch drifted: %s", got)
	}

	// Empty 200 body: the camera's unauthenticated answer; must be a
	// failure, never "empty state".
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts2.Close)
	if got := (&Agent{Settings: deviceSettings(ts2.URL)}).investigateDevice(
		map[string]any{"command_id": "pirattr"}); got !=
		`{"ok": false, "command_id": "pirattr", "error": "Device returned an empty response (check URL and credentials)"}` {
		t.Errorf("empty-body branch drifted: %s", got)
	}

	// Refusal: HTTP 200 with the body's own non-200 status line. The wire
	// captured this against the real device (response="301").
	refusal := `cmd="";` + "\n" + `response="301";` + "\n"
	ts3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(refusal))
	}))
	t.Cleanup(ts3.Close)
	if got := (&Agent{Settings: deviceSettings(ts3.URL)}).investigateDevice(
		map[string]any{"command_id": "pirattr"}); got !=
		`{"ok": false, "command_id": "pirattr", "error": "Device rejected the request (response='301')"}` {
		t.Errorf("refusal branch drifted: %s", got)
	}
}

// Branch 5, flat — fields in the DEVICE's line order (first occurrence sets
// the position), not alphabetical; `cmd`/`response` are protocol lines and
// never fields. ensure_ascii=False.
func TestInvestigateDeviceFlatDeviceOrderAndProtocolFilter(t *testing.T) {
	s, _ := fakeCamera(t, map[string]string{
		// pir_zone BEFORE pir_sens in the body (z before s: non-alphabetical
		// on purpose — that's the pin).
		"pirattr": `cmd=getpirattr;` + "\n" + `response="200";` + "\n" + `pir_zone="0";` + "\n" + `pir_sens="low";` + "\n",
	})
	got := (&Agent{Settings: s}).investigateDevice(map[string]any{"command_id": "pirattr"})
	want := `{"ok": true, "command_id": "pirattr", "fields": {"pir_zone": "0", "pir_sens": "low"}}`
	if got != want {
		t.Errorf("flat branch drifted:\n got %s\nwant %s", got, want)
	}
}

// A later duplicate key overwrites the value but keeps its FIRST
// occurrence's position (Python dict-comprehension fold).
func TestInvestigateDeviceFlatDuplicateKeyLastValueFirstPosition(t *testing.T) {
	s, _ := fakeCamera(t, map[string]string{
		"pirattr": `pir_zone="0";` + "\n" + `pir_sens="low";` + "\n" + `pir_zone="1";` + "\n",
	})
	got := (&Agent{Settings: s}).investigateDevice(map[string]any{"command_id": "pirattr"})
	if got != `{"ok": true, "command_id": "pirattr", "fields": {"pir_zone": "1", "pir_sens": "low"}}` {
		t.Errorf("duplicate-key fold drifted: %s", got)
	}
}

// Non-ASCII values stay RAW (ensure_ascii=False) — the failure dumps differ
// in exactly this mode bit.
func TestInvestigateDeviceFlatNonASCIIStaysRaw(t *testing.T) {
	s, _ := fakeCamera(t, map[string]string{
		"odattr": `mode="héllo wörld ☃";` + "\n",
	})
	got := (&Agent{Settings: s}).investigateDevice(map[string]any{"command_id": "odattr"})
	want := `{"ok": true, "command_id": "odattr", "fields": {"mode": "héllo wörld ☃"}}`
	if got != want {
		t.Errorf("non-ascii flat drifted:\n got %s\nwant %s", got, want)
	}
}

// Slicing is by CODEPOINTS of the dumped string (Python slices strings, not
// bytes). The cut lands between two 2-byte é runes: a byte-slicing
// implementation would yield different (invalid-UTF-8) bytes.
func TestInvestigateDeviceSlicedByCodepoints(t *testing.T) {
	s, _ := fakeCamera(t, map[string]string{
		"pirattr": `pir_zone="éééééé";` + "\n",
	})
	s.MaxResponseLength = 64
	got := (&Agent{Settings: s}).investigateDevice(map[string]any{"command_id": "pirattr"})
	want := `{"ok": true, "command_id": "pirattr", "fields": {"pir_zone": "` + "éé"
	if got != want {
		t.Errorf("codepoint slicing drifted: %q", got)
	}
}

// Default cap (MaxResponseLength unset/zero) is 10000 codepoints: a long
// single value must be cut at exactly that boundary.
func TestInvestigateDeviceDefaultCapIsTenThousand(t *testing.T) {
	long := strings.Repeat("x", 10100)
	s, _ := fakeCamera(t, map[string]string{"odattr": `mode="` + long + `";` + "\n"})
	// Note: MaxResponseLength is 0 here — the DefaultMaxResponseLength path.
	got := (&Agent{Settings: s}).investigateDevice(map[string]any{"command_id": "odattr"})
	if len([]rune(got)) != DefaultMaxResponseLength {
		t.Fatalf("default cap wrong: got %d codepoints, want %d",
			len([]rune(got)), DefaultMaxResponseLength)
	}
}

// Branch 4, group — key_field + groups, keys sorted the way Python sorts
// them: non-digit keys first (alphabetical), then digit keys as ASCENDING
// INT ("2" before "10"; lexicographically it would reverse). The last
// occurrence of a repeated key wins; string sections fold in after the int
// ones (parse_group runs both regex passes).
func TestInvestigateDeviceGroupsSortedAndFolded(t *testing.T) {
	s, _ := fakeCamera(t, map[string]string{
		// line order is deliberately scrambled: 10 first, then 2, then the
		// string label, then 2 again.
		"mdattr": `area[10]="x=90";` + "\n" + `area[2]="x=10";` + "\n" + `area['label']="m=1";` + "\n" + `area[2]="x=20w=30";` + "\n",
	})
	got := (&Agent{Settings: s}).investigateDevice(map[string]any{"command_id": "mdattr"})
	want := `{"ok": true, "command_id": "mdattr", "key_field": "area", "groups": [{"key": "label", "area": "m=1"}, {"key": "2", "area": "x=20w=30"}, {"key": "10", "area": "x=90"}]}`
	if got != want {
		t.Errorf("group branch drifted:\n got %s\nwant %s", got, want)
	}
	// Guard: "2" precedes "10" (integer order, not string order).
	if i2, i10 := strings.Index(got, `"key": "2"`), strings.Index(got, `"key": "10"`); i2 < 0 || i10 < 0 || i2 > i10 {
		t.Errorf("group order broken: idx2=%d idx10=%d", i2, i10)
	}
}

// Missing / non-string command_id: the spec-approved text (a documented
// deviation from Python's pydantic ValidationError body the model would
// otherwise see — the LLM only gets this string).
func TestInvestigateDeviceMissingAndNonStringCommandID(t *testing.T) {
	want := "Tool call failed: missing 'command_id' argument"
	a := &Agent{}
	for name, args := range map[string]map[string]any{
		"absent key": {"command_id": nil},
		"empty map":  {},
		"non-string": {"command_id": 42},
	} {
		if got := a.investigateDevice(args); got != want {
			t.Errorf("%s: drifted:\n got %q\nwant %q", name, got, want)
		}
	}
}

// dumpsCompact's float rendering follows Python's repr (the format
// json.dumps delegates to): integral floats get ".0", large floats fall
// through to 'g'. (The live camera payload only ever carries strings and
// bools, so this is a defensive path — pinned here anyway.)
func TestDumpsCompactFloatParity(t *testing.T) {
	checks := []struct {
		in   float64
		want string
	}{
		{1.0, "1.0"},
		{2.5, "2.5"},
		{0.0, "0.0"},
		{-3.0, "-3.0"},
		{1e300, "1e+300"},
	}
	for _, c := range checks {
		got := dumpsCompact(jsonObject{{key: "f", val: c.in}}, false)
		want := `{"f": ` + c.want + `}`
		if got != want {
			t.Errorf("%v: got %s want %s", c.in, got, want)
		}
	}
}

// dumpsCompact's escape table, both modes. Every case below was verified
// against json.dumps() in this repo's .venv: C0 controls short-escape in
// BOTH modes; NUL/0x1f always \u00XX; DEL raw under ensure_ascii=False;
// non-ASCII raw under False, \uXXXX (surrogate pairs, lowercase) under
// True.
func TestDumpsCompactEscapeModes(t *testing.T) {
	cases := []struct {
		in string
		t  string // ascii=true
		f  string // ascii=false
	}{
		{"a\x00b", `"a\u0000b"`, `"a\u0000b"`},
		{"a\x1fb", `"a\u001fb"`, `"a\u001fb"`},
		{"a\x7fb", `"a\u007fb"`, "\x22a\x7fb\x22"}, // raw DEL only in False mode (\x22 = the JSON quote byte)
		{"tab\tcr\rnl\n", `"tab\tcr\rnl\n"`, `"tab\tcr\rnl\n"`},
		{"back\\sl", `"back\\sl"`, `"back\\sl"`},
		{"\b\f", `"\b\f"`, `"\b\f"`},
		{"é☃", `"\u00e9\u2603"`, `"é☃"`},
		{"𝄞", `"\ud834\udd1e"`, `"𝄞"`},
	}
	for _, c := range cases {
		if got := dumpsCompact(c.in, true); got != c.t {
			t.Errorf("ascii=true %q: got %s want %s", c.in, got, c.t)
		}
		if got := dumpsCompact(c.in, false); got != c.f {
			t.Errorf("ascii=false %q: got %s want %s", c.in, got, c.f)
		}
	}
}
