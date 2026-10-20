# INSTAR Wiki Agent

A LangGraph **ReAct** agent that answers questions about the INSTAR camera
line by searching the official [INSTAR Wiki](https://wiki.instar.com) (English
or German), backed by a minimal dark Streamlit chat UI in the style of ChatGPT.

```
.
├── src/instar_wiki_agent/
│   ├── agent.py      all agent logic: evaluator + ReAct loop + tools
│   ├── main.py       the Streamlit UI (imports only from agent.py)
│   └── __init__.py   a launcher for the UI (console: `instar-wiki-agent`)
├── tests/
│   ├── test_main.py  headless UI smoke tests (AppTest, agent mocked)
│   └── e2e_live.py   live end-to-end check (needs Ollama + network)
└── .streamlit/config.toml   dark theme (no CSS shipped inside the app)
```

## How it works

The compiled LangGraph runs three kinds of nodes:

1. **`evaluator_node` (once, first)** — uses structured output to decide the
   *language* of the user's query, then sets the matching wiki base +
   Elasticsearch endpoint (`wiki.instar.com/de` / `wiki_en`, etc.). This is the
   single source of truth that switches the reply language *and* the wiki
   searched, based purely on the user's input.
2. **`agent_node`** — one model call. It either calls a tool, emits the final
   answer, or stops (no tool calls). Tools are bound per-invocation so the
   search tool always hits the correct-language endpoints.
3. **`tool_node`** — runs the requested tools and feeds results back to the
   model, looping until it answers.

The reply is streamed node-by-node (the `agent_node` model call streams); the
front-end displays the answer tokens as they arrive.

Tools:

- `search_instar_wiki(query, limit)` — Elasticsearch search over the wiki.
- `scrape_wiki_page(url)` — fetch a `wiki.instar.com` page and return its
  visible text.

The model is a local [Ollama](https://ollama.com) endpoint
(`http://localhost:11434/v1`, model `qwen3.8:latest` by default), configured in
`agent.py`.

## Running

Requirements:

- Python 3.14 (see `.python-version`) and `uv`.
- [Ollama](https://ollama.com) running locally with the model you want
  (default `qwen3.8:latest`).
- Outbound HTTPS to `wiki.instar.com` and `search.instar.wiki`.

Install and launch:

```bash
uv sync                              # create .venv from pyproject.toml + uv.lock
uv run instar-wiki-agent             # launch the Streamlit UI (__init__.py → main.py)
# …or explicitly:
uv run streamlit run src/instar_wiki_agent/main.py
```

Tests (no pytest dependency — the suite ships its own runner):

```bash
.venv/bin/python tests/test_main.py    # headless UI smoke tests (agent mocked, no network)
.venv/bin/python tests/e2e_live.py     # live end-to-end query (needs Ollama + network)
```

### The UI

`main.py` is **Streamlit-only** — it imports the agent via
`from instar_wiki_agent.agent import stream_query` — and is built entirely from
native Streamlit primitives (no hand-rolled HTML/CSS):

- a centered dark **chat thread** (`st.chat_message`, native avatars) with a
  **New chat** button,
- a “thinking / searching” **status cue** (`st.status`) that shimmers while the
  agent works, then the answer **streams in token-by-token** (`st.write_stream`)
  above the composer,
- a bottom-pinned **composer** (`st.chat_input`, disabled while a reply is
  streaming) with localized **suggestion pills** while the thread is empty,
- an **English / German interface-language toggle** (`st.segmented_control`)
  that only changes the on-screen labels. The *reply* language is never taken
  from the toggle — it is decided by the evaluator node from the language of
  the question.

Icons are Material Symbols; the dark look comes from `.streamlit/config.toml`.

## Python API (`agent.py`)

```python
from instar_wiki_agent.agent import run_query, stream_query

# Run to completion, return the final answer text.
print(run_query("How do I configure the INSTAR MQTT broker?"))

# Stream UI events while the agent works; the front-end consumes these.
for kind, payload in stream_query("Wie konfiguriere ich den MQTT Broker?"):
    # kind: "status" (thinking/search) | "token" (answer piece)
    #       | "done" (full text)       | "error" (error text)
    ...
```
