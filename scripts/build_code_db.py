"""Build the local codebase vector index that search_codebase / get_code_context
read from.

Pipeline:
    assets/object-detection/**/*.py (plus README.md + Dockerfile)
        -> RecursiveCharacterTextSplitter.from_language("python")  [1000/150]
        -> CODE_EMBEDDING_MODEL on the local Ollama server
           (OpenAI-compatible API, default qwen3-embedding:0.6b)
        -> Chroma collection "object_detection" (persisted under db/)

Each chunk carries the metadata the two-stage retrieval depends on:
source (path relative to the assets root), absolute_path, language,
chunk_index, start_index (char offset in the original file).

Requires Ollama running with the embedding model pulled. Re-running the
script overwrites the existing index.
"""

from __future__ import annotations

import sys
from pathlib import Path

PROJECT_ROOT = Path(__file__).resolve().parents[1]
CODEBASE_ROOT = PROJECT_ROOT / "assets" / "object-detection"
DB_DIR = PROJECT_ROOT / "db" / "object_detection"

if not CODEBASE_ROOT.is_dir():
    sys.exit(f"Assets tree not found: {CODEBASE_ROOT}")

# Import AFTER the root check so the error is actionable, and let the app's
# config resolve env overrides (CODE_DB_DIR, embedding model, base URL).
sys.path.insert(0, str(PROJECT_ROOT / "src"))
from instar_wiki_agent.config import get_settings  # noqa: E402

from langchain_chroma import Chroma  # noqa: E402
from langchain_core.documents import Document  # noqa: E402
from langchain_openai import OpenAIEmbeddings  # noqa: E402
from langchain_text_splitters import Language, RecursiveCharacterTextSplitter  # noqa: E402
from pydantic import SecretStr  # noqa: E402

settings = get_settings()
DB_DIR = Path(settings.codebase.db_dir)
DB_DIR.mkdir(parents=True, exist_ok=True)

embeddings = OpenAIEmbeddings(
    model=settings.codebase.embedding_model,
    base_url=settings.codebase.embedding_base_url or settings.llm.base_url,
    api_key=SecretStr(settings.llm.api_key),
    check_embedding_ctx_length=False,
)

splitter = RecursiveCharacterTextSplitter.from_language(
    language=Language.PYTHON,
    chunk_size=1000,
    chunk_overlap=150,
    add_start_index=True,
)

sources: list[Path] = (
    sorted(CODEBASE_ROOT.rglob("*.py"))
    + [CODEBASE_ROOT / "README.md", CODEBASE_ROOT / "Dockerfile"]
)

documents: list[Document] = []
for path in sources:
    if not path.is_file():
        continue
    try:
        text = path.read_text(encoding="utf-8")
    except (UnicodeDecodeError, OSError):
        continue  # binary payload (weights, model bins)

    language = "python" if path.suffix == ".py" else path.suffix.lstrip(".") or "text"
    doc = Document(
        page_content=text,
        metadata={
            "source": path.relative_to(CODEBASE_ROOT).as_posix(),
            "absolute_path": str(path),
            "language": language,
        },
    )
    chunks = splitter.split_documents([doc])
    for i, chunk in enumerate(chunks):
        chunk.metadata["chunk_index"] = i
    documents.extend(chunks)
    print(f"{len(chunks):3d} chunk(s)  {path.relative_to(CODEBASE_ROOT)}")

print(f"\nTotal: {len(documents)} chunks from {len(sources)} files")

Chroma.from_documents(
    documents=documents,
    embedding=embeddings,
    collection_name=settings.codebase.collection,
    persist_directory=str(DB_DIR),
)

print(f"\nDone. Index written to {DB_DIR}")
print("Query it interactively with:\n")
print(
    "    from langchain_chroma import Chroma\n"
    f"    store = Chroma(persist_directory='{DB_DIR}', collection_name="
    f"'{settings.codebase.collection}')"
)
