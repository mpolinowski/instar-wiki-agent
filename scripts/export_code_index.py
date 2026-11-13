"""Export the Chroma code index + enclosing spans to a static JSON artifact.

The Rust app (Phase 9 of ``rust_migration.md``) must not read Chroma's
internal SQLite + HNSW layout — that format may shift between chromadb
releases. Instead, Rust consumes ONE self-describing, versioned artifact
that this script produces from the same index the ``mcp-server-for-code-vector-ingestion`` server's ``ingest_repository``
tool writes:

    {
      "format": "instar.codeindex",
      "format_version": 1,
      ... header (collection, embedding model, dimensions, counts) ...,
      "chunks": [
        {
          "source": "relative/path.py",      # what the model sees / stage-2 key
          "absolute_path": "/abs/path.py",   # resolved at export time
          "language": "python",
          "chunk_index": 3,
          "start_index": 1234,               # char offset in the original file
          "snippet": "...",                  # exactly as search_code derives it
          "enclosing": {                      # null for module-level offsets
            "kind": "FunctionDef", "name": "detect", "start_line": 12,
            "end_line": 88
          }
        }, ...
      ],
      "vectors": [[...], ...]                # vectors[i] == chunks[i]'s
    }

Rust then runs the two-stage flow with zero Chroma dependency:

* stage 1 — embed the query via the existing Ollama client, rank ``vectors``
  by cosine similarity, top-k → ``{source, chunk_index, start_index, snippet}``
  (the same JSON shape as the Python tool);
* stage 2 — resolve the file (stored ``absolute_path`` first, configured
  assets dir fallback) and return ``enclosing``'s lines (or the char-window
  fallback when ``enclosing`` is null), capped like the Python side.

Because ``enclosing`` is precomputed with the SAME span logic the runtime
uses (``codebase.enclosing_span``), Rust does not need to port the AST
scanner at all — it slices ``lines[start_line-1:end_line]``.

Usage::

    python scripts/export_code_index.py            # -> <db_dir>/code_index.json
    python scripts/export_code_index.py --out /tmp/code_index.json

Re-run after ``ingest_repository`` (same MCP server) whenever the assets
tree or the embedding model changes; the artifact is a build output, like
the index itself.
"""

from __future__ import annotations

import argparse
import json
import sys
from datetime import datetime, timezone
from pathlib import Path

PROJECT_ROOT = Path(__file__).resolve().parents[1]

# Import after the root check so a broken checkout gives an actionable error.
sys.path.insert(0, str(PROJECT_ROOT / "src"))
from instar_wiki_agent import codebase  # noqa: E402
from instar_wiki_agent.config import get_settings  # noqa: E402

FORMAT_NAME = "instar.codeindex"
FORMAT_VERSION = 1


def _snippet(page_content: str) -> str:
    """Derive the snippet exactly like ``search_code`` does, so the artifact's
    display text matches what the Python tool returns for the same hit."""
    return " ".join(page_content.split())[:160]


def _resolve_file(meta: dict, settings) -> Path | None:
    """Stored absolute_path first, then the configured assets dir + source —
    the same order the runtime ``get_code_context`` uses."""
    stored = meta.get("absolute_path", "")
    if isinstance(stored, str) and stored:
        path = Path(stored)
        if path.is_file():
            return path
    fallback = Path(settings.codebase.assets_dir) / str(meta.get("source", ""))
    if fallback.is_file():
        return fallback
    return None


def _enclosing_for(path: Path | None, texts: dict[Path, str],
                   start_index) -> dict | None:
    """Chunk's enclosing def/class span (or None), reading each file once."""
    if path is None or not isinstance(start_index, (int, float)):
        return None
    try:
        text = texts.get(path)
        if text is None:
            text = texts[path] = path.read_text(encoding="utf-8")
        return codebase.enclosing_span(text, min(int(start_index), len(text)))
    except (SyntaxError, OSError, UnicodeDecodeError):
        return None  # not valid Python (or unreadable) -> runtime uses the window


def export(settings, out_path: Path) -> dict:
    """Read every chunk + vector from the index and write the artifact."""
    store = codebase._open_store(settings)  # raises CodebaseError if no index
    found = store.get(include=["metadatas", "documents", "embeddings"])

    entries = []
    for chunk_id, meta, text, vector in zip(
        found["ids"],
        found["metadatas"],
        found["documents"],
        found["embeddings"],
    ):
        meta = meta or {}
        if vector is None:
            raise codebase.CodebaseError(
                f"chunk {chunk_id} ({meta.get('source')}) has no stored "
                "embedding — the index is corrupt; rebuild it with the "
                "mcp-server-for-code-vector-ingestion ingest_repository tool"
            )
        entries.append({
            "source": meta.get("source", "?"),
            "absolute_path": meta.get("absolute_path", ""),
            "language": meta.get("language", ""),
            "chunk_index": meta.get("chunk_index", -1),
            "start_index": meta.get("start_index"),
            "_text": text,
            "_vector": list(vector),
        })

    # Deterministic order: by file, then chunk, so a given (source,
    # chunk_index) always lands at the same position in the artifact.
    entries.sort(key=lambda e: (str(e["source"]), int(e["chunk_index"])))

    # Span resolution: read each source file exactly once (the texts dict
    # is the per-file read cache shared by _enclosing_for).
    texts: dict[Path, str] = {}
    for entry in entries:
        path = _resolve_file(entry, settings)
        entry["enclosing"] = _enclosing_for(path, texts, entry["start_index"])
        entry["snippet"] = _snippet(entry.pop("_text"))

    # Vectors go into ONE flat list, positionally aligned with chunks —
    # they never nest inside the chunk dicts.
    vectors = [entry.pop("_vector") for entry in entries]
    dim = len(vectors[0]) if vectors else 0
    for entry, vector in zip(entries, vectors):
        if len(vector) != dim:
            raise codebase.CodebaseError(
                f"chunk vector dimensions are inconsistent "
                f"({dim} vs {len(vector)}) for {entry['source']}; "
                "rebuild the index with the "
                "mcp-server-for-code-vector-ingestion ingest_repository tool"
            )

    payload = {
        "format": FORMAT_NAME,
        "format_version": FORMAT_VERSION,
        "generated_at": datetime.now(timezone.utc).isoformat(),
        "generator": "scripts/export_code_index.py",
        "collection": settings.codebase.collection,
        "embedding_model": settings.codebase.embedding_model,
        "num_chunks": len(entries),
        "num_files": len({entry["source"] for entry in entries}),
        "dim": dim,
        "chunks": entries,
        # positional: vectors[i] is the embedding of chunks[i]
        "vectors": vectors,
    }

    out_path.parent.mkdir(parents=True, exist_ok=True)
    with out_path.open("w", encoding="utf-8") as f:
        json.dump(payload, f, ensure_ascii=False, indent=2)
        f.write("\n")
    return payload


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument(
        "--out",
        type=Path,
        default=None,
        help="artifact path (default: <db dir>/code_index.json)",
    )
    args = parser.parse_args()

    settings = get_settings()
    out_path = args.out or (Path(settings.codebase.db_dir) / "code_index.json")

    try:
        payload = export(settings, out_path)
    except codebase.CodebaseError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1

    sample = next(
        (c for c in payload["chunks"] if c["enclosing"]), payload["chunks"][:1]
    )
    print(f"chunks:      {payload['num_chunks']} "
          f"({sum(1 for c in payload['chunks'] if c['enclosing'])} with enclosing span)")
    print(f"files:       {payload['num_files']}")
    print(f"vector dim:  {payload['dim']}  (model: {payload['embedding_model']})")
    print(f"sample:      {sample['source']} #{sample['chunk_index']} "
          f"offset {sample['start_index']}")
    print(f"artifact:    {out_path} ({out_path.stat().st_size / 1e6:.1f} MB)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
