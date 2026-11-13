"""Codebase RAG layer: two-stage retrieval over the local object-detection index.

This mirrors the wiki search/scrape pattern:

* ``search_code(settings, query, k)`` — stage 1: vector similarity search over
  the chunked, human-annotated source code stored in the local Chroma
  collection (``db``). Cheap and semantic.
* ``get_code_context(settings, source, chunk_index)`` — stage 2: the "slow
  but complete" half of the pair. Takes ONE hit's ``source`` + ``chunk_index``,
  resolves the file on disk, and returns the FULL enclosing function/class
  (or a character window fallback) around the matched offset — so the agent
  gets the complete implementation instead of a ~1000-char slice.

The index is created by the ``mcp-server-for-code-vector-ingestion`` MCP
server: ``annotate_apply`` (docstrings on an ``annotated`` git branch) then
``ingest_repository`` (chunk + embed into the Chroma collection under
``db/``). See the README, "Codebase search", and ``rust_migration.md``
Phase 9 for how the Rust app reads the static artifact instead.
Failures raise :class:`CodebaseError` with a message written for the agent;
the tool wrappers in ``agent.py`` convert them into readable error strings.
"""

from __future__ import annotations

import ast
from functools import lru_cache
from pathlib import Path

from langchain_chroma import Chroma
from langchain_core.documents import Document
from langchain_openai import OpenAIEmbeddings
from pydantic import SecretStr

from .config import Settings

# Keep the parent context bounded so one tool call cannot blow up the model's
# context window (a generated file can be many thousands of lines).
MAX_CONTEXT_CHARS = 12_000
# Character window radius for the fallback when a chunk is not inside any
# def/class (e.g. a module-level config value).
WINDOW_RADIUS = 800


class CodebaseError(RuntimeError):
    """Recoverable codebase-retrieval failure, safe to hand back to the agent."""


# ---------------------------------------------------------------------------
# Vector store
# ---------------------------------------------------------------------------


@lru_cache(maxsize=4)
def _cached_store(
    db_dir: str, collection: str, model: str, base_url: str, api_key: str
) -> Chroma:
    """Open the persisted Chroma collection, cached per (dir, collection)."""
    embeddings = OpenAIEmbeddings(
        model=model,
        base_url=base_url,
        api_key=SecretStr(api_key),
        check_embedding_ctx_length=False,
    )
    return Chroma(
        persist_directory=db_dir,
        embedding_function=embeddings,
        collection_name=collection,
    )


def _embeddings(settings: Settings) -> OpenAIEmbeddings:
    """The local Ollama embedding model (OpenAI-compatible endpoint)."""
    return OpenAIEmbeddings(
        model=settings.codebase.embedding_model,
        base_url=settings.codebase.embedding_base_url or settings.llm.base_url,
        api_key=SecretStr(settings.llm.api_key),
        check_embedding_ctx_length=False,
    )


def _open_store(settings: Settings) -> Chroma:
    """Open the index, turning a missing db directory into a clear error."""
    db_dir = Path(settings.codebase.db_dir)
    if not (db_dir / "chroma.sqlite3").is_file():
        raise CodebaseError(
            f"Codebase index not found at {db_dir}. Build it with the "
            "mcp-server-for-code-vector-ingestion tools: annotate_apply(repo) "
            "then ingest_repository(repo) (needs Ollama with the model "
            f"'{settings.codebase.embedding_model}')."
        )
    return _cached_store(
        str(db_dir),
        settings.codebase.collection,
        settings.codebase.embedding_model,
        settings.codebase.embedding_base_url or settings.llm.base_url,
        settings.llm.api_key,
    )


# ---------------------------------------------------------------------------
# Stage 1 - vector similarity search over the annotated source chunks
# ---------------------------------------------------------------------------


def search_code(settings: Settings, query: str, k: int = 5) -> list[dict]:
    """Return the top-k chunks for ``query``.

    Each result carries exactly the metadata stage 2 needs:

        {"source", "chunk_index", "start_index", "snippet"}

    ``source`` is the path relative to the assets root (what the model sees),
    ``start_index`` is the chunk's character offset in the original file.
    """
    if k < 1:
        raise CodebaseError(f"limit must be >= 1, got {k}")

    docs: list[Document] = _open_store(settings).similarity_search(query, k=k)
    results = []
    for doc in docs:
        meta = doc.metadata or {}
        results.append(
            {
                "source": meta.get("source", "?"),
                "chunk_index": meta.get("chunk_index", -1),
                "start_index": meta.get("start_index"),
                "snippet": " ".join(doc.page_content.split())[:160],
            }
        )
    return results


# ---------------------------------------------------------------------------
# Stage 2 - fetch the full code block behind one hit
# ---------------------------------------------------------------------------


def enclosing_span(source: str, start_index: int) -> dict | None:
    """Return the line span of the smallest function/class whose body contains
    ``start_index``, as ``{"kind", "name", "start_line", "end_line"}``
    (1-based, inclusive) — or ``None`` when the offset is not inside any
    definition (a module-level value; callers fall back to a char window).

    Uses AST line spans (cheap, no per-node char offsets needed): map the
    char offset to a line, collect every FunctionDef / AsyncFunctionDef /
    ClassDef that spans it, and pick the most specific one (smallest span).

    This is the single source of truth for "which block does a chunk belong
    to": the runtime tool and ``scripts/export_code_index.py`` both call it,
    so a static index can never disagree with the live behaviour. Raises
    ``SyntaxError`` on files that are not valid Python.
    """
    tree = ast.parse(source)
    line_of_offset = source.count("\n", 0, start_index) + 1

    candidates = []
    for node in ast.walk(tree):
        if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
            continue
        if node.lineno <= line_of_offset <= (node.end_lineno or node.lineno):
            span = (node.end_lineno or node.lineno) - node.lineno
            candidates.append((span, node))

    if not candidates:
        return None

    _, best = min(candidates, key=lambda pair: pair[0])
    return {
        "kind": type(best).__name__,
        "name": getattr(best, "name", "<module>"),
        "start_line": best.lineno,
        "end_line": best.end_lineno or best.lineno,
    }


def _enclosing_definition(source: str, start_index: int) -> tuple[str, str] | None:
    """Return ``(block_text, description)`` for the smallest def spanning
    ``start_index``, or ``None`` for a module-level offset."""
    span = enclosing_span(source, start_index)
    if span is None:
        return None
    lines = source.splitlines()
    text = "\n".join(lines[span["start_line"] - 1 : span["end_line"]])
    return text, f"{span['kind']}: {span['name']}"


def _window_around(source: str, start_index: int) -> str:
    """Fallback: character window when the offset isn't inside a def."""
    start = max(0, start_index - WINDOW_RADIUS)
    return source[start : start_index + WINDOW_RADIUS]


def _resolve_hit_settings(
    settings: Settings, source: str, chunk_index: int
) -> tuple[Path, int | None]:
    """Resolve (file, char offset) for one hit from the collection metadata.

    Tries the stored ``absolute_path`` first, then the configured assets
    directory + ``source`` — so a database copied from another machine (where
    the absolute paths no longer exist) still reads the local annotated copy.
    """
    store = _open_store(settings)
    # Chroma's where-clause validation wants explicit comparison operators
    # (>= 1.0 rejects the old implicit equality map).
    where = {"$and": [
        {"source": {"$eq": source}},
        {"chunk_index": {"$eq": chunk_index}},
    ]}
    found = store.get(where=where, include=["metadatas"])
    metas = found.get("metadatas") or []
    if not metas:
        raise CodebaseError(
            f"No chunk {chunk_index} found for '{source}'. Run search_codebase "
            "first and pass back its source + chunk_index unchanged."
        )
    meta = metas[0]
    raw_start = meta.get("start_index")
    start_index = int(raw_start) if isinstance(raw_start, (int, float)) else None

    path = Path(meta.get("absolute_path", ""))
    if not path.is_file():
        fallback = Path(settings.codebase.assets_dir) / source
        if fallback.is_file():
            path = fallback
        else:
            raise CodebaseError(
                f"Source file for '{source}' not found on disk (tried "
                f"{path} and {fallback}). The assets tree may have moved; "
                "re-run ingest_repository(repo) from the "
                "mcp-server-for-code-vector-ingestion server."
            )
    return path, start_index


def get_code_context(settings: Settings, source: str, chunk_index: int = 0) -> str:
    """Fetch the full source block (function/class) behind one search hit.

    Stage 1 said *where*; this returns *what exactly*. Output is truncated
    to ``MAX_CONTEXT_CHARS`` as a safety cap.
    """
    path, start_index = _resolve_hit_settings(settings, source, chunk_index)
    source_text = path.read_text(encoding="utf-8")

    if start_index is None:
        # Offset lost somewhere (old index) - the module header usually
        # carries the file's purpose; the model can search again for the
        # exact section if it needs more.
        return (
            f"# First {MAX_CONTEXT_CHARS} chars of {path.name} "
            f"(chunk offset not available)\n" + source_text[:MAX_CONTEXT_CHARS]
        )

    try:
        enclosing = _enclosing_definition(source_text, min(start_index, len(source_text)))
    except SyntaxError:
        enclosing = None  # not valid Python (or mid-edit) - fall back to a window

    if enclosing is not None:
        text, description = enclosing
        header = f"# Full block ({description}) in {path.name}"
    else:
        text = _window_around(source_text, start_index)
        header = f"# Context window around offset {start_index} in {path.name}"

    body = text if len(text) <= MAX_CONTEXT_CHARS else text[:MAX_CONTEXT_CHARS] + "\n# ... [truncated]"
    return f"{header}\n{body}"


__all__ = [
    "MAX_CONTEXT_CHARS",
    "WINDOW_RADIUS",
    "CodebaseError",
    "enclosing_span",
    "get_code_context",
    "search_code",
]
