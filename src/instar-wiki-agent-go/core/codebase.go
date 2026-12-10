package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// codebase.go — the static-code RAG layer: a JSON search index + a matching
// assets tree on disk, exported from the Python pipeline. This file mirrors
// src/instar_wiki_agent/codebase.py (search_code + get_code_context) and the
// Rust core/codebase.rs.
//
// The Python reference reads a live Chroma collection; the Go mirror reads the
// flat JSON artifact (db/<collection>/code_index.json) that scripts/
// export_code_index.py produces. Everything downstream is identical: query
// embedding, cosine ranking, chunk rows, and the file read that turns a hit's
// offset into code.
//
// Parity notes (verified line-by-line against codebase.py):
//   - the four CodebaseError message shapes are byte-pinned below, including
//     pathlib's rendering of empty/redundant paths in the error text
//   - search rows are {source, chunk_index, start_index, snippet} in Python's
//     key order, with meta.get defaults firing only on MISSING keys (pointer
//     decode); snippets pass through VERBATIM — the stored snippet is the
//     exact whitespace-collapsed [:160] prefix the runtime would build
//     (proven: scripts/export_code_index.py _snippet is byte-identical to the
//     query-time expression)
//   - the span branch uses the STORED line span (1-based, inclusive); Go
//     slices lines[StartLine-1:EndLine] with Python slice clamping instead of
//     re-running the Python AST at query time
//   - the char-window fallback bounds are raw: source[max(0, start-800):
//     start+800]; a negative offset clamps at 0 (Python's max() does it, so
//     the pre-clamp lives at the call site, not in the slice helper)
//   - filepath.Join cleans ".." segments that pathlib keeps verbatim — a
//     divergence noted at pyJoin; nothing in the pipeline uses ".." paths

// CodebaseWindowRadius — codebase.py's WINDOW_RADIUS: the char-window
// fallback spans [start-800, start+800) around a chunk's raw offset.
const CodebaseWindowRadius = 800

// CodebaseError signals an operational failure of the codebase tools (missing
// index, missing source file, bad arguments). The agent wrappers turn it into
// a compact {"ok": false, "error": ...} envelope — agent.py catches
// CodebaseError and NOTHING else, so an embedding transport failure propagates
// raw, exactly like Python.
type CodebaseError struct {
	Msg string
}

func (e *CodebaseError) Error() string { return e.Msg }

func newCodebaseErrorf(format string, args ...any) *CodebaseError {
	return &CodebaseError{Msg: fmt.Sprintf(format, args...)}
}

// ---------------------------------------------------------------------------
// Index artifact shapes (flat, hand-editable; Rust serde shapes mirrored)
// ---------------------------------------------------------------------------

// codebaseEnclosing — the 1-based inclusive line span of the definition a
// chunk belongs to. Null for module-level chunks (2012 of 2474 in the real
// artifact; kind is only FunctionDef/ClassDef there).
type codebaseEnclosing struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// codebaseChunk — one indexed chunk. Pointer fields reproduce Python's
// meta.get semantics: defaults fire only when the key is MISSING from the
// JSON. A chunk missing source or chunk_index can never match a stage-2
// lookup (Python's Chroma $eq where-filter skips missing keys).
type codebaseChunk struct {
	Source       *string            `json:"source"`
	AbsolutePath string             `json:"absolute_path"`
	Language     string             `json:"language"`
	ChunkIndex   *int               `json:"chunk_index"`
	StartIndex   *int               `json:"start_index"`
	Enclosing    *codebaseEnclosing `json:"enclosing"`
	Snippet      string             `json:"snippet"`
}

// codebaseIndexFile — the flat export artifact (format/dim/chunks/vectors).
type codebaseIndexFile struct {
	Format  string          `json:"format"`
	Dim     *int            `json:"dim"`
	Chunks  []codebaseChunk `json:"chunks"`
	Vectors [][]float32     `json:"vectors"`
}

// codebaseRow — a search hit: {source, chunk_index, start_index, snippet} in
// Python's key order. Deliberately NOT the wiki searchHit shape — no score
// field. The Step 2 agent wrapper owns the success envelope
// (json.dumps({"ok": true, "results": hits}, ensure_ascii=False, indent=2)).
type codebaseRow struct {
	Source     string `json:"source"`
	ChunkIndex int    `json:"chunk_index"`
	StartIndex *int   `json:"start_index"`
	Snippet    string `json:"snippet"`
}

// pyPathStr renders a path the way Python's pathlib str(PurePath(p)) would:
// collapse redundant separators, strip trailing ones, empty -> ".", with the
// POSIX quirk that exactly two leading slashes survive ("//" -> "//",
// "///" -> "/"). The error shapes print these renderings, so they must match.
func pyPathStr(p string) string {
	if p == "" {
		return "."
	}
	// count leading slashes (pathlib keeps 1 as "/", exactly 2 as "//",
	// 3+ collapses to "/")
	lead := 0
	for lead < len(p) && p[lead] == '/' {
		lead++
	}
	var root string
	switch lead {
	case 0:
		root = ""
	case 1:
		root = "/"
	case 2:
		root = "//"
	default:
		root = "/"
	}
	// strip trailing slashes
	end := len(p)
	for end > 0 && p[end-1] == '/' {
		end--
	}
	if end <= lead {
		// path was all slashes (or empty before the root case)
		return root
	}
	// collapse internal runs of slashes to one
	var b strings.Builder
	b.WriteString(root)
	prevSlash := false
	for i := lead; i < end; i++ {
		if p[i] == '/' {
			if !prevSlash {
				b.WriteByte('/')
			}
			prevSlash = true
			continue
		}
		prevSlash = false
		b.WriteByte(p[i])
	}
	return b.String()
}

// pyJoin renders Path(base)/source the way pathlib would: an empty base drops
// out of the join entirely (Path("")/"worker.py" -> "worker.py"); a source
// that is absolute takes precedence (Path("/base")/"/abs.py" -> "/abs.py");
// Path("/base")/"" -> "/base".
//
// Divergence: filepath.Join cleans "a/../b" to "b" where pathlib keeps the
// segments verbatim. Nothing in the pipeline uses ".." paths, so this never
// bites; noted here so nobody "fixes" it by accident.
func pyJoin(base, source string) string {
	if base == "" {
		return source
	}
	if strings.HasPrefix(source, "/") {
		return source
	}
	return filepath.Join(base, source)
}

// ---------------------------------------------------------------------------
// Stage 1: search (embedding + cosine ranking over the JSON index)
// ---------------------------------------------------------------------------

// searchCodebase runs the two-stage lookup's first half: embed the query
// against the configured embeddings endpoint, rank the stored chunk vectors
// by cosine similarity (ties keep file order, like Python's stable sort),
// and return the top-`limit` rows. Returns the rows themselves — the agent
// wrapper (agent.go, Step 2) owns the empty-hits plain string and the
// indent=2 success envelope, mirroring agent.py's search_codebase wrapper.
//
// Order of operations mirrors codebase.py search_code: the limit gate fires
// before any index access; then the index loads (shape-1 error if missing);
// then the query embeds (Python's Chroma embeds the query even for an empty
// collection, so the embed happens before the empty check); then ranking.
func searchCodebase(ctx context.Context, settings *Settings, query string, limit int) ([]codebaseRow, error) {
	if limit < 1 {
		// shape 2 (codebase.py search_code): the argument gate fires before
		// any index access, so a missing index with limit=0 still reports
		// the limit problem, not the missing-index problem.
		return nil, newCodebaseErrorf("limit must be >= 1, got %d", limit)
	}

	idx, err := loadCodeIndex(settings)
	if err != nil {
		return nil, err
	}

	// Embed first: Python's similarity_search embeds the query text regardless
	// of collection contents, so an embeddings outage must surface even when
	// the index is empty.
	queryVec, err := embedQuery(ctx, settings, query)
	if err != nil {
		return nil, err
	}
	if len(idx.Chunks) == 0 || len(idx.Vectors) == 0 {
		return nil, nil
	}

	// cosine ranking over f32 stored vectors; ties keep chunk order (Go's
	// sort.SliceStable == Python's sorted() on a score key).
	type scored struct {
		i     int
		score float32
	}
	candidates := make([]scored, 0, len(idx.Vectors))
	for i, v := range idx.Vectors {
		if i >= len(idx.Chunks) {
			break
		}
		candidates = append(candidates, scored{i: i, score: cosine32(queryVec, v)})
	}
	sort.SliceStable(candidates, func(a, b int) bool {
		return candidates[a].score > candidates[b].score
	})

	n := limit
	if n > len(candidates) {
		n = len(candidates)
	}
	rows := make([]codebaseRow, 0, n)
	for _, c := range candidates[:n] {
		ch := idx.Chunks[c.i]
		row := codebaseRow{Snippet: ch.Snippet} // stored verbatim; never re-trim
		if ch.Source != nil {
			row.Source = *ch.Source // Python's meta.get("source", "?")
		} else {
			row.Source = "?"
		}
		if ch.ChunkIndex != nil {
			row.ChunkIndex = *ch.ChunkIndex // meta.get("chunk_index", -1)
		} else {
			row.ChunkIndex = -1
		}
		if ch.StartIndex != nil {
			row.StartIndex = ch.StartIndex // meta.get("start_index") -> null when absent
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// loadCodeIndex reads the flat JSON search index, checking the dual-path
// layout ({db}/{collection}/code_index.json first, then {db}/code_index.json)
// and producing the pinned missing-index error when neither exists.
//
// Divergence from Python (deliberate): the gate is the JSON artifact rather
// than chroma.sqlite3 — the Go mirror has no Chroma to open. The message
// shape is pinned identically either way.
func loadCodeIndex(settings *Settings) (*codebaseIndexFile, error) {
	dbDir := settings.Codebase.DBDir

	candidates := []string{
		filepath.Join(dbDir, settings.Codebase.Collection, "code_index.json"),
		filepath.Join(dbDir, "code_index.json"),
	}

	var raw []byte
	var chosen string
	for _, candidate := range candidates {
		data, err := os.ReadFile(candidate)
		if err == nil {
			raw = data
			chosen = candidate
			break
		}
	}
	if raw == nil {
		// shape 1 (codebase.py _open_store): the message pins the DB dir and
		// the embedding model — the model appears in SINGLE QUOTES because
		// Python renders it as a repr'd f-string argument; the db dir renders
		// through pathlib (empty -> ".").
		return nil, newCodebaseErrorf(
			"Codebase index not found at %s. Build it with the "+
				"mcp-server-for-code-vector-ingestion tools: annotate_apply(repo) "+
				"then ingest_repository(repo) (needs Ollama with the model '%s').",
			pyPathStr(settings.Codebase.DBDir), settings.Codebase.EmbeddingModel)
	}

	var idx codebaseIndexFile
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, newCodebaseErrorf(
			"Codebase index at %s is not valid JSON: %s", chosen, err)
	}
	return &idx, nil
}

// embedQuery issues the embeddings request for the search query. The base
// URL is resolved at USE TIME (embedding_base_url or settings.llm.base_url,
// codebase.py _embeddings): an empty Codebase.EmbeddingBaseURL falls back to
// the LLM base. The API key passes through verbatim — Python sends
// settings.llm.api_key as-is (no fallback); Ollama ignores auth either way.
func embedQuery(ctx context.Context, settings *Settings, query string) ([]float32, error) {
	base := settings.Codebase.EmbeddingBaseURL
	if base == "" {
		base = settings.LLM.BaseURL
	}
	client := NewLlmClient(base, settings.LLM.APIKey)

	vec, err := client.Embed(ctx, settings.Codebase.EmbeddingModel, query)
	if err != nil {
		// Transport/embedding failures propagate RAW out of the tool, exactly
		// like Python: agent.py catches only CodebaseError, so an embed
		// failure escapes the wrapper uncaught. Do not wrap it here.
		return nil, err
	}
	if len(vec) == 0 {
		return nil, newCodebaseErrorf("embedding endpoint returned an empty vector")
	}

	// cast to f32 before ranking: the stored vectors are f32 and the query
	// arrives f64; comparing across precisions would drift the ranking.
	f32 := make([]float32, len(vec))
	for i, v := range vec {
		f32[i] = float32(v)
	}
	return f32, nil
}

// isRegularFile reports whether path names an existing regular file (Python's
// Path.is_file(): missing, directories, and non-regular files are all false).
func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

// cosine32 computes cosine similarity between the f32 query and the f32
// stored vectors, accumulating dot/na/nb in f64 (Rust parity; f32 accumulation
// would drift on 1024-dim vectors). Returns 0.0 on any degenerate input
// (empty, length mismatch, zero denominator) — a mismatched query dimension
// scores every chunk 0.0 instead of panicking.
func cosine32(query, stored []float32) float32 {
	if len(query) != len(stored) || len(query) == 0 {
		return 0.0
	}
	var dot, na, nb float64
	for i, s := range stored {
		q := float64(query[i])
		dot += q * float64(s)
		na += q * q
		nb += float64(s) * float64(s)
	}
	denom := math.Sqrt(na) * math.Sqrt(nb)
	if denom == 0 {
		return 0.0
	}
	return float32(dot / denom)
}

// ---------------------------------------------------------------------------
// Stage 2: get_code_context (resolve a chunk back to on-disk code)
// ---------------------------------------------------------------------------

// getCodeContext resolves a source/chunk_index pair to readable code and
// returns the assembled context string. Mirrors codebase.py
// get_code_context + _resolve_hit_settings: resolve the file (stored
// absolute_path first when it is a file, then assets_dir/source, else shape
// 4), find the chunk (else shape 3), then pick a branch —
//
//   - start_index null            -> "# First 12000 chars of X (chunk offset
//     not available)" + first 12000 chars, NO truncation marker (Python
//     early-returns here; the None check comes FIRST, matching source order)
//   - stored enclosing span       -> "# Full block ({kind}: {name}) in X" +
//     the stored line span joined (Go slices the STORED span; Python re-runs
//     the AST — a deliberate divergence, the span is the same source of truth
//     the exporter used)
//   - otherwise                  -> "# Context window around offset N in X" +
//     source[max(0, N-800):N+800]
//
// The span/window branches share the body cap (text[:12000] + "\n# ...
// [truncated]"); the offset-missing branch does not.
func getCodeContext(settings *Settings, source string, chunkIndex int) (string, error) {
	idx, err := loadCodeIndex(settings)
	if err != nil {
		return "", err
	}

	// find the chunk by source + chunk_index (first match in stored order,
	// mirroring Chroma's where-filter + metas[0]). A chunk missing either
	// key never matches — Python's $eq filter skips missing keys.
	var found *codebaseChunk
	for i := range idx.Chunks {
		ch := &idx.Chunks[i]
		if ch.Source == nil || *ch.Source != source {
			continue
		}
		if ch.ChunkIndex == nil || *ch.ChunkIndex != chunkIndex {
			continue
		}
		found = ch
		break
	}
	if found == nil {
		// shape 3 (codebase.py get_code_context).
		return "", newCodebaseErrorf(
			"No chunk %d found for '%s'. Run search_codebase first and pass back its source + chunk_index unchanged.",
			chunkIndex, source)
	}

	// resolve the file: stored absolute_path first (when it is a file), then
	// assets_dir/source; neither -> shape 4.
	assetsDir := settings.Codebase.AssetsDir
	candidate := found.AbsolutePath
	if !isRegularFile(candidate) {
		candidate = pyJoin(assetsDir, source)
	}
	if !isRegularFile(candidate) {
		// shape 4 (codebase.py get_code_context): tried renders the stored
		// absolute_path through pathlib (empty -> "."); fallback renders
		// Path(assets_dir)/source (empty assets_dir drops the base entirely).
		return "", newCodebaseErrorf(
			"Source file for '%s' not found on disk (tried %s and %s). The assets tree may have moved; re-run ingest_repository(repo) from the mcp-server-for-code-vector-ingestion server.",
			source, pyPathStr(found.AbsolutePath), pyPathStr(pyJoin(assetsDir, source)))
	}

	data, err := os.ReadFile(candidate)
	if err != nil {
		// unreadable file — Python would raise OSError; surface it as a
		// CodebaseError so the wrapper produces the same compact envelope.
		return "", newCodebaseErrorf("Failed to read %s: %s", candidate, err)
	}

	// Python read_text uses universal-newline mode: \r\n and \r both become
	// \n. Normalize before splitting.
	text := normalizeNewlines(string(data))
	lines := strings.Split(text, "\n")

	// resolve the start index the way Python's _resolve_hit_settings does:
	// an int passes through, everything else (null, absent) is None.
	startIndex := -1
	if found.StartIndex != nil {
		startIndex = *found.StartIndex
	}

	if startIndex < 0 {
		// offset-missing branch (Python checks start_index is None FIRST,
		// before any span/window logic): first 12000 chars, no cap marker.
		head := runePrefix(text, CodeContextMaxChars)
		header := fmt.Sprintf("# First %d chars of %s (chunk offset not available)",
			CodeContextMaxChars, filepath.Base(candidate))
		return header + "\n" + head, nil
	}

	if found.Enclosing != nil {
		// span branch: join lines[start_line-1:end_line] with Python slice
		// clamping (the stored EndLine can exceed the file's line count if
		// the file shrank after export), header pins kind + name.
		enc := found.Enclosing
		sliced := pySliceLines(lines, enc.StartLine-1, enc.EndLine)
		body := strings.Join(sliced, "\n")
		header := fmt.Sprintf("# Full block (%s: %s) in %s",
			enc.Kind, enc.Name, filepath.Base(candidate))
		return assembleContext(header, body), nil
	}

	// window branch: raw bounds — Python's _window_around does
	// source[max(0, start-800):start+800]; the max() clamp lives HERE (a
	// negative start_index must clamp at 0, not count from the end).
	lo := startIndex - CodebaseWindowRadius
	if lo < 0 {
		lo = 0
	}
	window := pySliceChars(text, lo, startIndex+CodebaseWindowRadius)
	header := fmt.Sprintf("# Context window around offset %d in %s",
		startIndex, filepath.Base(candidate))
	return assembleContext(header, window), nil
}

// normalizeNewlines collapses \r\n and lone \r to \n (Python universal-newline
// read_text parity).
func normalizeNewlines(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

// pySliceLines mirrors Python's lines[start:end] on a []string, with slice
// clamping: negative start counts from the end, end beyond len clamps to len,
// start >= end yields empty.
func pySliceLines(lines []string, start, end int) []string {
	n := len(lines)
	if start < 0 {
		start += n
		if start < 0 {
			start = 0
		}
	}
	if start > n {
		start = n
	}
	if end < 0 {
		end += n
		if end < 0 {
			end = 0
		}
	}
	if end > n {
		end = n
	}
	if start >= end {
		return nil
	}
	return lines[start:end]
}

// pySliceChars mirrors Python's s[start:end] on a string (rune semantics),
// with the same clamping rules. NOTE: callers that replicate Python expressions
// like source[max(0, start-r):start+r] must apply the max() clamp themselves —
// this helper mirrors the SLICE, not the surrounding expression.
func pySliceChars(s string, start, end int) string {
	runes := []rune(s)
	n := len(runes)
	if start < 0 {
		start += n
		if start < 0 {
			start = 0
		}
	}
	if start > n {
		start = n
	}
	if end < 0 {
		end += n
		if end < 0 {
			end = 0
		}
	}
	if end > n {
		end = n
	}
	if start >= end {
		return ""
	}
	return string(runes[start:end])
}

// assembleContext joins header and body the way Python's f"{header}\n{body}"
// does, applying the shared body cap (text[:12000] + "\n# ... [truncated]")
// that codebase.py applies to the span and window branches. The offset-missing
// branch never reaches here — it early-returns without a cap marker.
func assembleContext(header, body string) string {
	if runeLen(body) <= CodeContextMaxChars {
		return header + "\n" + body
	}
	capped := runePrefix(body, CodeContextMaxChars)
	return header + "\n" + capped + "\n# ... [truncated]"
}

// runeLen counts runes (Python's len() on a str).
func runeLen(s string) int {
	return len([]rune(s))
}
