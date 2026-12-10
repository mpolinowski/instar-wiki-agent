package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// codebaseTestSource is the tests/test_codebase.py SOURCE fixture, byte-identical
// (including the trailing newline) so both languages assert the same offsets and
// line spans:
//
//	 1: """Module docstring."""
//	 2: (blank)
//	 3: CONSTANT = 42
//	 4: (blank)
//	 5: (blank)
//	 6: def top_function(x):
//	 7:     if x:
//	 8:         return x + 1
//	 9:     return 0
//	10: (blank)
//	11: (blank)
//	12: class Pipeline:
//	13:     def __init__(self):
//	14:         self.items = []
//	15: (blank)
//	16:     def add(self, item):
//	17:         self.items.append(item)
//	18:         return len(self.items)
//	19: (empty — the file ends with a newline)
const codebaseTestSource = `"""Module docstring."""

CONSTANT = 42


def top_function(x):
    if x:
        return x + 1
    return 0


class Pipeline:
    def __init__(self):
        self.items = []

    def add(self, item):
        self.items.append(item)
        return len(self.items)
`

// codebaseTestEnv is one test-isolated codebase world: an asset tree holding
// object-detection/worker.py (= codebaseTestSource), a DB directory, and the
// Settings the tests mutate. Like Python's _fake_settings fixture, the tests
// pin struct fields directly — no env vars are touched.
type codebaseTestEnv struct {
	settings  *Settings
	dbDir     string
	assetsDir string
}

func newCodebaseTestEnv(t *testing.T) *codebaseTestEnv {
	t.Helper()

	root := t.TempDir()
	dbDir := filepath.Join(root, "db")
	assetsDir := filepath.Join(root, "assets")
	if err := os.MkdirAll(filepath.Join(assetsDir, "object-detection"), 0o755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "object-detection", "worker.py"), []byte(codebaseTestSource), 0o644); err != nil {
		t.Fatalf("write worker.py: %v", err)
	}

	settings := &Settings{}
	settings.Codebase.DBDir = dbDir
	settings.Codebase.AssetsDir = assetsDir
	settings.Codebase.Collection = "object_detection"

	return &codebaseTestEnv{settings: settings, dbDir: dbDir, assetsDir: assetsDir}
}

// writeCodeIndex installs a fresh flat index artifact for the env, mirroring
// the Python tests that rebuild the store per assertion (each scenario here
// writes exactly the chunk set it needs).
func writeCodeIndex(t *testing.T, env *codebaseTestEnv, chunks []codebaseChunk) {
	t.Helper()
	dir := filepath.Join(env.dbDir, env.settings.Codebase.Collection)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir db: %v", err)
	}
	data, err := json.Marshal(map[string]any{
		"format": "instar.codeindex",
		"chunks": chunks,
	})
	if err != nil {
		t.Fatalf("marshal index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "code_index.json"), data, 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
}

// ---------------------------------------------------------------------------
// get_code_context (mirrors tests/test_codebase.py stage 2)
// ---------------------------------------------------------------------------

// TestGetCodeContextReadsTheEnclosingFunction pins the span branch. Go slices
// the chunk's STORED enclosing span; Python re-runs the AST at runtime
// (_enclosing_definition). Both must produce the same bytes here: the whole
// `def top_function` block, lines 6-9 of the fixture.
func TestGetCodeContextReadsTheEnclosingFunction(t *testing.T) {
	env := newCodebaseTestEnv(t)
	worker := "object-detection/worker.py"
	workerPath := filepath.Join(env.assetsDir, "object-detection", "worker.py")

	// Sanity-check the fixture line map the stored span below depends on.
	lines := strings.Split(codebaseTestSource, "\n")
	if lines[5] != "def top_function(x):" || lines[8] != "    return 0" {
		t.Fatalf("fixture line map drifted; the 6-9 enclosing span is stale")
	}

	writeCodeIndex(t, env, []codebaseChunk{{
		Source:       strPtr(worker),
		AbsolutePath: workerPath,
		Language:     "python",
		ChunkIndex:   intPtr(3),
		StartIndex:   intPtr(strings.Index(codebaseTestSource, "return x + 1")),
		Enclosing:    &codebaseEnclosing{Kind: "FunctionDef", Name: "top_function", StartLine: 6, EndLine: 9},
		Snippet:      "def top_function(x):",
	}})

	ctx, err := getCodeContext(env.settings, worker, 3)
	if err != nil {
		t.Fatalf("expected context, got error: %v", err)
	}
	want := "# Full block (FunctionDef: top_function) in worker.py\n" +
		strings.Join(lines[5:9], "\n")
	if ctx != want {
		t.Fatalf("context mismatch:\n got: %q\nwant: %q", ctx, want)
	}
}

// TestGetCodeContextFallsBackToTheLocalAssetsTree pins the resolution order:
// a stored absolute_path pointing at another machine's tree must fall back to
// AssetsDir + source. The chunk carries the `add` method's stored span, so the
// body is the full method block — mirroring Python's assertion that
// "def add(self, item)" reaches the context (tests/test_codebase.py:172).
func TestGetCodeContextFallsBackToTheLocalAssetsTree(t *testing.T) {
	env := newCodebaseTestEnv(t)
	worker := "object-detection/worker.py"

	lines := strings.Split(codebaseTestSource, "\n")
	if lines[15] != "    def add(self, item):" || lines[17] != "        return len(self.items)" {
		t.Fatalf("fixture line map drifted; the 16-18 enclosing span is stale")
	}

	writeCodeIndex(t, env, []codebaseChunk{{
		Source:       strPtr(worker),
		AbsolutePath: "/nonexistent/other-machine/assets/worker.py", // copied db from an old machine
		Language:     "python",
		ChunkIndex:   intPtr(7),
		StartIndex:   intPtr(strings.Index(codebaseTestSource, "self.items.append(item)")),
		Enclosing:    &codebaseEnclosing{Kind: "FunctionDef", Name: "add", StartLine: 16, EndLine: 18},
		Snippet:      "def add(self, item):",
	}})

	ctx, err := getCodeContext(env.settings, worker, 7)
	if err != nil {
		t.Fatalf("expected context via assets fallback, got error: %v", err)
	}
	want := "# Full block (FunctionDef: add) in worker.py\n" +
		strings.Join(lines[15:18], "\n")
	if ctx != want {
		t.Fatalf("context mismatch:\n got: %q\nwant: %q", ctx, want)
	}
}

// TestGetCodeContextReportsAMissingSourceFile pins error shape 4: neither the
// stored absolute_path nor the assets fallback resolves, and the message names
// BOTH tried locations. Mirrors tests/test_codebase.py:191.
func TestGetCodeContextReportsAMissingSourceFile(t *testing.T) {
	env := newCodebaseTestEnv(t)
	source := "object-detection/gone.py"

	writeCodeIndex(t, env, []codebaseChunk{{
		Source:       strPtr(source),
		AbsolutePath: "/nonexistent/other-machine/assets/gone.py",
		Language:     "python",
		ChunkIndex:   intPtr(0),
		StartIndex:   intPtr(10),
		Snippet:      "",
	}})

	_, err := getCodeContext(env.settings, source, 0)
	if err == nil {
		t.Fatalf("expected CodebaseError for an unresolvable source")
	}
	want := fmt.Sprintf(
		"Source file for '%s' not found on disk (tried %s and %s). "+
			"The assets tree may have moved; re-run ingest_repository(repo) "+
			"from the mcp-server-for-code-vector-ingestion server.",
		source, "/nonexistent/other-machine/assets/gone.py", filepath.Join(env.assetsDir, source))
	if err.Error() != want {
		t.Fatalf("error shape mismatch:\n got: %s\nwant: %s", err.Error(), want)
	}
}

// TestGetCodeContextWindowFallbackForModuleLevelOffset pins the char-window
// fallback: an offset inside no definition (here: the CONSTANT line) gets a
// ±800-char window. Mirrors tests/test_codebase.py:209.
func TestGetCodeContextWindowFallbackForModuleLevelOffset(t *testing.T) {
	env := newCodebaseTestEnv(t)
	worker := "object-detection/worker.py"
	constIdx := strings.Index(codebaseTestSource, "CONSTANT = 42")
	if constIdx < 0 {
		t.Fatalf("fixture lost the CONSTANT line")
	}
	// The fixture must fit inside the window for the byte-exact pin below.
	if runeLen(codebaseTestSource) > constIdx+CodebaseWindowRadius {
		t.Fatalf("fixture grew past the char window; relax the exact pin")
	}

	writeCodeIndex(t, env, []codebaseChunk{{
		Source:       strPtr(worker),
		AbsolutePath: filepath.Join(env.assetsDir, "object-detection", "worker.py"),
		Language:     "python",
		ChunkIndex:   intPtr(1),
		StartIndex:   intPtr(constIdx),
		Enclosing:    nil, // module-level code: no def spans it
		Snippet:      "CONSTANT = 42",
	}})

	ctx, err := getCodeContext(env.settings, worker, 1)
	if err != nil {
		t.Fatalf("expected context, got error: %v", err)
	}
	// The window spans [0, constIdx+800), which clamps to the whole file.
	want := fmt.Sprintf("# Context window around offset %d in worker.py\n", constIdx) +
		codebaseTestSource
	if ctx != want {
		t.Fatalf("context mismatch:\n got: %q\nwant: %q", ctx, want)
	}
}

// TestGetCodeContextRejectsUnknownSourceChunk pins error shape 3: a chunk_index
// the index doesn't know is refused before any file resolution. Mirrors
// tests/test_codebase.py:231.
func TestGetCodeContextRejectsUnknownSourceChunk(t *testing.T) {
	env := newCodebaseTestEnv(t)
	writeCodeIndex(t, env, []codebaseChunk{}) // index with nothing to match

	_, err := getCodeContext(env.settings, "object-detection/ghost.py", 0)
	if err == nil {
		t.Fatalf("expected CodebaseError for unknown source/chunk")
	}
	want := "No chunk 0 found for 'object-detection/ghost.py'. " +
		"Run search_codebase first and pass back its source + chunk_index unchanged."
	if err.Error() != want {
		t.Fatalf("error shape mismatch:\n got: %s\nwant: %s", err.Error(), want)
	}
}

// TestGetCodeContextTreatsChunkZeroOffsetAsRealOffset pins the falsy-vs-missing
// distinction: start_index 0 is a REAL offset and must render a window header,
// not the "offset not available" module header. Mirrors
// tests/test_codebase.py:246.
func TestGetCodeContextTreatsChunkZeroOffsetAsRealOffset(t *testing.T) {
	env := newCodebaseTestEnv(t)
	worker := "object-detection/worker.py"
	if runeLen(codebaseTestSource) > CodebaseWindowRadius {
		t.Fatalf("fixture grew past one window radius; relax the exact pin")
	}

	writeCodeIndex(t, env, []codebaseChunk{{
		Source:       strPtr(worker),
		AbsolutePath: filepath.Join(env.assetsDir, "object-detection", "worker.py"),
		Language:     "python",
		ChunkIndex:   intPtr(0),
		StartIndex:   intPtr(0), // a legitimate offset, NOT "missing"
		Enclosing:    nil,       // line 1 is the module docstring: no def spans it
		Snippet:      "",
	}})

	ctx, err := getCodeContext(env.settings, worker, 0)
	if err != nil {
		t.Fatalf("expected context, got error: %v", err)
	}
	if strings.Contains(ctx, "offset not available") {
		t.Fatalf("start_index 0 must NOT trigger the offset-not-available header, got:\n%s", ctx)
	}
	want := "# Context window around offset 0 in worker.py\n" + codebaseTestSource
	if ctx != want {
		t.Fatalf("context mismatch:\n got: %q\nwant: %q", ctx, want)
	}
}

// TestGetCodeContextModuleHeaderWhenOffsetMissing pins the offset-missing
// branch: when the stored start_index is null, the header says "offset not
// available" and the body is the first 12000 chars — with NO truncation marker
// (Python early-returns before the cap). Mirrors tests/test_codebase.py:269.
func TestGetCodeContextModuleHeaderWhenOffsetMissing(t *testing.T) {
	env := newCodebaseTestEnv(t)
	worker := "object-detection/worker.py"

	writeCodeIndex(t, env, []codebaseChunk{{
		Source:       strPtr(worker),
		AbsolutePath: filepath.Join(env.assetsDir, "object-detection", "worker.py"),
		Language:     "python",
		ChunkIndex:   intPtr(2),
		StartIndex:   nil, // old ingestion lost the offset
		Enclosing:    nil,
		Snippet:      "",
	}})

	ctx, err := getCodeContext(env.settings, worker, 2)
	if err != nil {
		t.Fatalf("expected context, got error: %v", err)
	}
	if !strings.Contains(ctx, "offset not available") {
		t.Fatalf("expected the offset-not-available header, got:\n%s", ctx)
	}
	if strings.Contains(ctx, "[truncated]") {
		t.Fatalf("the offset-missing branch must NOT carry the cap marker, got:\n%s", ctx)
	}
	want := fmt.Sprintf("# First %d chars of worker.py (chunk offset not available)\n", CodeContextMaxChars) +
		codebaseTestSource
	if ctx != want {
		t.Fatalf("context mismatch:\n got: %q\nwant: %q", ctx, want)
	}
}

// ---------------------------------------------------------------------------
// search_codebase (mirrors tests/test_codebase.py stage 1 + Go-only ranking)
// ---------------------------------------------------------------------------

// TestSearchCodebaseReportsAMissingIndex pins the shape-1 gate: search with an
// unbuildable DB directory fails BEFORE any embed traffic, with the exact
// Python error string (model in SINGLE QUOTES). Mirrors
// tests/test_codebase.py:289.
func TestSearchCodebaseReportsAMissingIndex(t *testing.T) {
	settings := &Settings{}
	settings.Codebase.DBDir = filepath.Join(t.TempDir(), "no-such-db")
	settings.Codebase.Collection = "object_detection"
	settings.Codebase.EmbeddingModel = "qwen3-embedding:0.6b" // mirrors Python's _fake_settings
	settings.LLM.BaseURL = ""                                 // must never be contacted: the index gate fires first

	_, err := searchCodebase(context.Background(), settings, "what is the entry point", 3)
	if err == nil {
		t.Fatalf("expected CodebaseError for missing index")
	}
	want := "Codebase index not found at " + settings.Codebase.DBDir +
		". Build it with the mcp-server-for-code-vector-ingestion tools: " +
		"annotate_apply(repo) then ingest_repository(repo) " +
		"(needs Ollama with the model 'qwen3-embedding:0.6b')."
	if err.Error() != want {
		t.Fatalf("error shape mismatch:\n got: %s\nwant: %s", err.Error(), want)
	}
}

// TestSearchCodebaseRejectsBadLimit pins error shape 2: limit < 1 is refused
// before the index is even opened — a missing index with limit=0 still reports
// the limit problem, not the missing-index problem.
func TestSearchCodebaseRejectsBadLimit(t *testing.T) {
	settings := &Settings{}
	settings.Codebase.DBDir = filepath.Join(t.TempDir(), "does-not-matter")

	for _, bad := range []int{0, -3} {
		_, err := searchCodebase(context.Background(), settings, "query", bad)
		if err == nil {
			t.Fatalf("expected CodebaseError for limit %d", bad)
		}
		want := fmt.Sprintf("limit must be >= 1, got %d", bad)
		if err.Error() != want {
			t.Fatalf("error shape mismatch:\n got: %s\nwant: %s", err.Error(), want)
		}
	}
}

// TestSearchCodebaseRanksByCosineSimilarity pins the ranking pipeline: query
// embed → score against the stored vectors → stable descending sort → k cut.
// Go-only coverage (Python delegates ranking to Chroma). The embeddings double
// is tools_test.go's fixed-body newHTTPDouble; the query vector [1,0,0] makes
// the stored order computable by hand: a aligned (cos 1), b orthogonal (0),
// c anti-aligned (-1) — limit 2 keeps [a, b].
func TestSearchCodebaseRanksByCosineSimilarity(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "db")
	dir := filepath.Join(dbDir, "object_detection")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir db: %v", err)
	}

	chunks := []codebaseChunk{
		{Source: strPtr("object-detection/a.py"), ChunkIndex: intPtr(0), StartIndex: intPtr(0), Snippet: "chunk a"},
		{Source: strPtr("object-detection/b.py"), ChunkIndex: intPtr(1), StartIndex: intPtr(0), Snippet: "chunk b"},
		{Source: strPtr("object-detection/c.py"), ChunkIndex: intPtr(2), StartIndex: intPtr(0), Snippet: "chunk c"},
	}
	vectors := [][]float32{{1, 0, 0}, {0, 1, 0}, {-1, 0, 0}}
	raw, err := json.Marshal(map[string]any{
		"format":  "instar.codeindex",
		"chunks":  chunks,
		"vectors": vectors,
	})
	if err != nil {
		t.Fatalf("marshal index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "code_index.json"), raw, 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}

	body, err := json.Marshal(map[string]any{
		"data": []map[string]any{{"embedding": []float64{1, 0, 0}}},
	})
	if err != nil {
		t.Fatalf("marshal embeddings double: %v", err)
	}
	rec, srvURL := newHTTPDouble(t, string(body), 200)

	settings := &Settings{}
	settings.Codebase.DBDir = dbDir
	settings.Codebase.Collection = "object_detection"
	settings.Codebase.EmbeddingModel = "qwen3-embedding:0.6b"
	// EmbeddingBaseURL stays empty: embedQuery must fall back to LLM.BaseURL.
	settings.LLM.BaseURL = srvURL + "/v1"

	hits, err := searchCodebase(context.Background(), settings, "anything", 2)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}

	// The wire side: exactly one POST to <base>/embeddings.
	if rec.hits != 1 || rec.method != "POST" || rec.path != "/v1/embeddings" {
		t.Fatalf("embeddings request mismatch: hits=%d method=%s path=%s", rec.hits, rec.method, rec.path)
	}

	if len(hits) != 2 {
		t.Fatalf("expected 2 hits, got %d", len(hits))
	}
	if hits[0].Source != "object-detection/a.py" || hits[0].ChunkIndex != 0 ||
		hits[0].StartIndex == nil || *hits[0].StartIndex != 0 || hits[0].Snippet != "chunk a" {
		t.Fatalf("expected aligned chunk a first, got %+v", hits[0])
	}
	// b (orthogonal, score 0) sorts before c (anti-aligned, score -1); a before b.
	if hits[1].Source != "object-detection/b.py" || hits[1].ChunkIndex != 1 || hits[1].Snippet != "chunk b" {
		t.Fatalf("expected orthogonal chunk b second, got %+v", hits[1])
	}
}
