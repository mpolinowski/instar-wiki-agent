"""The INSTAR wiki ReAct agent and its public run/stream API.

This module holds ALL the agent logic: the language-detecting evaluator node,
the ReAct ``agent`` / ``tool`` loop, the wiki search/scrape tools, and the
compiled LangGraph. It exposes a small, UI-agnostic API that both the
Streamlit front-end in ``main.py`` and a plain CLI can consume:

* :func:`run_query` – run one question to completion, return the final text.
* :func:`stream_query` – run one question while yielding UI events
  (progress status + incremental answer tokens) as they happen.

The Streamlit UI in :mod:`instar_wiki_agent.main` never imports anything
here except these two functions, so it stays a pure presentation layer.
"""

import json
import re
import urllib.parse
import urllib.request
from functools import reduce
from html.parser import HTMLParser
from operator import add
from typing import Any, Iterator, Literal

from pydantic import BaseModel, Field, SecretStr

from langchain.agents import AgentState
from langchain_core.messages import (
    AIMessage,
    AIMessageChunk,
    HumanMessage,
    SystemMessage,
    ToolMessage,
)
from langchain_core.prompts import ChatPromptTemplate
from langchain_core.tools import tool
from langchain_openai import ChatOpenAI

from langgraph.graph import END, START, StateGraph


# ---------------------------------------------------------------------------
# Model + schemas
# ---------------------------------------------------------------------------

class model_schema(BaseModel):
    language: Literal["German language", "English language"] = Field(
        ...,
        description=(
            "Decide what language the user's query is being asked in. "
            "Return 'German language' for German and 'English language' for "
            "everything else."
        ),
    )
    wiki_base: Literal[
        "https://wiki.instar.com/en",
        "https://wiki.instar.com/de",
    ] = Field(
        ...,
        description=(
            "Set to 'https://wiki.instar.com/de' when the query is German, "
            "otherwise 'https://wiki.instar.com/en'. This is the base used for "
            "the full-page URLs returned by the search tool."
        ),
    )
    wiki_api: Literal[
        "https://search.instar.wiki/wiki_en/_search",
        "https://search.instar.wiki/wiki_de/_search",
    ] = Field(
        ...,
        description=(
            "Set to 'https://search.instar.wiki/wiki_de/_search' when the query "
            "is German, otherwise 'https://search.instar.wiki/wiki_en/_search'. "
            "This is the Elasticsearch endpoint the search tool calls."
        ),
    )


class graph_schema(AgentState):
    query: str
    language: Literal["German language", "English language"]
    wiki_base: Literal[
        "https://wiki.instar.com/en",
        "https://wiki.instar.com/de",
    ]
    wiki_api: Literal[
        "https://search.instar.wiki/wiki_en/_search",
        "https://search.instar.wiki/wiki_de/_search",
    ]


client = ChatOpenAI(
    model="qwen3.8:latest",
    temperature=0.6,
    top_p=0.95,
    base_url="http://localhost:11434/v1",
    api_key=SecretStr("ollama"),
)

# Structured-output client used by the evaluator to decide language.
# ``method="function_calling"`` (tool calling) is used deliberately instead of
# the default ``json_schema``: the json_schema path runs through the OpenAI
# SDK's ParsedChatCompletion pipeline, whose generic ``parsed`` field ends up
# holding our Pydantic model instance. When that SDK model is dumped (which is
# what happens inside LangGraph's stream_mode="messages" context, where an
# evaluator .invoke() is transparently re-routed through the streaming API),
# Pydantic logs a spurious SerializationUnexpectedValue warning. Tool calling
# sidesteps that path entirely — the model's tool arguments are JSON that our
# schema validates — and it is the same mechanism the ReAct loop already uses
# successfully with this Ollama model.
client_with_structured_output = client.with_structured_output(
    model_schema, method="function_calling"
)


# ---------------------------------------------------------------------------
# Prompt
# ---------------------------------------------------------------------------

BASE_SYSTEM_PROMPT = (
    "You are a helpful assistant that answers questions about the INSTAR camera "
    "product line. "
    "Use the search tool to find relevant wiki pages. If the descriptions are not "
    "detailed enough, use the scrape tool on one of the returned URLs to read the "
    "full page. "
    "Base your final answer ONLY on the information you retrieved, and cite the "
    "URLs you used. "
    "Do not use any Markdown formatting in your response."
)


def _system_prompt(state: graph_schema) -> str:
    """Build the system prompt per call so the reply language mirrors state."""
    language = "German" if state["language"] == "German language" else "English"
    return f"{BASE_SYSTEM_PROMPT} Always answer in {language}."


# ---------------------------------------------------------------------------
# Tools + shared helpers
# ---------------------------------------------------------------------------

class _TextExtractor(HTMLParser):
    """Collect visible text from HTML, skipping script/style blocks."""

    SKIP_TAGS = {"script", "style", "noscript", "svg", "head", "template"}

    def __init__(self) -> None:
        super().__init__()
        self._skip_depth = 0
        self.parts: list[str] = []

    def handle_starttag(self, tag, attrs):
        if tag in self.SKIP_TAGS:
            self._skip_depth += 1

    def handle_endtag(self, tag):
        if tag in self.SKIP_TAGS and self._skip_depth > 0:
            self._skip_depth -= 1

    def handle_data(self, data):
        if self._skip_depth == 0 and data.strip():
            self.parts.append(data.strip())


def _http_get(url: str, timeout: int = 20) -> str:
    """Fetch a URL and return the body as text (our 'curl' call)."""
    request = urllib.request.Request(
        url, headers={"User-Agent": "Mozilla/5.0 (INSTAR-Intro/0.5)"}
    )
    with urllib.request.urlopen(request, timeout=timeout) as response:
        return response.read().decode("utf-8", errors="replace")


def make_search_tool(api_base: str, wiki_base: str):
    """Build the search tool with language-specific endpoints baked in.

    A tool is a plain Python function — it cannot read LangGraph state by
    itself. So the tool is re-created per graph invocation from the state
    channels written by the evaluator node. ``api_base``/``wiki_base`` are NOT
    part of the tool's argument schema (only ``query`` and ``limit`` are), so
    the model sees and controls only the search query.
    """

    @tool
    def search_instar_wiki(query: str, limit: int = 5) -> str:
        """Search the INSTAR camera wiki via the official Elasticsearch API.

        Takes a natural-language or keyword query and returns the top matching
        pages, each with: title, relevance score, a short description and the
        full page URL. Use the scrape_wiki_page tool on a URL if you need
        more detail than the description provides.
        """
        try:
            url = f"{api_base}?q={urllib.parse.quote(query)}"
            data = json.loads(_http_get(url))
            hits = data["hits"]["hits"][:limit]
            if not hits:
                return f"No wiki pages found for: {query}"

            results = []
            for hit in hits:
                source = hit.get("_source", {})
                sublink = source.get("sublink1")
                results.append(
                    {
                        "title": source.get("title"),
                        "score": round(hit.get("_score") or 0.0, 3),
                        "description": (source.get("description") or "")[:700],
                        # sublink1 already starts with "/"
                        "url": wiki_base + sublink if sublink else None,
                    }
                )
            return json.dumps(results, ensure_ascii=False, indent=2)
        except Exception as exc:  # surface a readable error to the agent
            return f"Search failed: {exc}"

    return search_instar_wiki


@tool
def scrape_wiki_page(url: str) -> str:
    """Fetch a wiki.instar.com page and extract its readable text.

    Only use URLs that search_instar_wiki returned. Returns the page text
    with HTML stripped out (truncated if the page is very long).
    """
    if not url.startswith("https://wiki.instar.com/"):
        return "Refused: this tool only allows scraping pages from https://wiki.instar.com/"
    try:
        html = _http_get(url)
        extractor = _TextExtractor()
        extractor.feed(html)
        text = re.sub(r"\s{2,}", " ", " ".join(extractor.parts))
        return text[:5000] + ("... [truncated]" if len(text) > 5000 else "")
    except Exception as exc:
        return f"Scrape failed: {exc}"


# ---------------------------------------------------------------------------
# The LangGraph ReAct loop
# ---------------------------------------------------------------------------

def _tools_for(state: graph_schema) -> dict[str, Any]:
    """Build the per-invocation tool registry from the current state.

    The search tool is created with the wiki endpoints the evaluator node
    determined via structured output; every other tool is static. Both
    ``agent_node`` (to expose the schemas) and ``tool_node`` (to dispatch
    calls) use this single mapping so they always agree on the same instances.
    """
    return {
        "search_instar_wiki": make_search_tool(
            api_base=state["wiki_api"],
            wiki_base=state["wiki_base"],
        ),
        "scrape_wiki_page": scrape_wiki_page,
    }


def _aggregate(chunks: list[AIMessageChunk]) -> AIMessage:
    """Fold a stream of message chunks into one complete message."""
    if not chunks:
        return AIMessage(content="")
    # AIMessageChunk messages accumulate via `+` (content + tool_calls).
    return reduce(add, chunks)


def agent_node(state: graph_schema) -> dict[str, Any]:
    """ONE model call (no loop!). It either emits tool_calls or answers.

    The call is made with ``.stream()`` (not ``.invoke()``) so that
    LangGraph's ``stream_mode="messages"`` surfaces the generated tokens to
    the caller and the front-end can display them as they arrive. The chunks
    are still aggregated back into a single ``AIMessage`` so the graph state
    always holds one clean message per agent turn.

    The system prompt is rebuilt per call so the reply language follows
    ``state["language"]``, and the tools are the state-specific ones from
    :func:`_tools_for`.
    """
    # bind_tools() only adds the tool schemas — no network call happens here.
    llm_with_tools = client.bind_tools(list(_tools_for(state).values()))
    messages = [SystemMessage(content=_system_prompt(state))] + state["messages"]
    response = _aggregate(list(llm_with_tools.stream(messages)))
    return {"messages": [response]}


def tool_node(state: graph_schema) -> dict[str, Any]:
    """Execute the tool calls requested in the previous AIMessage.

    It appends ONE ToolMessage per tool call, echoing the tool_call_id of
    the corresponding AIMessage so the model can link them up.
    """
    last_message = state["messages"][-1]  # the AIMessage with tool_calls
    tools_by_name = _tools_for(state)
    tool_messages = []
    for call in last_message.tool_calls:
        tool_fn = tools_by_name.get(call["name"])
        if tool_fn is None:
            output = f"Tool not found: {call['name']}"
        else:
            try:
                output = tool_fn.invoke(call["args"])
            except Exception as exc:
                # Keep the loop alive: hand the error back to the model
                # instead of crashing the graph.
                output = f"Tool call failed: {exc}"
        tool_messages.append(
            ToolMessage(
                content=str(output),
                name=call["name"],
                tool_call_id=call["id"],
            )
        )
    return {"messages": tool_messages}


def evaluator_node(state: graph_schema) -> dict[str, Any]:
    """Detect the language of the query and pick the matching wiki endpoints.

    Runs exactly once, before the ReAct loop, and writes ``language``,
    ``wiki_base`` and ``wiki_api`` into the shared state. Every later node
    (agent / tool) reads those channels — this is the single place that
    switches the response language based on the user's input.
    """
    query = state["query"]
    prompt = ChatPromptTemplate.from_messages([
        ("system",
         "You are a language expert and have to analyze an incoming query. "
         "Respond with 'de' if the language the query is in is German. For "
         "every other language return 'en'."),
        ("user", query),
    ])
    chain = prompt | client_with_structured_output
    evaluation: model_schema = chain.invoke({"query": query})

    # The detected language is the single source of truth. The wiki endpoints
    # are derived from it so a (rare) inconsistent structured-output call can't
    # cause a mismatch — e.g. "answer in German" while searching the English
    # wiki. Either way the model's own wiki_base/wiki_api fields are ignored in
    # favour of values that always agree with the language decision.
    if evaluation.language == "German language":
        wiki_base = "https://wiki.instar.com/de"
        wiki_api = "https://search.instar.wiki/wiki_de/_search"
    else:
        wiki_base = "https://wiki.instar.com/en"
        wiki_api = "https://search.instar.wiki/wiki_en/_search"

    # Return a PARTIAL state update; LangGraph merges it into the shared state.
    return {
        "language": evaluation.language,
        "wiki_base": wiki_base,
        "wiki_api": wiki_api,
    }


def route_after_agent(state: graph_schema) -> str:
    """Conditional edge: keep the ReAct loop going or finish?

    If the AIMessage carries tool_calls we must loop back through the
    tools; otherwise there is nothing left to do and we are done.
    """
    last_message = state["messages"][-1]
    if getattr(last_message, "tool_calls", None):
        return "tools"
    return END


workflow = StateGraph(graph_schema)
workflow.add_node("evaluator_node", evaluator_node)
workflow.add_node("agent_node", agent_node)
workflow.add_node("tool_node", tool_node)
workflow.add_edge(START, "evaluator_node")
workflow.add_edge("evaluator_node", "agent_node")
workflow.add_conditional_edges(
    "agent_node",
    route_after_agent,
    {"tools": "tool_node", END: END},
)
workflow.add_edge("tool_node", "agent_node")  # always loop back to the agent

graph = workflow.compile()


# ---------------------------------------------------------------------------
# Public API for the UI / CLI
# ---------------------------------------------------------------------------

def _initial_state(query: str) -> dict[str, Any]:
    """The input state graph.run needs: the raw query + the turn's user message."""
    return {
        "query": query,
        "messages": [HumanMessage(content=query)],
    }


def _chunk_text(msg: AIMessageChunk) -> str:
    """Best-effort extraction of a chunk's visible text content."""
    content = msg.content
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        # content block layout (e.g. [{"type": "text", "text": "..."}])
        parts = []
        for part in content:
            if isinstance(part, dict):
                if part.get("text"):
                    parts.append(part["text"])
            elif part:
                parts.append(str(part))
        return "".join(parts)
    return str(content) if content is not None else ""


def run_query(query: str) -> str:
    """Run the agent to completion and return the final answer text."""
    result = graph.invoke(_initial_state(query))
    return result["messages"][-1].content


def _chunk_looks_like_tool_decision(msg: AIMessageChunk) -> bool:
    """True when the model is producing a tool call (not visible answer text)."""
    if getattr(msg, "tool_calls", None):
        return True
    tool_calls = getattr(msg, "tool_call_chunks", None)
    return bool(tool_calls)


def stream_query(query: str) -> Iterator[tuple[str, str]]:
    """Run the agent, yielding UI events as the work happens.

    Events are ``(kind, payload)`` tuples:

    * ``("status", code)`` – transient progress hint. ``code`` is a stable,
      UI-agnostic string (``"thinking"`` or ``"search"``); the UI localizes it
      and shows the latest until tokens start flowing.
    * ``("token", text)`` – an incremental piece of the final answer to append
      to the streamed response (displayed as it arrives).
    * ``("done", text)`` – the run finished; payload is the full answer text.
    * ``("error", text)`` – the run failed; payload is the error description.
    """
    full: list[str] = []
    try:
        yield ("status", "thinking")
        for msg, meta in graph.stream(
            _initial_state(query), stream_mode="messages"
        ):
            # Only surface tokens emitted by the agent (the one that writes the
            # final answer). The evaluator's structured-output call and any
            # other nodes are ignored.
            if meta.get("langgraph_node") != "agent_node":
                continue
            if not isinstance(msg, AIMessageChunk):
                continue

            if _chunk_looks_like_tool_decision(msg) and not _chunk_text(msg):
                yield ("status", "search")
                continue

            text = _chunk_text(msg)
            if text:
                full.append(text)
                yield ("token", text)
    except Exception as exc:  # surface a readable failure to the UI
        yield ("error", str(exc))
        return

    yield ("done", "".join(full))


# Convenient re-export for callers that just want the compiled graph.
__all__ = [
    "graph",
    "run_query",
    "stream_query",
    "client",
    "graph_schema",
]
