"""Live end-to-end check for the INSTAR wiki agent.

Unlike the headless ``test_main.py`` suite (which mocks ``stream_query``), this
script runs a **real** query through ``agent.stream_query`` against the local
Ollama model and the live INSTAR wiki search — so it needs Ollama running and
outbound HTTPS to ``search.instar.wiki``. It asserts the event protocol
(``status*`` → ``token+`` → ``done``) and a non-empty answer.

    .venv/bin/python tests/e2e_live.py ["<optional question>"]
"""

from __future__ import annotations

import sys

from instar_wiki_agent.agent import stream_query

question = sys.argv[1] if len(sys.argv) > 1 else (
    "How do I configure the INSTAR MQTT broker?"
)
print(f"Q: {question}")
print("-" * 64)

statuses_seen: list[str] = []
tokens: list[str] = []
terminal: str | None = None

for kind, payload in stream_query(question):
    if kind == "status":
        statuses_seen.append(payload)
        print(f"  [status]    {payload}")
    elif kind == "token":
        tokens.append(payload)
    elif kind == "done":
        terminal = "done"
    elif kind == "error":
        terminal = f"error: {payload}"
        break

answer = "".join(tokens)
print("-" * 64)
print(f"  statuses:    {statuses_seen}")
print(f"  token count: {len(tokens)}")
print(f"  answer len:  {len(answer)}")
print(f"  terminal:    {terminal}")
print("-" * 64)
print("answer (first 500 chars):\n" + answer[:500])

ok = (
    terminal == "done"
    and len(answer) > 0
    and ("thinking" in statuses_seen or "search" in statuses_seen)
)
print("-" * 64)
print("E2E_PASS" if ok else "E2E_FAIL")
raise SystemExit(0 if ok else 1)
