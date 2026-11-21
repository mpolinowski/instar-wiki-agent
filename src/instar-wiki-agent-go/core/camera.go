package core

// Camera HTTP layer: read the device, and write / verify an approved plan.
// A 1:1 port of camera.py (Phase 8, step 1).
//
// Two entry points cover everything (per the "one function per direction"
// rule):
//
//	CurrentState(s, commandID) — the ONLY way to read the camera.
//	ExecutePlan(s, changes)    — the ONLY way to write the camera.
//
// The LLM never constructs a device URL and never reaches ExecutePlan
// directly; only the approved actor node in the graph calls it.
//
// GET responses use one of three line shapes, all handled here:
//
//	key="value";          flat                 (getodattr)
//	key[N]="value";       indexed by int       (getmdattr, getcoverattr)
//	key['label']="value"; indexed by string    (setscheduleex, setsdaction)
//
// Error messages mirror camera.py verbatim (byte-pinned by the tests).

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// All device traffic uses this fixed CGI path. The parameter name/value come
// from the static registry — never from the model.
const CGIPath = "/param.cgi"

// --- response line shapes (parity: _FLAT_RE / _IDX_INT_RE / _IDX_STR_RE) ---

var (
	flatLineRe   = regexp.MustCompile(`(?m)^([A-Za-z_]+)="([^"]*)";`)
	indexOfIntRe = regexp.MustCompile(`(?m)^([A-Za-z_]+)\[(\d+)\]="([^"]*)";`)
	indexOfStrRe = regexp.MustCompile(`(?m)^([A-Za-z_]+)\['([^']*)'\]="([^"]*)";`)
	responseRe   = regexp.MustCompile(`(?m)^response="([^"]*)";`)
)

// Param is one key/value pair of a CGI query, in wire order. Go maps carry no
// order, and the device refuses a write whose query does not lead with cmd —
// so the ordered slice (not a map) is the wire format.
type Param struct {
	Name  string
	Value string
}

// ---------------------------------------------------------------------------
// Parsers
// ---------------------------------------------------------------------------

// ParseFlat — parse `key="value";` lines (the flat command shape).
func ParseFlat(body string) map[string]string {
	matches := flatLineRe.FindAllStringSubmatch(body, -1)
	out := make(map[string]string, len(matches))
	for _, m := range matches {
		out[m[1]] = m[2]
	}
	return out
}

// ParseGroup — parse indexed lines into {key: {field: value}}.
//
// Handles both integer indices (enable[1]="0";) and string section labels
// (week0['planrec']="PP..";). Keys are returned as strings, like Python's
// parser (int indices arrive as their string form).
func ParseGroup(body string) map[string]map[string]string {
	groups := map[string]map[string]string{}
	fold := func(re *regexp.Regexp) {
		for _, m := range re.FindAllStringSubmatch(body, -1) {
			g := groups[m[2]]
			if g == nil {
				g = map[string]string{}
				groups[m[2]] = g
			}
			g[m[1]] = m[3]
		}
	}
	fold(indexOfIntRe)
	fold(indexOfStrRe)
	return groups
}

// parseFlatOrdered — same fold as ParseFlat (first occurrence sets the
// position, a later duplicate key overwrites the value), but returns an
// ORDERED object. The camera tool's byte contract includes field order,
// which is insertion order in Python and random in Go maps.
func parseFlatOrdered(body string) jsonObject {
	out := jsonObject{}
	pos := map[string]int{}
	for _, m := range flatLineRe.FindAllStringSubmatch(body, -1) {
		if i, has := pos[m[1]]; has {
			out[i].val = m[2]
		} else {
			pos[m[1]] = len(out)
			out = append(out, jsonField{key: m[1], val: m[2]})
		}
	}
	return out
}

// parseGroupOrdered — same fold as ParseGroup (int indices first, then
// string labels, setdefault semantics), ordered: group keys in first-seen
// order, each group's fields in first-seen order.
func parseGroupOrdered(body string) jsonObject {
	out := jsonObject{}
	pos := map[string]int{}
	fieldPos := map[string]map[string]int{}
	fold := func(regex *regexp.Regexp) {
		for _, m := range regex.FindAllStringSubmatch(body, -1) {
			key, field, value := m[2], m[1], m[3]
			i, has := pos[key]
			if !has {
				i = len(out)
				pos[key] = i
				fieldPos[key] = map[string]int{}
				out = append(out, jsonField{key: key, val: jsonObject{}})
			}
			group := out[i].val.(jsonObject)
			if j, hasField := fieldPos[key][field]; hasField {
				group[j].val = value
			} else {
				fieldPos[key][field] = len(group)
				group = append(group, jsonField{key: field, val: value})
			}
			out[i].val = group
		}
	}
	fold(indexOfIntRe)
	fold(indexOfStrRe)
	return out
}

// CurrentState — read the current state of one command, normalized by its
// scope (parity: current_state).
//
//	flat  -> {"fields": {name: value}}
//	group -> {"key_field": ..., "groups": {key: {name: value}}}
func CurrentState(s *Settings, commandID string) (map[string]any, error) {
	command, present := CommandsByID[commandID]
	if !present {
		return nil, errors.New("unknown command " + commandID)
	}
	body, err := ReadCommand(s, commandID)
	if err != nil {
		return nil, err
	}
	if command.Scope == "group" {
		return map[string]any{
			"key_field": *command.KeyField,
			"groups":    ParseGroup(body),
		}, nil
	}
	fields := map[string]string{}
	for k, v := range ParseFlat(body) {
		// `cmd`/`response` are protocol lines, not fields of the command.
		if k != "cmd" && k != "response" {
			fields[k] = v
		}
	}
	return map[string]any{"fields": fields}, nil
}

// ---------------------------------------------------------------------------
// HTTP (parity: _device_request)
// ---------------------------------------------------------------------------

// DeviceRequest — GET a fixed CGI path on the camera with basic auth.
//
// Raises on an unconfigured camera, on an invalid path, on empty or non-200
// responses — the camera answers unauthenticated requests with an empty 200
// body, which must be treated as a failure instead of fed to callers as
// empty state. The body is also checked for a response="…" status line: the
// camera signals refusals with HTTP 200 and a non-200 code in the body
// (verified live — a write it rejects answers response="301"), which must
// surface as an error instead of applied: True.
//
// Path validation is Python's (leading "/" but not "//"), not the ^/param\.cgi$
// shorthand in the plan — the byte-pinned tests assert the exact Python
// message against a non-anchored path.
func DeviceRequest(s *Settings, path string, params []Param) (string, error) {
	if !s.Device.Configured() {
		return "", errors.New(NoCameraMessage)
	}
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return "", fmt.Errorf("Invalid CGI path: %s", pyRepr(path))
	}

	target := *s.Device.BaseURL + path // Configured() guarantees non-nil above
	if len(params) > 0 {
		// urlencode with quote_plus, insertion order preserved. Go's
		// url.Values.Encode() would sort the keys and reorder the query —
		// the camera needs cmd to lead.
		parts := make([]string, len(params))
		for i, p := range params {
			parts[i] = url.QueryEscape(p.Name) + "=" + url.QueryEscape(p.Value)
		}
		target += "?" + strings.Join(parts, "&")
	}

	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return "", fmt.Errorf("device request failed: %v", err)
	}
	req.Header.Set("User-Agent", "INSTAR-Config-Agent/1.0")
	if s.Device.Username != "" && s.Device.Password != "" {
		// base64("user:pass") — SetBasicAuth does exactly this.
		token := base64.StdEncoding.EncodeToString([]byte(s.Device.Username + ":" + s.Device.Password))
		req.Header.Set("Authorization", "Basic "+token)
	}

	client := &http.Client{Timeout: time.Duration(s.Device.Timeout * float64(time.Second))}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("device request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Parity: Python's urlopen raises HTTPError before the
		// `response.status != 200` check below could ever fire, so the
		// observable text is str(HTTPError), not the RuntimeError form.
		return "", fmt.Errorf("HTTP Error %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("device request failed: %v", err)
	}
	body := string(raw) // Python: decode utf-8 with errors="replace"

	if strings.TrimSpace(body) == "" {
		return "", errors.New("Device returned an empty response (check URL and credentials)")
	}
	// Trust the body's own status line, not just the HTTP one: a refused
	// write arrives as HTTP 200 with response="…" != 200 and the value left
	// unchanged.
	if m := responseRe.FindStringSubmatch(body); m != nil && m[1] != "200" {
		return "", fmt.Errorf("Device rejected the request (response='%s')", m[1])
	}
	return body, nil
}

// ---------------------------------------------------------------------------
// The single GET entry point
// ---------------------------------------------------------------------------

// ReadCommand — read one command's current state from the camera.
//
// This is the ONLY function that performs a device read. commandID must be a
// registered command id (e.g. "mdattr", "odattr"); the get CGI (get<id>) is
// resolved from the registry.
func ReadCommand(s *Settings, commandID string) (string, error) {
	cmd := GetCommand(commandID)
	if cmd == nil {
		return "", fmt.Errorf("Unknown command %s. Known: %s",
			pyRepr(commandID), strings.Join(ReadableIDs(), ", "))
	}
	return DeviceRequest(s, CGIPath, []Param{{Name: "cmd", Value: cmd.GetCGI()}})
}

// ---------------------------------------------------------------------------
// The single SET entry point: execute the approved plan
// ---------------------------------------------------------------------------

// buildWrite — build the full-field write params for one change.
//
// INSTAR set commands expect a coherent field set, so we carry through every
// registered field present in the current read, then apply the approved
// overrides on top. Fields outside the registry are never sent.
func buildWrite(command *CameraCommand, key *string, current map[string]string, overrides map[string]string) ([]Param, error) {
	params := []Param{{Name: "cmd", Value: command.SetCGI()}}
	if command.Scope == "group" {
		if command.KeyField == nil || key == nil { // validated upstream
			return nil, fmt.Errorf("%s: group command is missing its key", command.ID)
		}
		params = append(params, Param{Name: *command.KeyField, Value: *key})
	}
	for i := range command.Fields {
		if v, present := current[command.Fields[i].Name]; present {
			params = append(params, Param{Name: command.Fields[i].Name, Value: v})
		}
	}
	// dict.update parity: an override replaces its key in place (original
	// position kept); a brand-new key is appended. Validated params arrive
	// sorted on the Python side; sort here too so the wire order is
	// deterministic.
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := overrides[k]
		replaced := false
		for i := range params {
			if params[i].Name == k {
				params[i].Value = v
				replaced = true
				break
			}
		}
		if !replaced {
			params = append(params, Param{Name: k, Value: v})
		}
	}
	return params, nil
}

// failure — a plan failure in the exact _failure shape (ok, error, then the
// partial-write warning). jsonObject, not a map: the result gets serialized
// with dumpsCompact, and a map would render as literal "null" there.
func failure(error string, partial bool) jsonObject {
	result := jsonObject{{key: "ok", val: false}, {key: "error", val: error}}
	if partial {
		result = append(result, jsonField{key: "warning", val: "Some writes may have already landed; inspect the camera."})
	}
	return result
}

// ExecutePlan — execute a validated plan against the camera: write each
// change, then read the settings back to verify. Returns the result in
// execute_plan's exact key order: ok, results, [verification, (warning |
// executed_at)] — a jsonObject, because the resume path serializes it with
// dumpsCompact for the ground-truth message and a map would go to "null".
//
// changes is a raw plan (re-validated here as a defence in depth). This is
// the ONLY function that writes to the device. Nothing is written until a
// specific change has been read + built successfully, and a malformed change
// aborts the whole plan before any further write.
func ExecutePlan(s *Settings, changes any) (jsonObject, error) {
	validated, err := ValidateChanges(changes)
	if err != nil {
		return failure(fmt.Sprintf("Plan validation failed: %v", err.Error()), false), nil
	}

	type write struct {
		command   *CameraCommand
		key       *string
		params    []Param
		overrides map[string]string
	}
	writes := []write{}

	// Phase 1: read + build every write up front so a bad later change is
	// discovered before ANY write is sent.
	for _, change := range validated {
		command := CommandsByID[change.CommandID]
		body, readErr := ReadCommand(s, change.CommandID)
		if readErr != nil {
			return failure(fmt.Sprintf("Could not read current state of %s: %v. Nothing was written.",
				command.ID, readErr.Error()), false), nil
		}

		var current map[string]string
		if command.Scope == "group" {
			groups := ParseGroup(body)
			key := ""
			if change.Key != nil {
				key = *change.Key
			}
			current = groups[key]
			if len(current) == 0 {
				return failure(fmt.Sprintf("%s: no current state found for %s=%s. Nothing was written.",
					command.ID, *command.KeyField, pyRepr(key)), true), nil
			}
		} else {
			current = ParseFlat(body)
		}

		writeParams, buildErr := buildWrite(command, change.Key, current, change.Params)
		if buildErr != nil {
			return failure(buildErr.Error(), true), nil
		}
		writes = append(writes, write{command: command, key: change.Key, params: writeParams, overrides: change.Params})
	}

	label := func(w write) string {
		if w.key != nil {
			return w.command.ID + "/" + *w.key
		}
		return w.command.ID
	}

	// Phase 2: send the writes.
	results := []jsonObject{}
	for _, w := range writes {
		if _, sendErr := DeviceRequest(s, CGIPath, w.params); sendErr != nil {
			results = append(results, jsonObject{
				{key: "command", val: label(w)},
				{key: "applied", val: false},
				{key: "error", val: sendErr.Error()},
			})
			return jsonObject{
				{key: "ok", val: false},
				{key: "results", val: results},
				{key: "warning", val: "Stopped on the first failed write; earlier writes may have landed."},
			}, nil
		}
		results = append(results, jsonObject{
			{key: "command", val: label(w)},
			{key: "applied", val: true},
		})
	}

	// Phase 3: read back and verify the overwritten fields.
	// verification keeps label order (Python: dict insertion order = writes
	// order); expected/got iterate the override keys SORTED — commands.py's
	// validate_params stored them sorted, and json.dumps keeps dict order.
	verification := jsonObject{}
	allVerified := true
	for _, w := range writes {
		l := label(w)
		afterBody, readErr := ReadCommand(s, w.command.ID)
		if readErr != nil {
			allVerified = false
			verification = append(verification, jsonField{key: l, val: jsonObject{
				{key: "verified", val: false},
				{key: "error", val: fmt.Sprintf("unable to read back: %v", readErr.Error())},
			}})
			continue
		}
		var after map[string]string
		if w.command.Scope == "group" {
			key := ""
			if w.key != nil {
				key = *w.key
			}
			after = ParseGroup(afterBody)[key]
		} else {
			after = ParseFlat(afterBody)
		}
		if after == nil {
			after = map[string]string{}
		}
		keys := make([]string, 0, len(w.overrides))
		for k := range w.overrides {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		// expected/got are COMPLETE (Python: two independent comprehensions —
		// no early exit on a mismatch), and matches is Python's all() over
		// the items: empty overrides ⇒ verified True.
		expected := jsonObject{}
		gotObj := jsonObject{}
		for _, field := range keys {
			expected = append(expected, jsonField{key: field, val: w.overrides[field]})
			if v, present := after[field]; present {
				gotObj = append(gotObj, jsonField{key: field, val: v})
			} else {
				gotObj = append(gotObj, jsonField{key: field, val: nil}) // after.get(f) → null
			}
		}
		matches := true
		for _, field := range keys {
			if v, present := after[field]; !present || v != w.overrides[field] {
				matches = false
			}
		}
		if !matches {
			allVerified = false
		}
		verification = append(verification, jsonField{key: l, val: jsonObject{
			{key: "verified", val: matches},
			{key: "expected", val: expected},
			{key: "got", val: gotObj},
		}})
	}

	result := jsonObject{
		{key: "ok", val: allVerified},
		{key: "results", val: results},
		{key: "verification", val: verification},
	}
	if !allVerified {
		result = append(result, jsonField{key: "warning", val: "The camera read back different values than proposed. Inspect the camera before retrying."})
	} else {
		// parity: time.time() seconds-with-fraction, rendered by writePyFloat.
		now := time.Now()
		result = append(result, jsonField{key: "executed_at", val: float64(now.Unix()) + float64(now.Nanosecond())/1e9})
	}
	return result, nil
}

// NewPlanID — a 12-hex-digit plan identity, parity with Python's
// uuid.uuid4().hex[:12] (the first 6 random bytes). The approval gate
// (later step) issues one per proposed plan and the UI's approve call must
// echo it back.
func NewPlanID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is fatal for a secure identity — never fall
		// back to a predictable id.
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}
