//! Codebase RAG (Phase 9): two-stage retrieval over the static
//! object-detection source index, ported from `src/instar_wiki_agent/codebase.py`.
//!
//! Porting rules follow `tools.rs` (§4.3):
//!
//! * Error strings are kept **identical** to the Python originals — they shape
//!   the model's next move and appear in the prompt log:
//!   - `"limit must be >= 1, got {k}"`
//!   - `"Codebase index not found at {db_dir}. Build it with \`python
//!     scripts/build_code_db.py\` (needs Ollama with the model '{model}')."`
//!   - `"No chunk {i} found for '{src}'. Run search_codebase first and pass back
//!     its source + chunk_index unchanged."`
//!   - `"Source file for '{src}' not found on disk (tried {a} and {b}). The
//!     assets tree may have moved; rebuild the index with
//!     scripts/build_code_db.py."`
//! * Text slicing counts **characters** (Python code points), never bytes.
//!
//! The index is a *read-only* artifact written by Python's
//! `scripts/export_code_index.py` (`db/object_detection/code_index.json`). There
//! is no Chroma / SQLite / HNSW / AST on the Rust side: the `enclosing`
//! function/class span is precomputed into the artifact, and stage two slices
//! that span straight out of the file on disk (falling back to a character
//! window when the span is null) — the same shape the runtime produced.
//!
//! The two stages mirror the wiki search/scrape pair:
//! * [`search_code`]      — stage 1: rank chunks by cosine similarity against
//!   the embedded query; return top-k `{source, chunk_index, start_index, snippet}`.
//! * [`get_code_context`] — stage 2: given one hit's `(source, chunk_index)`,
//!   read the full enclosing function/class (or a window) and cap it.

use std::fs;
use std::path::PathBuf;

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use thiserror::Error;

use crate::core::config::Settings;
use crate::core::llm::{LlmClient, LlmError};

/// Keep the model's context window bounded: one stage-two call could otherwise
/// dump a multi-thousand-line generated file (parity: `codebase.MAX_CONTEXT_CHARS`).
pub const MAX_CONTEXT_CHARS: usize = 12_000;
/// Character-window radius for the fallback when a chunk sits in no def/class
/// (parity: `codebase.WINDOW_RADIUS`).
pub const WINDOW_RADIUS: usize = 800;
/// The index artifact's name within `CODE_DB_DIR` (Phase 9 format).
pub const INDEX_FILENAME: &str = "code_index.json";

/// A recoverable codebase-retrieval failure, safe to hand to the agent
/// (parity: `codebase.CodebaseError`).
#[derive(Debug, Error)]
#[error("{0}")]
pub struct CodebaseError(String);

impl CodebaseError {
    fn new(msg: impl Into<String>) -> Self {
        Self(msg.into())
    }
}

impl From<LlmError> for CodebaseError {
    fn from(e: LlmError) -> Self {
        Self::new(e.to_string())
    }
}

/// A chunk's precomputed enclosing function/class span
/// (parity: the artifact's `enclosing`).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Enclosing {
    pub kind: String,
    pub name: String,
    pub start_line: usize,
    pub end_line: usize,
}

/// One annotated source chunk (parity: a row of the artifact's `chunks[]`).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Chunk {
    pub source: String,
    pub absolute_path: String,
    #[serde(default)]
    pub language: String,
    pub chunk_index: i64,
    #[serde(default)]
    pub start_index: Option<usize>,
    #[serde(default)]
    pub enclosing: Option<Enclosing>,
    #[serde(default)]
    pub snippet: String,
}

/// The static index artifact (parity: `code_index.json` top level +
/// `chunks[]` / `vectors[]`).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct IndexFile {
    #[serde(default)]
    pub format: String,
    #[serde(default)]
    pub dim: Option<usize>,
    pub chunks: Vec<Chunk>,
    pub vectors: Vec<Vec<f32>>,
}

// ────────────────────────────────────────────────────────────────────────────
// Loading
// ────────────────────────────────────────────────────────────────────────────

/// Load the index artifact from `CODE_DB_DIR`, turning a missing or malformed
/// file into an actionable build error (parity: `_open_store`).
pub fn load_index(settings: &Settings) -> Result<IndexFile, CodebaseError> {
    let db_dir = &settings.codebase.db_dir;
    let path = db_dir.join(INDEX_FILENAME);
    if !path.is_file() {
        return Err(CodebaseError::new(format!(
            "Codebase index not found at {}. Build it with `python scripts/build_code_db.py` (needs Ollama with the model '{}').",
            db_dir.display(),
            settings.codebase.embedding_model
        )));
    }
    let raw = fs::read_to_string(&path)
        .map_err(|e| CodebaseError::new(format!("Failed to read codebase index at {path:?}: {e}")))?;
    serde_json::from_str::<IndexFile>(&raw)
        .map_err(|e| CodebaseError::new(format!("Malformed codebase index at {}: {e}", path.display())))
}

/// The embedding client: `CODE_EMBEDDING_MODEL` against
/// `CODE_EMBEDDING_BASE_URL` (falling back to the chat LLM base URL when empty).
#[must_use]
fn embedding_client(settings: &Settings) -> LlmClient {
    let base = if settings.codebase.embedding_base_url.is_empty() {
        settings.llm.base_url.clone()
    } else {
        settings.codebase.embedding_base_url.clone()
    };
    LlmClient::new(base, settings.codebase.embedding_model.clone())
}

// ────────────────────────────────────────────────────────────────────────────
// Stage 1 — similarity search
// ────────────────────────────────────────────────────────────────────────────

/// Cosine similarity, or `0.0` when the vectors are incompatible (length
/// mismatch or a zero norm) so a bad query can never panic the ranker.
fn cosine(a: &[f32], b: &[f32]) -> f64 {
    if a.len() != b.len() || a.is_empty() {
        return 0.0;
    }
    let mut dot = 0.0f64;
    let mut na = 0.0f64;
    let mut nb = 0.0f64;
    for i in 0..a.len() {
        let x = a[i] as f64;
        let y = b[i] as f64;
        dot += x * y;
        na += x * x;
        nb += y * y;
    }
    let denom = na.sqrt() * nb.sqrt();
    if denom == 0.0 {
        0.0
    } else {
        dot / denom
    }
}

/// Stage one: the top-`k` chunks for `query` (parity: `codebase.search_code`).
///
/// Returns the hits as JSON objects `{source, chunk_index, start_index,
/// snippet}` (possibly empty on a zero-row index). Raises [`CodebaseError`]
/// when `k < 1`, the index is missing/malformed, or the embedding call fails.
pub async fn search_code(
    settings: &Settings,
    query: &str,
    k: i64,
) -> Result<Vec<Value>, CodebaseError> {
    if k < 1 {
        return Err(CodebaseError::new(format!("limit must be >= 1, got {k}")));
    }
    let index = load_index(settings)?;
    let qv = embedding_client(settings).embed(query).await?;

    let mut scored: Vec<(f64, usize)> = index
        .chunks
        .iter()
        .enumerate()
        .filter_map(|(i, _chunk)| index.vectors.get(i).map(|v| (cosine(&qv, v), i)))
        .collect();
    scored.sort_by(|a, b| b.0.partial_cmp(&a.0).unwrap_or(std::cmp::Ordering::Equal));

    let take = (k as usize).min(scored.len());
    Ok(scored
        .iter()
        .take(take)
        .map(|(_, i)| {
            let c = &index.chunks[*i];
            json!({
                "source": c.source,
                "chunk_index": c.chunk_index,
                "start_index": c.start_index,
                "snippet": c.snippet,
            })
        })
        .collect())
}

// ────────────────────────────────────────────────────────────────────────────
// Stage 2 — full context fetch
// ────────────────────────────────────────────────────────────────────────────

fn find_chunk<'a>(index: &'a IndexFile, source: &str, chunk_index: i64) -> Option<&'a Chunk> {
    index.chunks.iter().find(|c| c.source == source && c.chunk_index == chunk_index)
}

/// Resolve the file to read for one hit (parity: `_resolve_hit_settings`): the
/// stored `absolute_path` first, then `CODE_ASSETS_DIR / source` — so a db copied
/// from another machine still reads the local annotated copy.
fn resolve_file(settings: &Settings, chunk: &Chunk) -> Result<PathBuf, CodebaseError> {
    let stored = PathBuf::from(&chunk.absolute_path);
    if stored.is_file() {
        return Ok(stored);
    }
    let fallback = settings.codebase.assets_dir.join(&chunk.source);
    if fallback.is_file() {
        return Ok(fallback);
    }
    Err(CodebaseError::new(format!(
        "Source file for '{}' not found on disk (tried {} and {}). The assets tree may have moved; rebuild the index with scripts/build_code_db.py.",
        chunk.source,
        stored.display(),
        fallback.display()
    )))
}

/// Stage two: the full source block behind one hit (parity:
/// `codebase.get_code_context`).
///
/// Prefers the chunk's precomputed enclosing function/class (sliced from the
/// file on disk); falls back to a ±`WINDOW_RADIUS` character window; caps the
/// body at `MAX_CONTEXT_CHARS`.
pub fn get_code_context(
    settings: &Settings,
    source: &str,
    chunk_index: i64,
) -> Result<String, CodebaseError> {
    let index = load_index(settings)?;
    let chunk = find_chunk(&index, source, chunk_index).ok_or_else(|| {
        CodebaseError::new(format!(
            "No chunk {chunk_index} found for '{source}'. Run search_codebase first and pass back its source + chunk_index unchanged."
        ))
    })?;
    let path = resolve_file(settings, chunk)?;
    let text = fs::read_to_string(&path)
        .map_err(|e| CodebaseError::new(format!("Failed to read {}: {e}", path.display())))?;
    let name = path
        .file_name()
        .map(|f| f.to_string_lossy().into_owned())
        .unwrap_or_else(|| source.to_owned());

    // Character (code point) slices, matching Python's `str` indexing.
    let chars: Vec<char> = text.chars().collect();
    let len = chars.len();

    let (header, body) = match (chunk.start_index, &chunk.enclosing) {
        // Offset lost (old index): the module header usually states purpose.
        (None, _) => {
            let body: String = chars.iter().take(MAX_CONTEXT_CHARS).collect();
            (
                format!("# First {MAX_CONTEXT_CHARS} chars of {name} (chunk offset not available)"),
                body,
            )
        }
        // Precomputed span (parity: `_enclosing_definition`), sliced verbatim.
        (Some(_), Some(enc)) => {
            let lines: Vec<&str> = text.split('\n').collect();
            let from = enc.start_line.saturating_sub(1).min(lines.len());
            let to = enc.end_line.min(lines.len());
            let body = if from < to {
                lines[from..to].join("\n")
            } else {
                String::new()
            };
            (format!("# Full block ({}: {}) in {name}", enc.kind, enc.name), body)
        }
        // No span for this offset (module-level value): character window.
        (Some(start), None) => {
            // Python: `source[max(0, start-R) : start+R]`, clamped to length.
            let from = start.saturating_sub(WINDOW_RADIUS).min(len);
            let to = (start + WINDOW_RADIUS).min(len);
            let body: String = chars[from..to].iter().collect();
            (format!("# Context window around offset {start} in {name}"), body)
        }
    };

    let body = if body.chars().count() > MAX_CONTEXT_CHARS {
        // `body.chars().take(n)` is the exact Rust twin of Python's `text[:n]`.
        let cut: String = body.chars().take(MAX_CONTEXT_CHARS).collect();
        format!("{cut}\n# ... [truncated]")
    } else {
        body
    };

    Ok(format!("{header}\n{body}"))
}

// ────────────────────────────────────────────────────────────────────────────
#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::path::Path;
    use wiremock::matchers::{body_json, method, path};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    /// The Python suite's `SOURCE` fixture, verbatim (same module docstring,
    /// constant, `top_function`, and `Pipeline.add` method).
    const SOURCE: &str = r#""""Module docstring."""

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
"#;

    fn test_settings(db_dir: &Path, assets_dir: &Path) -> Settings {
        let mut s = Settings::testing();
        s.codebase.db_dir = db_dir.to_path_buf();
        s.codebase.assets_dir = assets_dir.to_path_buf();
        s.codebase.embedding_base_url = String::new();
        s
    }

    /// A tiny hand-built index (4-dim vectors) whose `enclosing` + `start_index`
    /// mirror real artifacts, so tests exercise the same code paths.
    fn write_index(tmp: &Path, chunks: Vec<Chunk>, vectors: Vec<Vec<f32>>) -> PathBuf {
        let db_dir = tmp.join("db");
        std::fs::create_dir_all(&db_dir).unwrap();
        let index = IndexFile { format: "instar.codeindex".into(), dim: Some(4), chunks, vectors };
        let path = db_dir.join(INDEX_FILENAME);
        std::fs::write(&path, serde_json::to_string(&index).unwrap()).unwrap();
        path
    }

    fn assets_file(tmp: &Path) -> PathBuf {
        let assets = tmp.join("assets");
        std::fs::create_dir_all(&assets).unwrap();
        let worker = assets.join("worker.py");
        std::fs::write(&worker, SOURCE).unwrap();
        worker
    }

    // ── no-crash matrix ────────────────────────────────────────────────────

    #[tokio::test]
    async fn limit_below_one_is_a_readable_error_not_a_panic() {
        let tmp = std::env::temp_dir().join("cb_limit");
        let _ = std::fs::remove_dir_all(&tmp);
        std::fs::create_dir_all(&tmp).unwrap();
        let s = test_settings(&tmp.join("db"), &tmp.join("assets"));
        let err = search_code(&s, "anything", 0).await.expect_err("k=0 must reject").to_string();
        assert_eq!(err, "limit must be >= 1, got 0");
    }

    #[tokio::test]
    async fn missing_index_reports_build_script() {
        let tmp = std::env::temp_dir().join("cb_missing");
        let _ = std::fs::remove_dir_all(&tmp);
        let s = test_settings(&tmp.join("does-not-exist"), &tmp.join("assets"));
        let err = search_code(&s, "anything", 3).await.expect_err("no index").to_string();
        assert!(err.contains("build_code_db.py"), "got: {err}");
        assert!(err.contains("Codebase index not found"), "got: {err}");
    }

    #[test]
    fn missing_chunk_reports_research_hint() {
        let tmp = std::env::temp_dir().join("cb_nochunk");
        let _ = std::fs::remove_dir_all(&tmp);
        let worker = assets_file(&tmp);
        write_index(
            &tmp,
            vec![
                Chunk {
                    source: "worker.py".into(),
                    absolute_path: worker.to_string_lossy().into_owned(),
                    language: "python".into(),
                    chunk_index: 3,
                    start_index: Some(10),
                    enclosing: Some(Enclosing { kind: "FunctionDef".into(), name: "top_function".into(), start_line: 6, end_line: 9 }),
                    snippet: "def top_function...".into(),
                }
            ],
            vec![vec![1.0, 0.0, 0.0, 0.0]],
        );
        let s = test_settings(&tmp.join("db"), &tmp.join("assets"));
        let err = get_code_context(&s, "worker.py", 99).expect_err("no chunk 99").to_string();
        assert!(err.contains("Run search_codebase"), "got: {err}");
        assert!(err.contains("worker.py"), "got: {err}");
    }

    #[test]
    fn missing_source_file_names_both_tried_paths() {
        let tmp = std::env::temp_dir().join("cb_nofile");
        let _ = std::fs::remove_dir_all(&tmp);
        assets_file(&tmp);
        write_index(
            &tmp,
            vec![
                Chunk {
                    source: "object-detection/gone.py".into(),
                    absolute_path: "/nonexistent/other-machine/gone.py".into(),
                    language: "python".into(),
                    chunk_index: 0,
                    start_index: Some(10),
                    enclosing: None,
                    snippet: "x".into(),
                }
            ],
            vec![vec![0.0; 4]],
        );
        let s = test_settings(&tmp.join("db"), &tmp.join("assets"));
        let err = get_code_context(&s, "object-detection/gone.py", 0).expect_err("no file").to_string();
        assert!(err.contains("gone.py"), "got: {err}");
        assert!(err.contains("tried"), "got: {err}");
        assert!(err.contains("rebuild the index"), "got: {err}");
    }

    #[tokio::test]
    async fn embedding_endpoint_down_is_a_readable_error_not_a_panic() {
        // Point the client at a closed port (parity: the 127.0.0.1:9 pattern).
        let tmp = std::env::temp_dir().join("cb_embeddown");
        let _ = std::fs::remove_dir_all(&tmp);
        let s = test_settings(&tmp.join("db"), &tmp.join("assets"));
        let mut s = s;
        s.codebase.db_dir = std::path::PathBuf::from("/definitely/not/here");
        // A *present* index so the failure is the embedding call, not the index.
        write_index(&tmp, vec![
            Chunk { source: "w.py".into(), absolute_path: "/x/w.py".into(), language: "python".into(), chunk_index: 0, start_index: Some(0), enclosing: None, snippet: "s".into() }
        ], vec![vec![1.0, 0.0, 0.0, 0.0]]);
        s.codebase.db_dir = tmp.join("db");
        s.llm.base_url = "http://127.0.0.1:9/v1".into();
        s.codebase.embedding_base_url = String::new();

        let err = search_code(&s, "how are jobs queued", 3).await.expect_err("embed failed").to_string();
        // The transport error must surface (Ollama-unreachable shape), not panic.
        assert!(!err.is_empty(), "expected a non-empty error");
    }

    // ── stage two: span / window / offset behaviour ────────────────────────

    #[test]
    fn span_reads_the_enclosing_function() {
        let tmp = std::env::temp_dir().join("cb_span");
        let _ = std::fs::remove_dir_all(&tmp);
        let worker = assets_file(&tmp);
        write_index(
            &tmp,
            vec![
                Chunk {
                    source: "worker.py".into(),
                    absolute_path: worker.to_string_lossy().into_owned(),
                    language: "python".into(),
                    chunk_index: 3,
                    start_index: Some(SOURCE.find("return x + 1").unwrap()),
                    enclosing: Some(Enclosing { kind: "FunctionDef".into(), name: "top_function".into(), start_line: 6, end_line: 9 }),
                    snippet: "def top_function...".into(),
                }
            ],
            vec![vec![1.0, 0.0, 0.0, 0.0]],
        );
        let s = test_settings(&tmp.join("db"), &tmp.join("assets"));
        let ctx = get_code_context(&s, "worker.py", 3).expect("ok");
        assert!(ctx.contains("def top_function(x):"), "got: {ctx}");
        assert!(ctx.contains("FunctionDef: top_function"), "got: {ctx}");
        assert!(ctx.contains("# Full block"), "got: {ctx}");
    }

    #[test]
    fn window_fallback_for_module_level_offset() {
        let tmp = std::env::temp_dir().join("cb_window");
        let _ = std::fs::remove_dir_all(&tmp);
        let worker = assets_file(&tmp);
        let offset = SOURCE.find("CONSTANT = 42").unwrap();
        write_index(
            &tmp,
            vec![
                Chunk {
                    source: "worker.py".into(),
                    absolute_path: worker.to_string_lossy().into_owned(),
                    language: "python".into(),
                    chunk_index: 1,
                    start_index: Some(offset),
                    enclosing: None, // module-level: no span
                    snippet: "CONSTANT = 42".into(),
                }
            ],
            vec![vec![0.0, 1.0, 0.0, 0.0]],
        );
        let s = test_settings(&tmp.join("db"), &tmp.join("assets"));
        let ctx = get_code_context(&s, "worker.py", 1).expect("ok");
        assert!(ctx.contains("CONSTANT = 42"), "got: {ctx}");
        assert!(ctx.contains("# Context window"), "got: {ctx}");
    }

    #[test]
    fn offset_zero_is_a_real_offset_not_missing() {
        let tmp = std::env::temp_dir().join("cb_offset0");
        let _ = std::fs::remove_dir_all(&tmp);
        let worker = assets_file(&tmp);
        write_index(
            &tmp,
            vec![
                Chunk {
                    source: "worker.py".into(),
                    absolute_path: worker.to_string_lossy().into_owned(),
                    language: "python".into(),
                    chunk_index: 0,
                    start_index: Some(0),
                    enclosing: None,
                    snippet: "docstring".into(),
                }
            ],
            vec![vec![0.0, 0.0, 1.0, 0.0]],
        );
        let s = test_settings(&tmp.join("db"), &tmp.join("assets"));
        let ctx = get_code_context(&s, "worker.py", 0).expect("ok");
        assert!(!ctx.contains("offset not available"), "got: {ctx}");
        assert!(ctx.contains("# Context window"), "got: {ctx}");
        assert!(ctx.contains("Module docstring"), "got: {ctx}");
    }

    #[test]
    fn missing_offset_reports_module_header() {
        let tmp = std::env::temp_dir().join("cb_nooffset");
        let _ = std::fs::remove_dir_all(&tmp);
        let worker = assets_file(&tmp);
        write_index(
            &tmp,
            vec![
                Chunk {
                    source: "worker.py".into(),
                    absolute_path: worker.to_string_lossy().into_owned(),
                    language: "python".into(),
                    chunk_index: 2,
                    start_index: None,
                    enclosing: None,
                    snippet: "x".into(),
                }
            ],
            vec![vec![0.0, 0.0, 0.0, 1.0]],
        );
        let s = test_settings(&tmp.join("db"), &tmp.join("assets"));
        let ctx = get_code_context(&s, "worker.py", 2).expect("ok");
        assert!(ctx.contains("offset not available"), "got: {ctx}");
        assert!(ctx.contains("Module docstring"), "got: {ctx}");
    }

    // ── stage one: ranking (wiremock-embedded query) ───────────────────────

    #[tokio::test]
    async fn search_ranks_by_cosine_and_shapes_hits() {
        let tmp = std::env::temp_dir().join("cb_rank");
        let _ = std::env::temp_dir().join("cb_rank").to_path_buf();
        let tmp = tmp.join("run");
        let server = MockServer::start().await;
        let query = "how are jobs queued";
        // Query vector is axis-0 → chunk0 (axis-0) should top the ranking.
        Mock::given(method("POST"))
            .and(path("/v1/embeddings"))
            .and(body_json(json!({ "model": "qwen3-embedding:0.6b", "input": query })))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "object": "list",
                "data": [{"object": "embedding", "index": 0, "embedding": [1.0, 0.0, 0.0, 0.0]}]
            })))
            .expect(1)
            .mount(&server)
            .await;

        let worker = Path::new(&tmp).join("assets/worker.py");
        std::fs::create_dir_all(worker.parent().unwrap()).unwrap();
        std::fs::write(&worker, SOURCE).unwrap();
        let worker = worker.to_string_lossy().into_owned();

        write_index(
            &tmp,
            vec![
                Chunk { source: "worker.py".into(), absolute_path: worker.clone(), language: "python".into(), chunk_index: 0, start_index: Some(10), enclosing: None, snippet: "hit-0".into() },
                Chunk { source: "worker.py".into(), absolute_path: worker.clone(), language: "python".into(), chunk_index: 1, start_index: Some(40), enclosing: None, snippet: "hit-1 (orthogonal)".into() },
                Chunk { source: "worker.py".into(), absolute_path: worker.clone(), language: "python".into(), chunk_index: 2, start_index: Some(70), enclosing: None, snippet: "hit-2 (half-aligned)".into() },
            ],
            vec![vec![1.0, 0.0, 0.0, 0.0], vec![0.0, 1.0, 0.0, 0.0], vec![1.0, 1.0, 0.0, 0.0]],
        );

        let mut s = test_settings(&tmp.join("db"), &tmp.join("assets"));
        s.llm.base_url = format!("http://{}/v1", server.address());
        s.codebase.embedding_base_url = String::new();

        let hits = search_code(&s, query, 2).await.expect("search ok");
        // top-1 must be the fully-aligned chunk0; chunk2 (half-aligned) is #2.
        let ordered: Vec<i64> = hits.iter().filter_map(|h| h.get("chunk_index").and_then(Value::as_i64)).collect();
        assert_eq!(ordered, vec![0, 2], "got: {hits:?}");
        // Hit shape parity: source / chunk_index / start_index / snippet.
        assert_eq!(hits[0]["snippet"], "hit-0");
        assert_eq!(hits[0]["start_index"], 10);
        assert!(hits[0].get("source").is_some());
    }
}
