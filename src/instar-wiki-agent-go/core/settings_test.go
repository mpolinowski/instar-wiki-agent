package core

// Mirrors the step-1 guard-rail and config tests from tests/test_camera.py:
// device-URL validation, CGI-path guard, empty-200-body guard, refusal-body
// guard — plus the .env loader semantics. Error strings are byte-pinned.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setWikiAndLLM gives the required (non-camera) configuration so the device
// section can be tested in isolation — parity: the pytest make_settings()
// fixture plus its os.environ.setdefault block.
func setWikiAndLLM(t *testing.T) {
	t.Helper()
	t.Setenv("INSTAR_WIKI_BASE_EN", "https://wiki.instar.com/en")
	t.Setenv("INSTAR_WIKI_BASE_DE", "https://wiki.instar.com/de")
	t.Setenv("INSTAR_SEARCH_EN", "https://search.instar.wiki/wiki_en/_search")
	t.Setenv("INSTAR_SEARCH_DE", "https://search.instar.wiki/wiki_de/_search")
	t.Setenv("LLM_MODEL", "qwen3.8:latest")
	t.Setenv("LLM_BASE_URL", "http://localhost:11434/v1")
	t.Setenv("INSTAR_DEVICE_URL", "")
	t.Setenv("INSTAR_DEVICE_USERNAME", "")
	t.Setenv("INSTAR_DEVICE_PASSWORD", "")
}

// deviceSettings builds a self-contained Settings pointing at base (parity:
// the inline Settings(...) in the Python guard-rail tests).
func deviceSettings(base string) *Settings {
	return &Settings{
		Device: DeviceConfig{
			BaseURL:  &base,
			Username: "admin",
			Password: "test-password",
			Timeout:  5.0,
		},
	}
}

func TestDeviceIsOptionalWhenURLIsMissing(t *testing.T) {
	setWikiAndLLM(t)
	s, err := LoadSettingsFromEnv()
	if err != nil {
		t.Fatalf("a missing INSTAR_DEVICE_URL must never be a config error: %v", err)
	}
	if s.Device.Configured() {
		t.Fatal("device must report unconfigured")
	}
	// and camera traffic fails with the pinned message, not a crash/panic
	_, err = DeviceRequest(s, "/param.cgi", []Param{{Name: "cmd", Value: "getodattr"}})
	if err == nil || err.Error() != NoCameraMessage {
		t.Fatalf("expected NO_CAMERA_MESSAGE, got: %v", err)
	}
}

func TestDeviceURLRejectsEmbeddedCredentials(t *testing.T) {
	setWikiAndLLM(t)
	t.Setenv("INSTAR_DEVICE_URL", "http://user:pass@192.168.2.224")
	_, err := LoadSettingsFromEnv()
	if err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("expected a 'credentials' config error, got: %v", err)
	}
}

func TestDeviceURLRejectsPathAndQuery(t *testing.T) {
	setWikiAndLLM(t)
	t.Setenv("INSTAR_DEVICE_URL", "http://192.168.2.224/param.cgi?cmd=x")
	_, err := LoadSettingsFromEnv()
	if err == nil || !strings.Contains(err.Error(), "path") {
		t.Fatalf("expected a 'path' config error, got: %v", err)
	}
}

func TestDeviceURLTrailingSlashIsTrimmed(t *testing.T) {
	setWikiAndLLM(t)
	t.Setenv("INSTAR_DEVICE_URL", "http://192.168.2.224/")
	s, err := LoadSettingsFromEnv()
	if err != nil {
		t.Fatalf("trailing slash must be accepted: %v", err)
	}
	if *s.Device.BaseURL != "http://192.168.2.224" {
		t.Fatalf("stored base URL = %q", *s.Device.BaseURL)
	}
}

func TestDeviceRequestRejectsBadCGIPath(t *testing.T) {
	s := deviceSettings("http://127.0.0.1:9")
	_, err := DeviceRequest(s, "param.cgi", []Param{{Name: "cmd", Value: "x"}})
	if err == nil || !strings.Contains(err.Error(), "Invalid CGI path") {
		t.Fatalf("expected an 'Invalid CGI path' error, got: %v", err)
	}
}

func TestDeviceRequestTreatsEmptyBodyAsFailure(t *testing.T) {
	// The camera answers unauthenticated requests with an empty 200 body;
	// that must surface as a hard failure instead of "empty state".
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	_, err := DeviceRequest(deviceSettings(ts.URL), "/param.cgi",
		[]Param{{Name: "cmd", Value: "getnetattr"}})
	if err == nil || !strings.Contains(err.Error(), "empty response") {
		t.Fatalf("expected an 'empty response' error, got: %v", err)
	}
}

func TestDeviceRequestTreatsARefusalBodyAsFailure(t *testing.T) {
	// The camera refuses some requests with HTTP 200 and its own status
	// line in the body (wire-captured against the real device: a write it
	// rejects answers response="301" and applies nothing).
	refusal := `cmd="";` + "\n" + `response="301";` + "\n"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(refusal))
	}))
	defer ts.Close()

	_, err := DeviceRequest(deviceSettings(ts.URL), "/param.cgi",
		[]Param{{Name: "cmd", Value: "setodattr"}, {Name: "enable", Value: "1"}})
	if err == nil || err.Error() != `Device rejected the request (response='301')` {
		t.Fatalf("expected the pinned refusal error, got: %v", err)
	}
}

func TestDeviceRequestAcceptsA200BodyWithA200StatusLine(t *testing.T) {
	// response="200"; is a SUCCESS marker — it must not be treated as a
	// refusal.
	body := `cmd="getodattr";` + "\n" + `enable="1";` + "\n" + `response="200";` + "\n"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	got, err := DeviceRequest(deviceSettings(ts.URL), "/param.cgi",
		[]Param{{Name: "cmd", Value: "getodattr"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != body {
		t.Fatalf("body altered in transit:\n%q\n%q", got, body)
	}
}

func TestDeviceRequestPreservesQueryParameterOrder(t *testing.T) {
	// cmd must lead the query for the camera to accept the write (Python
	// builds params in order by construction; Go must too).
	var seenQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`response="200";`))
	}))
	defer ts.Close()

	_, err := DeviceRequest(deviceSettings(ts.URL), "/param.cgi",
		[]Param{{Name: "zz_after", Value: "1"}, {Name: "cmd", Value: "setodattr"}, {Name: "enable", Value: "1"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if seenQuery != "zz_after=1&cmd=setodattr&enable=1" {
		t.Fatalf("query order scrambled: %q", seenQuery)
	}
}

func TestDeviceRequestSendsBasicAuth(t *testing.T) {
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`response="200";`))
	}))
	defer ts.Close()

	_, err := DeviceRequest(deviceSettings(ts.URL), "/param.cgi",
		[]Param{{Name: "cmd", Value: "getodattr"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// base64("admin:test-password")
	want := "Basic YWRtaW46dGVzdC1wYXNzd29yZA=="
	if gotAuth != want {
		t.Fatalf("Authorization = %q, want %q", gotAuth, want)
	}
}

// ---------------------------------------------------------------------------
// Settings validation (byte-pinned parity with config.py)
// ---------------------------------------------------------------------------

func TestLoadSettingsRequiresTheWikiKeys(t *testing.T) {
	setWikiAndLLM(t)
	t.Setenv("INSTAR_WIKI_BASE_EN", "")
	_, err := LoadSettingsFromEnv()
	want := "Missing required environment variable INSTAR_WIKI_BASE_EN. " +
		"Copy .env.example to .env and fill in your camera, wiki, and LLM details."
	if err == nil || err.Error() != want {
		t.Fatalf("got %q, want %q", err, want)
	}
}

func TestLoadSettingsRejectsABadWikiURL(t *testing.T) {
	setWikiAndLLM(t)
	t.Setenv("INSTAR_WIKI_BASE_EN", "ftp://wiki.instar.com/en")
	_, err := LoadSettingsFromEnv()
	if err == nil || !strings.Contains(err.Error(), "WIKI url must be a valid http(s) URL") {
		t.Fatalf("expected the WIKI url message, got: %v", err)
	}
}

func TestLoadSettingsValidateTemperature(t *testing.T) {
	setWikiAndLLM(t)
	t.Setenv("LLM_TEMPERATURE", "2")
	_, err := LoadSettingsFromEnv()
	if err == nil || !strings.Contains(err.Error(), "LLM_TEMPERATURE must be between 0 and 1, got 2.0") {
		t.Fatalf("expected the pinned range message, got: %v", err)
	}

	t.Setenv("LLM_TEMPERATURE", "abc")
	_, err = LoadSettingsFromEnv()
	if err == nil || !strings.Contains(err.Error(), `LLM_TEMPERATURE must be a number, got 'abc'`) {
		t.Fatalf("expected the pinned number message, got: %v", err)
	}
}

func TestLoadSettingsFallsBackToTheOllamaAPIKey(t *testing.T) {
	setWikiAndLLM(t)
	s, err := LoadSettingsFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.LLM.APIKey != "ollama" {
		t.Fatalf("APIKey = %q, want ollama", s.LLM.APIKey)
	}
}

func TestLoadSettingsAppliesThePlanDefaults(t *testing.T) {
	setWikiAndLLM(t)
	s, err := LoadSettingsFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.MaxPlanAgeSeconds != 600 || s.MaxResponseLength != 10000 {
		t.Fatalf("defaults wrong: %d / %d", s.MaxPlanAgeSeconds, s.MaxResponseLength)
	}
}

func TestScrapeHostsComesFromTheWikiBases(t *testing.T) {
	s := &Settings{Wiki: WikiConfig{
		ENBase: "https://wiki.example.com/en",
		DEBase: "https://wiki-de.example.com/de",
	}}
	hosts := s.Wiki.ScrapeHosts()
	if len(hosts) != 2 || hosts[0] != "wiki-de.example.com" || hosts[1] != "wiki.example.com" {
		t.Fatalf("hosts = %v", hosts)
	}
}

// ---------------------------------------------------------------------------
// Stdlib .env loader semantics (parity: load_dotenv)
// ---------------------------------------------------------------------------

func TestDotenvFileParsingAndRealEnvPrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := strings.Join([]string{
		"# a comment line",
		"",
		"ENVIRON_TEST_PLAIN=value-plain",
		`ENVIRON_TEST_SINGLE='single quoted'`,
		`ENVIRON_TEST_DOUBLE="double quoted"`,
		"export ENVIRON_TEST_EXPORTED=exported-value",
		"ENVIRON_TEST_WINNER=from-file",
		"NOEQUALSLINE",
		"ENVIRON_TEST_TRAILING = padded ",
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENVIRON_TEST_WINNER", "from-real-env")
	for _, key := range []string{
		"ENVIRON_TEST_PLAIN", "ENVIRON_TEST_SINGLE", "ENVIRON_TEST_DOUBLE",
		"ENVIRON_TEST_EXPORTED", "ENVIRON_TEST_WINNER", "ENVIRON_TEST_TRAILING",
	} {
		t.Cleanup(func() { os.Unsetenv(key) })
	}

	loadDotenvFile(path)

	want := map[string]string{
		"ENVIRON_TEST_PLAIN":    "value-plain",
		"ENVIRON_TEST_SINGLE":   "single quoted",
		"ENVIRON_TEST_DOUBLE":   "double quoted",
		"ENVIRON_TEST_EXPORTED": "exported-value",
		"ENVIRON_TEST_WINNER":   "from-real-env", // real environment always wins
		"ENVIRON_TEST_TRAILING": "padded",
	}
	for key, desired := range want {
		if got := os.Getenv(key); got != desired {
			t.Errorf("%s = %q, want %q", key, got, desired)
		}
	}
}

func TestFindProjectRootDiscoversTheRepoMarker(t *testing.T) {
	// Running from <repo>/src/instar-wiki-agent-go[...]/core, the nearest
	// ancestor with assets/object-detection/ is the repository root.
	root, ok := findProjectRoot()
	if !ok {
		t.Skip("assets/object-detection marker not reachable from the test CWD")
	}
	if !strings.HasSuffix(root, "instar-wiki-agent") && !filepath.IsAbs(root) {
		t.Fatalf("root not absolute: %q", root)
	}
	if !isDir(filepath.Join(root, "assets", "object-detection")) {
		t.Fatalf("returned %q but the marker is missing there", root)
	}
}
