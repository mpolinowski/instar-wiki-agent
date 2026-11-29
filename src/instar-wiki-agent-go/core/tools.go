package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The two wiki tools. Parity rule (go_migration.md §4.4): the tool
// docstrings/descriptions the model sees stay word-for-word with the Python
// app's — the schemas below are the EXACT wire shape the Python runtime
// sends to Ollama (verified with langchain_core's convert_to_openai_tool;
// schema_test.go pins the marshalled JSON, parity_test.go re-derives it
// from the Python package and fails on any drift).
//
// The tool OUTPUTS (the strings the model reads on the next call) follow
// the same rule: exact Python message strings and the same json.dumps
// layout (see dumpsLikePython).

// SearchTool is the language-bound wiki search tool (parity with
// make_search_tool): the endpoints are baked in at construction and never
// part of the model-visible argument schema — only query + limit (§4.4).
type SearchTool struct {
	APIBase  string
	WikiBase string
	HTTP     *http.Client // nil ⇒ http.DefaultClient; tests double the wire
}

// NewSearchTool binds one language pair's endpoints into the tool.
func NewSearchTool(apiBase, wikiBase string) SearchTool {
	return SearchTool{APIBase: apiBase, WikiBase: wikiBase, HTTP: http.DefaultClient}
}

// Schema is the model-visible tool schema, byte-exact with the Python
// tool's (name + verbatim docstring, query/limit only).
func (SearchTool) Schema() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "search_instar_wiki",
			"description": "Search the INSTAR camera wiki via the official Elasticsearch API.\n\n" +
				"Takes a natural-language or keyword query and returns the top matching\n" +
				"pages, each with: title, relevance score, a short description and the\n" +
				"full page URL. Use the scrape_wiki_page tool on a URL if you need\n" +
				"more detail than the description provides.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type": "string",
					},
					"limit": map[string]any{
						"type":    "integer",
						"default": 5,
					},
				},
				"required": []string{"query"},
			},
		},
	}
}

// Run executes one search call with the decoded JSON arguments. Parity
// with make_search_tool's body: `?q=` on the api base, hits[:limit], the
// four-field hit mapping, `json.dumps(results, ensure_ascii=False,
// indent=2)` output, and the model-visible error strings
// ("No wiki pages found for: …" / "Search failed: …") — all returned as
// the tool's NORMAL return (Python catches its own exceptions in there;
// only truly unexpected failures surface as a Go error).
func (s SearchTool) Run(args map[string]any) (string, error) {
	query, _ := args["query"].(string)
	limit := 5
	switch v := args["limit"].(type) {
	case float64: // the JSON wire path (decodeToolArgs) always yields float64
		limit = int(v)
	case int: // defensive: in-Go callers may build arg maps with int literals
		limit = v
	}
	if limit < 0 {
		// Python (pydantic) would reject a negative limit; Go clamps to zero
		// instead of panicking in the hits[:limit] slice below.
		limit = 0
	}
	body, err := httpFetch(s.HTTP, s.APIBase+"?q="+url.QueryEscape(query))
	if err != nil {
		return "Search failed: " + err.Error(), nil
	}
	var resp struct {
		Hits *struct {
			Hits []map[string]json.RawMessage `json:"hits"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "Search failed: " + err.Error(), nil
	}
	if resp.Hits == nil || resp.Hits.Hits == nil {
		// Parity: data["hits"]["hits"] raises KeyError('hits') → the
		// except branch formats str(KeyError) = 'hits' (single quotes).
		return "Search failed: 'hits'", nil
	}
	hits := resp.Hits.Hits
	if limit < len(hits) {
		hits = hits[:limit]
	}
	if len(hits) == 0 {
		return "No wiki pages found for: " + query, nil
	}
	results := make([]searchHit, 0, len(hits))
	for _, hit := range hits {
		src := map[string]json.RawMessage{}
		if raw, ok := hit["_source"]; ok {
			_ = json.Unmarshal(raw, &src)
		}
		h := searchHit{}
		// title passes through as-is (string | null | … — Python does no
		// type cast); missing ⇒ the explicit null of source.get("title").
		if t, ok := src["title"]; ok {
			h.Title = t
		} else {
			h.Title = json.RawMessage("null")
		}
		score := 0.0
		if rawScore, ok := hit["_score"]; ok {
			var f float64
			if err := json.Unmarshal(rawScore, &f); err == nil {
				score = f
			}
		}
		h.Score = pyFloatJSON(math.Round(score*1000) / 1000) // round(x, 3)
		if d, ok := src["description"]; ok {
			var ds string
			if err := json.Unmarshal(d, &ds); err == nil {
				h.Description = runePrefix(ds, DescriptionMaxChars)
			}
		}
		if sub, ok := src["sublink1"]; ok {
			var sublink string
			if err := json.Unmarshal(sub, &sublink); err == nil && sublink != "" {
				full := s.WikiBase + sublink // sublink1 already starts with "/"
				h.URL = &full
			}
		}
		results = append(results, h)
	}
	out, err := dumpsLikePython(results)
	if err != nil {
		return "Search failed: " + err.Error(), nil
	}
	return out, nil
}

// searchHit is one mapped hit. Field ORDER is part of the contract:
// Python dicts serialize in insertion order (title, score, description,
// url), so a struct — not a map — is required for byte parity. score is a
// json.Number because Python's json.dumps prints integral floats as "3.0"
// while Go's default float marshaling would print "3".
type searchHit struct {
	Title       json.RawMessage `json:"title"`
	Score       json.Number     `json:"score"`
	Description string          `json:"description"`
	URL         *string         `json:"url"`
}

// ---------------------------------------------------------------------------
// shared helpers (parity primitives — byte behavior is the contract)
// ---------------------------------------------------------------------------

// dumpsLikePython renders JSON the way Python's
// json.dumps(v, ensure_ascii=False, indent=2) does: two-space indent,
// non-ASCII unescaped, NO trailing newline. (Go's Encoder appends "\n";
// it is cut here since we emit an object, never a bare trailing-newline
// string.)
func dumpsLikePython(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

// httpFetch is the port of _http_get: UA header, 20 s timeout, and the
// urllib HTTPError text ("HTTP Error 500: Internal Server Error") on
// non-2xx, plus Python's .decode("utf-8", errors="replace").
func httpFetch(client *http.Client, target string) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(context.Background(), HTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP Error %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return utf8Replace(raw), nil
}

// utf8Replace mirrors Python's .decode("utf-8", errors="replace").
func utf8Replace(b []byte) []byte {
	if utf8.Valid(b) {
		return b
	}
	var sb strings.Builder
	sb.Grow(len(b))
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size == 1 {
			sb.WriteRune(utf8.RuneError)
			i++
			continue
		}
		sb.WriteRune(r)
		i += size
	}
	return []byte(sb.String())
}

// runePrefix truncates to n CODE POINTS — Python's text[:700]. A byte
// slice would corrupt multi-byte characters mid-string (and the model
// reads this text).
func runePrefix(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// collapseWhitespace is the exact port of re.sub(r"\s{2,}", " ", …): runs
// of TWO OR MORE whitespace chars become one space; a single whitespace
// char passes through UNCHANGED (a lone \t stays \t — Python semantics).
// (Parts are already stripped upstream, so no run can sit at the very end.)
func collapseWhitespace(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	run := 0
	var runChar rune // first rune of the current whitespace run
	for _, r := range s {
		if isSpaceLike(r) {
			if run == 0 {
				runChar = r
			}
			run++
			continue
		}
		if run == 1 {
			sb.WriteRune(runChar) // single char: untouched
		} else if run > 1 {
			sb.WriteRune(' ')
		}
		sb.WriteRune(r)
		run = 0
	}
	if run == 1 {
		sb.WriteRune(runChar)
	} else if run > 1 {
		sb.WriteRune(' ')
	}
	return sb.String()
}

func isSpaceLike(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return r >= 0x85 && (r == 0x85 || r == 0xa0 || r == 0x1680 ||
		(r >= 0x2000 && r <= 0x200a) || r == 0x2028 || r == 0x2029 ||
		r == 0x202f || r == 0x205f || r == 0x3000)
}

// pyFloatJSON formats a float the way Python's json.dumps(round(x, 3))
// prints it: minimal precision, but integral values keep their ".0"
// (Python: 3.0 → "3.0"; Go's default: "3" — a byte difference in the
// text the model reads).
func pyFloatJSON(v float64) json.Number {
	if v == math.Trunc(v) {
		return json.Number(fmt.Sprintf("%.1f", v))
	}
	return json.Number(strconv.FormatFloat(v, 'f', -1, 64))
}

// ScrapeTool is the static scrape tool (parity with scrape_wiki_page).
// AllowedHosts mirrors settings.wiki.scrape_hosts (derived from the two
// wiki base hostnames); it is injectable so tests can run against an
// in-process server. The refusal message is the exact Python string
// regardless of which hosts are allowed — it is model-visible contract
// text, not a config echo.
type ScrapeTool struct {
	AllowedHosts []string
	HTTP         *http.Client // nil ⇒ http.DefaultClient
}

// NewScrapeTool builds the production tool (allowlist derived from the
// configured wiki bases — parity with settings.wiki.scrape_hosts).
func NewScrapeTool() ScrapeTool {
	hosts := map[string]bool{}
	for _, base := range []string{WikiBaseEN, WikiBaseDE} {
		if u, err := url.Parse(base); err == nil && u.Hostname() != "" {
			hosts[u.Hostname()] = true
		}
	}
	allowed := make([]string, 0, len(hosts))
	for h := range hosts {
		allowed = append(allowed, h)
	}
	return ScrapeTool{AllowedHosts: allowed, HTTP: http.DefaultClient}
}

// scrapeRefusalMessage — verbatim Python return string (§4.4).
const scrapeRefusalMessage = "Refused: this tool only allows scraping pages from https://wiki.instar.com/"

// Run fetches a whitelisted wiki page and extracts visible text (skip-tag
// set, whitespace fold, 5000-CODE-POINT truncation — the exact parity
// sequence of scrape_wiki_page: allowlist → fetch → extract → join →
// collapse → slice → suffix).
func (s ScrapeTool) Run(args map[string]any) (string, error) {
	uRaw, _ := args["url"].(string)
	if !scrapeTargetAllowed(s.AllowedHosts, uRaw) {
		return scrapeRefusalMessage, nil
	}
	body, err := httpFetch(s.HTTP, uRaw)
	if err != nil {
		return "Scrape failed: " + err.Error(), nil
	}
	text := collapseWhitespace(strings.Join(ExtractVisibleText(string(body)), " "))
	if r := []rune(text); len(r) > ScrapeMaxChars {
		return string(r[:ScrapeMaxChars]) + ScrapeTruncationSuffix, nil
	}
	return text, nil
}

// scrapeTargetAllowed is the port of _is_allowed_scrape_target: HTTPS only,
// hostname in the allowlist, port absent or 443, no userinfo.
func scrapeTargetAllowed(hosts []string, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "https" {
		return false
	}
	inAllowlist := false
	for _, h := range hosts {
		if h == u.Hostname() {
			inAllowlist = true
			break
		}
	}
	if !inAllowlist {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	return u.User == nil
}

// --- compact dumps: json.dumps(payload, ensure_ascii=...) for tool outputs ---
//
// The camera tool returns the EXACT bytes Python's json.dumps emits, and
// key ORDER is part of that contract (Python dicts are insertion-ordered,
// Go maps are not). jsonObject is the ordered object; dumpsCompact is the
// serializer. Never use encoding/json's map marshalling here — it both
// reorders keys and escapes non-ASCII via \uXXXX even in ensure_ascii=False
// mode, and it does not escape 0x7f at all.
//
// Escape rules, pinned against the live C-accelerated json module
// (python 3.13, this repo's .venv, 2026-11):
//   - always: \" \\ \b \f \n \r \t, other C0 control chars as \u00XX,
//     lowercase hex
//   - ensure_ascii=True  (default): 0x7f escaped as \u007f, all other
//     non-ASCII as \uXXXX (astral plane as surrogate pairs)
//   - ensure_ascii=False: 0x7f and all non-ASCII written raw
//   - separators ", " and ": " (json.dumps defaults, not the compact ones)
//   - true / false / null literals

// jsonField is one ordered key/value pair of a Python dict.
type jsonField struct {
	key string
	val any
}

// jsonObject preserves insertion order.
type jsonObject []jsonField

// dumpsCompact serializes a camera-tool payload exactly like
// json.dumps(value, ensure_ascii=ascii) with the default separators.
func dumpsCompact(v any, ascii bool) string {
	var b strings.Builder
	writeJSONValue(&b, v, ascii)
	return b.String()
}

func writeJSONValue(b *strings.Builder, v any, ascii bool) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writeJSONString(b, t, ascii)
	case int:
		b.WriteString(strconv.Itoa(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case float64:
		writePyFloat(b, t)
	case jsonObject:
		b.WriteByte('{')
		for i, f := range t {
			if i > 0 {
				b.WriteString(", ")
			}
			writeJSONString(b, f.key, ascii)
			b.WriteString(": ")
			writeJSONValue(b, f.val, ascii)
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteString(", ")
			}
			writeJSONValue(b, e, ascii)
		}
		b.WriteByte(']')
	case []jsonObject:
		// ExecutePlan's "results" field is this concrete type (camera.go);
		// Python's json.dumps renders the list of dicts — an unhandled type
		// here would silently serialize as "null" in the ground-truth message.
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteString(", ")
			}
			writeJSONValue(b, e, ascii)
		}
		b.WriteByte(']')
	case json.RawMessage:
		// Pre-serialized JSON spliced verbatim: a plan's "changes" bytes
		// (changesJSON) — identical bytes in the success payload, the
		// parked plan, and the approval event.
		b.Write(t)
	default:
		// Unreachable for the known payload shapes; stay deterministic
		// rather than panic deep inside a tool call.
		b.WriteString("null")
	}
}

// writePyFloat mirrors Python's repr() (the format json.dumps delegates to
// for floats): 1.0 renders "1.0", 1e+20 renders "1e+20".
func writePyFloat(b *strings.Builder, f float64) {
	if f == math.Trunc(f) && math.Abs(f) < 1e16 && !math.IsInf(f, 0) && !math.IsNaN(f) {
		b.WriteString(strconv.FormatFloat(f, 'f', -1, 64) + ".0")
		return
	}
	b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
}

func writeJSONString(b *strings.Builder, s string, ascii bool) {
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == 0x08:
			b.WriteString(`\b`)
		case r == 0x0c:
			b.WriteString(`\f`)
		case r == 0x0a:
			b.WriteString(`\n`)
		case r == 0x0d:
			b.WriteString(`\r`)
		case r == 0x09:
			b.WriteString(`\t`)
		case r < 0x20: // remaining C0 control: \u00XX, lowercase hex
			b.WriteString(fmt.Sprintf(`\u%04x`, r))
		case r < 0x7f:
			b.WriteRune(r)
		case r == 0x7f:
			if ascii {
				b.WriteString(`\u007f`)
			} else {
				b.WriteRune(r) // json.dumps keeps DEL raw in this mode
			}
		case ascii:
			if r <= 0xffff {
				b.WriteString(fmt.Sprintf(`\u%04x`, r))
			} else {
				// Astral plane: UTF-16 surrogate pair, both \uXXXX lowercase.
				v := r - 0x10000
				hi := 0xd800 + (v>>10)&0x3ff
				lo := 0xdc00 + v&0x3ff
				b.WriteString(fmt.Sprintf(`\u%04x\u%04x`, hi, lo))
			}
		default: // ensure_ascii=False, non-ASCII: raw
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}

// Schema is the model-visible tool schema, byte-exact with the Python
// tool's (verbatim docstring, url only).
func (ScrapeTool) Schema() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "scrape_wiki_page",
			"description": "Fetch a wiki page and extract its readable text.\n\n" +
				"Only use URLs that search_instar_wiki returned. Returns the page text\n" +
				"with HTML stripped out (truncated if the page is very long).",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url": map[string]any{
						"type": "string",
					},
				},
				"required": []string{"url"},
			},
		},
	}
}
