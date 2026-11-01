"""Live A/B — Python half (not part of pytest).

Runs the SAME question the Rust half
(``src/instar-wiki-agent-rust/src-tauri/examples/live_codebase_ab.rs``) runs —
against the local Ollama — and prints a machine-diffable transcript:

  * the deterministic tool layer (stage 1 top-k + the top hit's full function),
  * one full end-to-end ``agent.stream_query`` turn (status cues + answer).

``tests/run_codebase_ab.sh`` captures both halves and diffs the top-k /
top-function blocks to prove parity. Run from the repo root:

    uv run python tests/live_codebase_ab.py
"""

from __future__ import annotations

import sys
from pathlib import Path

# `src/` is not on sys.path when run as a standalone script.
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from instar_wiki_agent import agent, codebase  # noqa: E402

settings = agent.settings

# The A/B question — must match the Rust example EXACTLY.
QUERY = "how are object detection events queued and processed by the worker"

# ── deterministic tool layer: the rigorously comparable part ────────────────
# stage 1: rank the annotated source against the query (Chroma cosine).
hits = codebase.search_code(settings, query=QUERY, k=5)
# stage 2: read the FULL block behind the top hit.
top = hits[0]
top_fn = codebase.get_code_context(
    settings, source=top["source"], chunk_index=top["chunk_index"]
)

print("PY_TOPK: " + ", ".join(f"{h['source']}#{h['chunk_index']}" for h in hits))
print(f"PY_TOP: {top['source']}#{top['chunk_index']}")
print(f"PY_TOPFN_BEGIN ({len(top_fn)} bytes)")
print(top_fn)
print("PY_TOPFN_END")

# ── one full end-to-end turn, for the record (nondeterministic) ─────────────
status_cues: list[str] = []
tokens: list[str] = []
final_text = ""
for kind, payload in agent.stream_query(QUERY):
    if kind == "status":
        status_cues.append(str(payload))
    elif kind == "token":
        tokens.append(str(payload))
    elif kind == "done":
        final_text = str(payload)
    elif kind == "error":
        print(f"PY_TURN_ERROR: {payload}")
    # "approval" cannot happen: no camera tool is in the question's path.

print("PY_TURN_STATUS_CUES: " + " -> ".join(status_cues))
print("PY_TURN_FINAL: " + (final_text or "".join(tokens)))
print("")
print("LIVE_AB_OK")
