"""Unit tests for the codebase RAG layer (codebase.py) and for the
optional-camera behaviour of the device tools.

Everything here is offline: the AST helpers run on in-memory strings, the
stage-2 resolution test uses a stubbed vector store plus a temp assets tree,
and the camera tests monkeypatch ``agent.settings``. No Ollama, no camera.
"""

import json
import os
import sys
from pathlib import Path
from types import SimpleNamespace

# --- required configuration (setdefault: never clobbers a real value) -------
os.environ.setdefault("INSTAR_WIKI_BASE_EN", "https://wiki.instar.com/en")
os.environ.setdefault("INSTAR_WIKI_BASE_DE", "https://wiki.instar.com/de")
os.environ.setdefault("INSTAR_SEARCH_EN", "https://search.instar.wiki/wiki_en/_search")
os.environ.setdefault("INSTAR_SEARCH_DE", "https://search.instar.wiki/wiki_de/_search")
os.environ.setdefault("LLM_MODEL", "qwen3.8:latest")
os.environ.setdefault("LLM_BASE_URL", "http://localhost:11434/v1")
# Deliberately NOT setting INSTAR_DEVICE_* - these suites assert the app
# still works without a camera configured.

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

import pytest  # noqa: E402

from instar_wiki_agent import agent, codebase  # noqa: E402

SOURCE = '''\
"""Module docstring."""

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
'''


# ---------------------------------------------------------------------------
# _enclosing_definition: the smallest def/class containing the offset
# ---------------------------------------------------------------------------


def test_enclosing_definition_finds_top_level_function():
    # GIVEN a source with a top-level function:

    # WHEN queried at an offset INSIDE its body (the "return" line):
    offset = SOURCE.index("return x + 1")
    text, description = codebase._enclosing_definition(SOURCE, offset)

    # THEN exactly that function is returned:
    assert text == "def top_function(x):\n    if x:\n        return x + 1\n    return 0"
    assert description == "FunctionDef: top_function"


def test_enclosing_definition_finds_the_method_not_the_class():
    # GIVEN a method nested in a class:

    # WHEN queried at an offset inside the method body:
    offset = SOURCE.index("self.items.append(item)")
    text, description = codebase._enclosing_definition(SOURCE, offset)

    # THEN the most specific def (the method) wins over the class:
    assert text.strip().startswith("def add(self, item)")
    assert description == "FunctionDef: add"


def test_enclosing_definition_finds_class_for_non_method_lines():
    # GIVEN a class body line that belongs to no method (__init__ line is a
    # method, so use the class header region itself):

    # WHEN queried at the class declaration line:
    offset = SOURCE.index("class Pipeline")
    text, description = codebase._enclosing_definition(SOURCE, offset)

    # THEN the class is returned:
    assert text.startswith("class Pipeline:")
    assert "ClassDef: Pipeline" in description


def test_enclosing_definition_returns_none_for_module_level_code():
    # GIVEN an offset on a module-level assignment (no def spans it):

    # WHEN queried at the CONSTANT line:
    offset = SOURCE.index("CONSTANT = 42")

    # THEN there is no enclosing definition (a window will be used):
    assert codebase._enclosing_definition(SOURCE, offset) is None


def test_enclosing_definition_rejects_invalid_python():
    # GIVEN syntactically broken source (mid-edit file):
    broken = "def broken(:\n    return"

    # THEN ast raises SyntaxError - callers must fall back to a window:
    with pytest.raises(SyntaxError):
        codebase._enclosing_definition(broken, 5)


# ---------------------------------------------------------------------------
# get_code_context: stage 2 with a stubbed store + temp assets tree
# ---------------------------------------------------------------------------


def _fake_settings(tmp_path: Path) -> SimpleNamespace:
    code_root = tmp_path / "assets"      # == settings.codebase.assets_dir
    code_root.mkdir(parents=True)
    (code_root / "worker.py").write_text(SOURCE, encoding="utf-8")
    db_dir = tmp_path / "db" / "object_detection"
    db_dir.mkdir(parents=True)
    (db_dir / "chroma.sqlite3").touch()
    return SimpleNamespace(
        codebase=SimpleNamespace(
            collection="object_detection",
            db_dir=db_dir,
            assets_dir=code_root,
            embedding_model="qwen3-embedding:0.6b",
            embedding_base_url="",
        ),
        llm=SimpleNamespace(
            base_url="http://localhost:11434/v1", api_key="ollama"
        ),
    )


def _stub_store_stub(meta: dict):
    class _Stub:
        def get(self, where, include=None):
            return {"metadatas": [meta]}

    return _Stub()


def test_get_code_context_reads_the_enclosing_function(monkeypatch, tmp_path):
    # GIVEN a store hit pointing at a valid file (absolute path in the
    # metadata still resolves):
    settings = _fake_settings(tmp_path)
    absolute = settings.codebase.assets_dir / "worker.py"
    offset = SOURCE.index("return x + 1")
    meta = {
        "absolute_path": str(absolute),
        "source": "worker.py",
        "chunk_index": 3,
        "start_index": offset,
    }
    monkeypatch.setattr(
        codebase, "_open_store", lambda s: _stub_store_stub(meta)
    )

    # WHEN stage 2 is asked for the full context:
    context = codebase.get_code_context(settings, "worker.py", 3)

    # THEN it delivers the full function, not the chunk slice:
    assert "def top_function(x):" in context
    assert "FunctionDef: top_function" in context


def test_get_code_context_falls_back_to_the_local_assets_tree(monkeypatch, tmp_path):
    # GIVEN a hit whose absolute_path points at an OLD machine (copied db):
    settings = _fake_settings(tmp_path)
    offset = SOURCE.index("self.items.append(item)")
    meta = {
        "absolute_path": "/nonexistent/other-machine/assets/worker.py",
        "source": "worker.py",
        "chunk_index": 7,
        "start_index": offset,
    }
    monkeypatch.setattr(
        codebase, "_open_store", lambda s: _stub_store_stub(meta)
    )

    # THEN the local annotated copy under assets/ is used:
    context = codebase.get_code_context(settings, "worker.py", 7)
    assert "def add(self, item)" in context


def test_get_code_context_reports_a_missing_source_file(monkeypatch, tmp_path):
    # GIVEN a hit whose file does not exist anywhere:
    settings = _fake_settings(tmp_path)
    meta = {
        "absolute_path": "/nonexistent/other-machine/assets/gone.py",
        "source": "object-detection/gone.py",
        "chunk_index": 0,
        "start_index": 10,
    }
    monkeypatch.setattr(
        codebase, "_open_store", lambda s: _stub_store_stub(meta)
    )

    # THEN a CodebaseError names both tried locations:
    with pytest.raises(codebase.CodebaseError, match="gone.py"):
        codebase.get_code_context(settings, "object-detection/gone.py", 0)


def test_get_code_context_window_fallback_for_module_level_offset(
    monkeypatch, tmp_path
):
    # GIVEN an offset on a module-level constant (no def spans it):
    settings = _fake_settings(tmp_path)
    offset = SOURCE.index("CONSTANT = 42")
    meta = {
        "absolute_path": str(settings.codebase.assets_dir / "worker.py"),
        "source": "worker.py",
        "chunk_index": 1,
        "start_index": offset,
    }
    monkeypatch.setattr(
        codebase, "_open_store", lambda s: _stub_store_stub(meta)
    )

    # THEN a character window is returned instead:
    context = codebase.get_code_context(settings, "worker.py", 1)
    assert "CONSTANT = 42" in context
    assert "Context window" in context


def test_get_code_context_rejects_unknown_source_chunk(monkeypatch, tmp_path):
    # GIVEN a store with no chunk matching the request:
    settings = _fake_settings(tmp_path)

    class _Empty:
        def get(self, where, include=None):
            return {"metadatas": []}

    monkeypatch.setattr(codebase, "_open_store", lambda s: _Empty())

    # THEN the error tells the model to re-run the search first:
    with pytest.raises(codebase.CodebaseError, match="Run search_codebase"):
        codebase.get_code_context(settings, "object-detection/ghost.py", 0)


def test_get_code_context_treats_chunk_zero_offset_as_real_offset(
    monkeypatch, tmp_path
):
    # GIVEN chunk 0 of a file, whose start_index is a legitimate 0:
    settings = _fake_settings(tmp_path)
    meta = {
        "absolute_path": str(settings.codebase.assets_dir / "worker.py"),
        "source": "worker.py",
        "chunk_index": 0,
        "start_index": 0,
    }
    monkeypatch.setattr(
        codebase, "_open_store", lambda s: _stub_store_stub(meta)
    )

    # THEN it must NOT dump "offset not available" - line 1 of worker.py is
    # the module docstring (no def spans it), so a context window applies:
    context = codebase.get_code_context(settings, "worker.py", 0)
    assert "offset not available" not in context
    assert "Context window" in context
    assert "Module docstring" in context


def test_get_code_context_module_header_when_offset_missing(
    monkeypatch, tmp_path
):
    # GIVEN a hit whose metadata lost its start_index (old ingestion):
    settings = _fake_settings(tmp_path)
    meta = {
        "absolute_path": str(settings.codebase.assets_dir / "worker.py"),
        "source": "worker.py",
        "chunk_index": 2,
    }
    monkeypatch.setattr(
        codebase, "_open_store", lambda s: _stub_store_stub(meta)
    )

    # THEN the module header is returned (usually states the file's purpose):
    context = codebase.get_code_context(settings, "worker.py", 2)
    assert "offset not available" in context
    assert "Module docstring" in context


def test_search_code_reports_a_missing_index(tmp_path):
    # GIVEN settings pointing at a db directory that does not exist:
    settings = _fake_settings(tmp_path)
    settings.codebase.db_dir = tmp_path / "nowhere"

    # THEN stage 1 raises an actionable error (MCP server named):
    with pytest.raises(codebase.CodebaseError, match="mcp-server-for-code-vector-ingestion"):
        codebase.search_code(settings, "anything", k=3)


# ---------------------------------------------------------------------------
# agent tools: readable failures + the optional camera
# ---------------------------------------------------------------------------


def _no_camera_settings() -> SimpleNamespace:
    return SimpleNamespace(
        device=SimpleNamespace(configured=False, base_url=None),
        codebase=SimpleNamespace(
            collection="object_detection",
            db_dir=Path("/nonexistent/db"),
            assets_dir=Path("/nonexistent/assets"),
            embedding_model="qwen3-embedding:0.6b",
            embedding_base_url="",
        ),
        llm=SimpleNamespace(base_url="http://localhost:11434/v1", api_key="ollama"),
        max_response_length=10_000,
    )


def test_investigate_device_reports_missing_camera(monkeypatch):
    # GIVEN an app running without INSTAR_DEVICE_* configured:
    monkeypatch.setattr(agent, "settings", _no_camera_settings())

    # WHEN the agent still calls the investigate tool:
    raw = agent.investigate_device.invoke({"command_id": "odattr"})

    # THEN it is a structured, readable error - not a crash:
    payload = json.loads(raw)
    assert payload["ok"] is False
    assert "No camera is configured" in payload["error"]
    assert "INSTAR_DEVICE_URL" in payload["error"]


def test_propose_device_changes_reports_missing_camera(monkeypatch):
    # GIVEN no camera configured:
    monkeypatch.setattr(agent, "settings", _no_camera_settings())

    # WHEN the agent proposes changes anyway:
    changes = json.dumps([{"command_id": "odattr", "params": {"enable": "1"}}])
    raw = agent.propose_device_changes.invoke({"changes_json": changes})

    # THEN the proposal is refused BEFORE validation, with a clear reason:
    payload = json.loads(raw)
    assert payload["ok"] is False
    assert "No camera is configured" in payload["error"]
    assert "plan" not in payload


def test_search_codebase_tool_returns_structured_error_without_index(monkeypatch):
    # GIVEN a missing index:
    monkeypatch.setattr(agent, "settings", _no_camera_settings())

    # WHEN the search tool runs:
    raw = agent.search_codebase.invoke({"query": "how are jobs queued", "limit": 3})

    # THEN the error text survives as valid JSON for the agent:
    payload = json.loads(raw)
    assert payload["ok"] is False
    assert "mcp-server-for-code-vector-ingestion" in payload["error"]
