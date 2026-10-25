"""Tests for the evaluator's dual answer shapes (tool call | plain text).

Background: the local qwen build, given the evaluator's system prompt,
answers the language question as plain text ("en") and omits the required
tool call - deterministically, even at temperature 0. ``evaluator_node``
therefore accepts BOTH shapes per attempt. These tests prove the text
fallback, the token-strict parsing, and the 3-attempt retry budget, all
offline (scripted fake client, no Ollama).

Run with pytest::

    .venv/bin/python -m pytest tests/test_evaluator.py -q
"""

from __future__ import annotations

import os

# --- required configuration (setdefault: never clobbers a real value) -------
os.environ.setdefault("INSTAR_WIKI_BASE_EN", "https://wiki.instar.com/en")
os.environ.setdefault("INSTAR_WIKI_BASE_DE", "https://wiki.instar.com/de")
os.environ.setdefault("INSTAR_SEARCH_EN", "https://search.instar.wiki/wiki_en/_search")
os.environ.setdefault("INSTAR_SEARCH_DE", "https://search.instar.wiki/wiki_de/_search")
os.environ.setdefault("LLM_MODEL", "qwen3.8:latest")
os.environ.setdefault("LLM_BASE_URL", "http://localhost:11434/v1")

import pytest
from langchain_core.messages import AIMessage
from langchain_core.runnables import RunnableLambda

import instar_wiki_agent.agent as agent

EN_ARGS = {
    "language": "English language",
    "wiki_base": "https://wiki.instar.com/en",
    "wiki_api": "https://search.instar.wiki/wiki_en/_search",
}


def _tool_call_message(args: dict) -> AIMessage:
    return AIMessage(content="", tool_calls=[
        {"name": "model_schema", "id": "call_e", "args": args},
    ])


def _text_message(text: str) -> AIMessage:
    return AIMessage(content=text)


class FakeEvalLLM:
    """Scripted evaluator client: canned reply per bind_tools().invoke() call.

    ``bind_tools`` returns a Runnable (the node pipes it after the prompt),
    mirroring what the real ChatOpenAI client returns.
    """

    def __init__(self, responses: list[AIMessage], repeat_last: bool = True):
        self.responses = list(responses)
        self.repeat_last = repeat_last
        self.calls = 0

    def bind_tools(self, tools):
        assert tools, "the evaluator must request the model_schema tool"
        return RunnableLambda(self.invoke)

    def invoke(self, inputs):
        index = min(self.calls, len(self.responses) - 1) if self.repeat_last else self.calls
        self.calls += 1
        return self.responses[index]


def _script(monkeypatch, responses):
    fake = FakeEvalLLM(responses)
    monkeypatch.setattr(agent, "evaluator_client", fake)
    return fake


# ---------------------------------------------------------------------------
# _language_from_text: strict token parsing of a plain-text answer
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("text", "expected"),
    [
        ("en", "English language"),
        ("EN", "English language"),
        ("english", "English language"),
        ("The query is written in English.", "English language"),
        ("de", "German language"),
        ("DE", "German language"),
        ("deutsch", "German language"),
        ("Die Frage ist auf Deutsch gestellt.", "German language"),
    ],
)
def test_language_from_text_parses_the_expected_answers(text, expected):
    # GIVEN a plain-text evaluator reply in any common spelling:
    # WHEN parsed:
    assert agent._language_from_text(text) == expected


@pytest.mark.parametrize("text", [
    # substrings are NOT standalone tokens - none of these may misfire:
    "code detection for den object module",
    "I don't understand the question",
    "",
])
def test_language_from_text_rejects_substring_and_ambiguous_answers(text):
    # GIVEN an answer without a standalone de/en token:
    # THEN there is no language (the attempt must be treated as a miss):
    assert agent._language_from_text(text) is None


def test_language_from_text_handles_ollama_list_content_parts():
    # GIVEN Ollama's list-of-parts content shape:
    content = [{"type": "text", "text": "en"}]

    # THEN the text parts are joined and parsed:
    assert agent._language_from_text(content) == "English language"


def test_language_from_text_handles_missing_content():
    # GIVEN a reply that carries neither text nor a tool call:
    assert agent._language_from_text(None) is None


# ---------------------------------------------------------------------------
# _evaluation_from_tool_calls: schema validation of the tool call
# ---------------------------------------------------------------------------


def test_evaluation_from_tool_calls_accepts_valid_args():
    # GIVEN a well-formed tool call:
    response = _tool_call_message(EN_ARGS)

    # THEN the validated schema comes back:
    assert agent._evaluation_from_tool_calls(response) == agent.model_schema(**EN_ARGS)


def test_evaluation_from_tool_calls_accepts_json_string_args():
    # GIVEN args as a JSON string (a defensive branch: LangChain normally
    # decodes them already - simulate a message that still carries the raw
    # string, so the shape is exercised without AIMessage's dict validation):
    import json
    from types import SimpleNamespace
    response = SimpleNamespace(tool_calls=[
        {"name": "model_schema", "id": "call_e", "args": json.dumps(EN_ARGS)},
    ])

    # THEN the args are decoded and validated:
    assert agent._evaluation_from_tool_calls(response) == agent.model_schema(**EN_ARGS)


def test_evaluation_from_tool_calls_rejects_invalid_args():
    # GIVEN args that fail schema validation (bogus language literal):
    response = _tool_call_message({**EN_ARGS, "language": "Klingon"})

    # THEN the call is discarded (None -> the text fallback / next attempt):
    assert agent._evaluation_from_tool_calls(response) is None


def test_evaluation_from_tool_calls_handles_no_tool_calls():
    # GIVEN a plain-text reply (no tool calls at all):
    assert agent._evaluation_from_tool_calls(_text_message("en")) is None


# ---------------------------------------------------------------------------
# evaluator_node: both shapes, retry budget, error path
# ---------------------------------------------------------------------------


def test_evaluator_node_prefers_the_tool_call(monkeypatch):
    # GIVEN a well-behaved model that calls the tool:
    _script(monkeypatch, [_tool_call_message(EN_ARGS)])

    out = agent.evaluator_node({"query": "How do I set up MQTT?"})

    assert out["language"] == "English language"
    assert out["wiki_base"] == agent.settings.wiki.en_base
    assert out["wiki_api"] == agent.settings.wiki.en_search


def test_evaluator_node_falls_back_to_plain_text(monkeypatch):
    # GIVEN the observed local-model behaviour: correct answer, plain text,
    # no tool call:
    fake = _script(monkeypatch, [_text_message("en")])

    out = agent.evaluator_node({"query": "Wie richte ich MQTT ein?"})

    # THEN the text answer is honoured, on the FIRST attempt:
    assert fake.calls == 1
    assert out["language"] == "English language"
    assert out["wiki_base"] == agent.settings.wiki.en_base


def test_evaluator_node_falls_back_to_german_text(monkeypatch):
    # GIVEN a plain-text German-language answer:
    _script(monkeypatch, [_text_message("de")])

    out = agent.evaluator_node({"query": "How do I set up MQTT?"})

    assert out["language"] == "German language"
    assert out["wiki_base"] == agent.settings.wiki.de_base
    assert out["wiki_api"] == agent.settings.wiki.de_search


def test_evaluator_node_retries_until_a_usable_answer(monkeypatch):
    # GIVEN a garbage first attempt and a usable second one:
    fake = _script(monkeypatch, [
        _text_message("I prefer not to answer language questions."),
        _text_message("en"),
    ])

    out = agent.evaluator_node({"query": "How do I set up MQTT?"})

    assert fake.calls == 2
    assert out["language"] == "English language"


def test_evaluator_node_raises_after_the_attempt_budget(monkeypatch):
    # GIVEN three garbage attempts (no tool call, no de/en token):
    fake = FakeEvalLLM([_text_message("I prefer not to answer language questions.")])
    monkeypatch.setattr(agent, "evaluator_client", fake)

    # THEN the error is raised - and exactly one call per attempt (3 total),
    # no more, no less:
    with pytest.raises(RuntimeError, match="did not return a usable result"):
        agent.evaluator_node({"query": "How do I set up MQTT?"})
    assert fake.calls == 3
