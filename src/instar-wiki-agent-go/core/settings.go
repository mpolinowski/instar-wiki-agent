package core

// Runtime configuration loaded from the environment / .env file — a 1:1 port
// of config.py (Phase 8, step 1 + the Phase 9 CODE_* section).
//
// Every external dependency (camera, wiki search, LLM) is configured through
// the process environment. A .env file is loaded at startup so the app runs
// out of the box without exporting variables by hand. Real environment
// variables always take precedence over .env; the file is an addition, not
// an override.
//
// Required:
//
//	INSTAR_WIKI_BASE_EN     e.g. https://wiki.instar.com/en
//	INSTAR_WIKI_BASE_DE     e.g. https://wiki.instar.com/de
//	INSTAR_SEARCH_EN        e.g. https://search.instar.wiki/wiki_en/_search
//	INSTAR_SEARCH_DE        e.g. https://search.instar.wiki/wiki_de/_search
//	LLM_MODEL               e.g. qwen3.8:latest
//	LLM_BASE_URL            e.g. http://localhost:11434/v1
//
// Optional — camera. The camera is OPTIONAL: a missing base URL simply means
// the camera tools answer with NoCameraMessage instead of the app failing to
// start. A base URL that is present but malformed is still a config error.
//
//	INSTAR_DEVICE_URL        e.g. http://192.168.2.224
//	INSTAR_DEVICE_USERNAME   e.g. admin
//	INSTAR_DEVICE_PASSWORD   e.g. P@ssword123
//
// Optional (sensible defaults):
//
//	LLM_TEMPERATURE           0.6
//	LLM_TOP_P                 0.95
//	LLM_API_KEY               ollama
//
// Optional (codebase RAG — Phase 9; the app works fine without them):
//
//	CODE_COLLECTION           object_detection
//	CODE_EMBEDDING_MODEL      qwen3-embedding:0.6b
//	CODE_DB_DIR               <project root>/db
//	CODE_ASSETS_DIR           <project root>/assets/object-detection
//	CODE_EMBEDDING_BASE_URL   <falls back to LLM_BASE_URL>
//
// Validation order and error messages mirror Python's get_settings() exactly:
// the device URL is validated first, then the wiki keys are all REQUIRED
// before any URL validation runs, then the LLM keys — so a broken .env
// reports the same first error in both apps.

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// NoCameraMessage — the camera tools answer with this instead of crashing
// (parity: NO_CAMERA_MESSAGE, verbatim).
const NoCameraMessage = `No camera is configured. Set INSTAR_DEVICE_URL (and optionally INSTAR_DEVICE_USERNAME / INSTAR_DEVICE_PASSWORD) in the environment, then restart the app to enable camera inspection.`

// Defaults for the plan lifecycle (approval window) and tool output handling
// (parity: Settings.max_plan_age_seconds / max_response_length — fixed
// defaults, not env keys on the Python side).
const (
	DefaultMaxPlanAgeSeconds = 600
	DefaultMaxResponseLength = 10000
)

// ConfigError is raised when required configuration is missing or malformed
// (parity: ConfigError).
type ConfigError struct {
	Message string
}

func (e *ConfigError) Error() string { return e.Message }

func configError(format string, args ...any) *ConfigError {
	return &ConfigError{Message: fmt.Sprintf(format, args...)}
}

// ---------------------------------------------------------------------------
// Stdlib-only .env loader (parity: load_dotenv(root/.env); load_dotenv())
//
// KEY=VALUE lines; blank lines and # comments are ignored; an optional
// "export " prefix and optional single/double quotes are accepted; variables
// already in the environment are NEVER overridden. No dependency — godotenv
// stays out of go.mod, per the plan.
// ---------------------------------------------------------------------------

// LoadDotenv loads .env from the project root (discovered like the Rust
// app: the nearest ancestor whose assets/object-detection/ directory — a
// repo-specific marker — exists) and from the current working directory.
// Errors are non-fatal: a missing .env is a normal state (a dev running
// with exported variables).
func LoadDotenv() {
	if root, ok := findProjectRoot(); ok {
		loadDotenvFile(filepath.Join(root, ".env"))
	}
	loadDotenvFile(".env")
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// findProjectRoot mirrors the Rust app's discovery: walk up from the CWD
// (max 10 levels) looking for assets/object-detection/ — the repo marker.
func findProjectRoot() (string, bool) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", false
	}
	dir := cwd
	for i := 0; i < 10; i++ {
		if isDir(filepath.Join(dir, "assets", "object-detection")) {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir { // reached the filesystem root
			break
		}
		dir = parent
	}
	return "", false
}

// projectRootOrCwd anchors the CODE_* path defaults. Python anchors at
// __file__ (which always resolves); Go discovers the repo marker from the
// CWD and falls back to the CWD itself when the marker is unreachable —
// documented adaptation, see the Phase 9 report.
func projectRootOrCwd() string {
	if root, ok := findProjectRoot(); ok {
		return root
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return "."
}

// plainEnvGet mirrors Python's os.environ.get(name, default): the default
// applies ONLY when the variable is unset — an explicitly empty value stays
// empty (unlike the `or` fallback the path settings use).
func plainEnvGet(name, defaultValue string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return defaultValue
}

func loadDotenvFile(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return // absent .env — nothing to load (real env still applies)
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export"))
		}
		eq := strings.Index(line, "=")
		if eq <= 0 { // no key, or no '=' — ignore the line
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if key == "" || strings.ContainsAny(key, " \t") {
			continue
		}
		value := strings.TrimSpace(line[eq+1:])
		value = stripDotenvQuotes(value)
		if _, exists := os.LookupEnv(key); exists {
			continue // real environment always wins
		}
		os.Setenv(key, value)
	}
}

// stripDotenvQuotes peels one layer of matching quotes and resolves the
// minimal escape set a .env file realistically needs ("\"" in double, '\\'
// anywhere). Single-quoted values are literal.
func stripDotenvQuotes(value string) string {
	if len(value) < 2 {
		return value
	}
	first, last := value[0], value[len(value)-1]
	if first == '"' && last == '"' {
		inner := value[1 : len(value)-1]
		if strings.Contains(inner, `\`) {
			return strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(inner)
		}
		return inner
	}
	if first == '\'' && last == '\'' {
		return value[1 : len(value)-1]
	}
	return value
}

// ---------------------------------------------------------------------------
// Typed settings (parity: DeviceConfig / WikiConfig / LLMConfig / Settings)
// ---------------------------------------------------------------------------

// DeviceConfig — connection details for the local camera.
type DeviceConfig struct {
	BaseURL  *string // nil = unconfigured (the camera section is optional)
	Username string
	Password string
	Timeout  float64 // per-request timeout in seconds (default 5.0)
}

// Configured — true when there is a URL to talk to at all (parity).
func (d DeviceConfig) Configured() bool { return d.BaseURL != nil }

// WikiConfig — wiki + search endpoints for BOTH languages (the agent is
// bilingual; the evaluator picks the EN or DE pair per query).
type WikiConfig struct {
	ENBase   string
	DEBase   string
	ENSearch string
	DESearch string
}

// ScrapeHosts — the hosts the scraper is allowed to fetch (security gate;
// parity: WikiConfig.scrape_hosts, order made deterministic).
func (w WikiConfig) ScrapeHosts() []string {
	set := map[string]bool{}
	for _, u := range []string{w.ENBase, w.DEBase} {
		if host, err := url.Parse(u); err == nil && host.Hostname() != "" {
			set[host.Hostname()] = true
		}
	}
	hosts := make([]string, 0, len(set))
	for h := range set {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	return hosts
}

// LLMConfig — any OpenAI-compatible chat endpoint (Ollama, vLLM, ...).
type LLMConfig struct {
	Model       string
	Temperature float64
	TopP        float64
	BaseURL     string
	APIKey      string
}

// CodebaseConfig — the local vector index over the annotated object-detection
// source code (parity: CodebaseConfig). Go reads the STATIC JSON artifact
// ({db_dir}/{collection}/code_index.json, falling back to
// {db_dir}/code_index.json) instead of a live Chroma store; the artifact is
// produced by scripts/export_code_index.py from the
// mcp-server-for-code-vector-ingestion output.
//
// Env semantics mirror config.py exactly: Collection and EmbeddingModel are
// plain get-with-default (an explicitly empty value stays empty), while
// DBDir and AssetsDir use the Python `or` fallback (empty env → default).
// EmbeddingBaseURL "" means "fall back to LLM.BaseURL at use time".
type CodebaseConfig struct {
	Collection       string
	DBDir            string
	AssetsDir        string
	EmbeddingModel   string
	EmbeddingBaseURL string
}

// Settings — aggregate runtime settings for the whole application.
type Settings struct {
	Device   DeviceConfig
	Wiki     WikiConfig
	LLM      LLMConfig
	Codebase CodebaseConfig

	MaxPlanAgeSeconds int // a plan is only executable within this window
	MaxResponseLength int // truncation cap for camera tool output
}

// ---------------------------------------------------------------------------
// Field validators (byte-pinned messages)
// ---------------------------------------------------------------------------

func requireEnvVar(name string) (string, error) {
	value := os.Getenv(name)
	if value == "" || strings.TrimSpace(value) == "" {
		return "", configError("Missing required environment variable %s. "+
			"Copy .env.example to .env and fill in your camera, wiki, and LLM details.", name)
	}
	return value, nil
}

func optFloat(name string, defaultValue float64) (float64, error) {
	raw := os.Getenv(name)
	if raw == "" || strings.TrimSpace(raw) == "" {
		return defaultValue, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, configError("%s must be a number, got %s", name, pyRepr(raw))
	}
	if !(value >= 0.0 && value <= 1.0) { // NaN fails both comparisons, like Python
		return 0, configError("%s must be between 0 and 1, got %s", name, pyRepr(value))
	}
	return value, nil
}

// checkSchemeHost (parity: _check_scheme_host) — http(s) with a hostname, no
// embedded credentials.
func checkSchemeHost(value, label string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Hostname() == "" {
		return "", configError("%s must be a valid http(s) URL: %s", label, pyRepr(value))
	}
	if parsed.User != nil {
		return "", configError("%s must not embed credentials: %s", label, pyRepr(value))
	}
	return value, nil
}

// checkDeviceBaseURL (parity: DeviceConfig._check_base_url) — the stricter
// device rule: scheme://host[:port] only, and trailing slashes are trimmed
// off the stored value.
func checkDeviceBaseURL(value string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Hostname() == "" {
		return "", configError("INSTAR_DEVICE_URL must be a valid http(s) URL")
	}
	if parsed.Path != "" && parsed.Path != "/" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", configError("INSTAR_DEVICE_URL must be just scheme://host[:port] with no path, query, or fragment")
	}
	if parsed.User != nil {
		return "", configError("INSTAR_DEVICE_URL must not embed credentials; use INSTAR_DEVICE_USERNAME / INSTAR_DEVICE_PASSWORD instead")
	}
	return strings.TrimRight(value, "/"), nil
}

// ---------------------------------------------------------------------------
// Loading (parity: get_settings — same checks, order and verbatim errors)
// ---------------------------------------------------------------------------

// loadSettingsFromEnv reads the process environment only — deterministic for
// tests, which want control over what is set (parity: the Rust app's
// load_from_env split).
func loadSettingsFromEnv() (*Settings, error) {
	// -- device (optional section; validated FIRST, like Python) ----------
	device := DeviceConfig{
		Timeout:  5.0,
		Username: os.Getenv("INSTAR_DEVICE_USERNAME"), // "" default, parity
		Password: os.Getenv("INSTAR_DEVICE_PASSWORD"),
	}
	if raw := os.Getenv("INSTAR_DEVICE_URL"); raw != "" && strings.TrimSpace(raw) != "" {
		base, err := checkDeviceBaseURL(raw)
		if err != nil {
			return nil, err
		}
		device.BaseURL = &base
	}

	// -- wiki (required; all four REQUIRED before any URL validation) -----
	enBase, err := requireEnvVar("INSTAR_WIKI_BASE_EN")
	if err != nil {
		return nil, err
	}
	deBase, err := requireEnvVar("INSTAR_WIKI_BASE_DE")
	if err != nil {
		return nil, err
	}
	enSearch, err := requireEnvVar("INSTAR_SEARCH_EN")
	if err != nil {
		return nil, err
	}
	deSearch, err := requireEnvVar("INSTAR_SEARCH_DE")
	if err != nil {
		return nil, err
	}
	enBase, err = checkSchemeHost(enBase, "WIKI url")
	if err != nil {
		return nil, err
	}
	deBase, err = checkSchemeHost(deBase, "WIKI url")
	if err != nil {
		return nil, err
	}
	enSearch, err = checkSchemeHost(enSearch, "WIKI url")
	if err != nil {
		return nil, err
	}
	deSearch, err = checkSchemeHost(deSearch, "WIKI url")
	if err != nil {
		return nil, err
	}

	// -- llm (required model + base_url; optional numerics) ---------------
	model, err := requireEnvVar("LLM_MODEL")
	if err != nil {
		return nil, err
	}
	baseURL, err := requireEnvVar("LLM_BASE_URL")
	if err != nil {
		return nil, err
	}
	temperature, err := optFloat("LLM_TEMPERATURE", 0.6)
	if err != nil {
		return nil, err
	}
	topP, err := optFloat("LLM_TOP_P", 0.95)
	if err != nil {
		return nil, err
	}
	apiKey := os.Getenv("LLM_API_KEY")
	if apiKey == "" {
		apiKey = "ollama" // parity: os.environ.get("LLM_API_KEY", "ollama") or "ollama"
	}
	baseURL, err = checkSchemeHost(baseURL, "LLM_BASE_URL")
	if err != nil {
		return nil, err
	}

	// -- codebase (Phase 9; every key optional, validated LAST, like Python) --
	// Plain-get keys: the default applies only when the variable is UNSET.
	collection := plainEnvGet("CODE_COLLECTION", "object_detection")
	embeddingModel := plainEnvGet("CODE_EMBEDDING_MODEL", "qwen3-embedding:0.6b")
	embeddingBaseURL := os.Getenv("CODE_EMBEDDING_BASE_URL")
	if embeddingBaseURL != "" {
		if _, err := checkSchemeHost(embeddingBaseURL, "CODE_EMBEDDING_BASE_URL"); err != nil {
			return nil, err
		}
	}
	// `or`-fallback keys: an empty env value falls back to the default.
	dbDir := os.Getenv("CODE_DB_DIR")
	if dbDir == "" {
		dbDir = filepath.Join(projectRootOrCwd(), "db")
	}
	assetsDir := os.Getenv("CODE_ASSETS_DIR")
	if assetsDir == "" {
		assetsDir = filepath.Join(projectRootOrCwd(), "assets", "object-detection")
	}

	return &Settings{
		Device: device,
		Wiki: WikiConfig{
			ENBase:   enBase,
			DEBase:   deBase,
			ENSearch: enSearch,
			DESearch: deSearch,
		},
		LLM: LLMConfig{
			Model:       model,
			Temperature: temperature,
			TopP:        topP,
			BaseURL:     baseURL,
			APIKey:      apiKey,
		},
		Codebase: CodebaseConfig{
			Collection:       collection,
			DBDir:            dbDir,
			AssetsDir:        assetsDir,
			EmbeddingModel:   embeddingModel,
			EmbeddingBaseURL: embeddingBaseURL,
		},
		MaxPlanAgeSeconds: DefaultMaxPlanAgeSeconds,
		MaxResponseLength: DefaultMaxResponseLength,
	}, nil
}

// LoadSettings reads a .env (project root + cwd; real environment wins),
// then builds the typed Settings with Python's checks and order.
func LoadSettings() (*Settings, error) {
	LoadDotenv()
	return loadSettingsFromEnv()
}

// LoadSettingsFromEnv — the same, minus .env discovery (tests use this for
// determinism).
func LoadSettingsFromEnv() (*Settings, error) {
	return loadSettingsFromEnv()
}
