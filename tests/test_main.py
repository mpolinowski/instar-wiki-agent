"""Headless smoke tests for the INSTAR wiki Streamlit UI (``main.py``).

These run the real app in-process with ``st.testing.v1.AppTest`` and a **mocked**
``instar_wiki_agent.agent.stream_query``. That lets us exercise the actual UI —
native widgets, the chat turn, live status cues, token streaming, and error
handling — deterministically, with **no Ollama, no network, and no browser**.

The mock is installed by patching ``instar_wiki_agent.agent.stream_query``
*before* ``AppTest`` runs ``main.py``; when ``main.py`` executes
``from instar_wiki_agent.agent import stream_query`` it binds that mock, and the
"assert the assistant message equals the mock's text" checks are self-validating
(they only pass if the mock — not the live agent — is what ran).

Run without pytest::

    .venv/bin/python tests/test_main.py
# or with pytest, if available::
    .venv/bin/python -m pytest tests/test_main.py -q
"""

from __future__ import annotations

import os

import instar_wiki_agent.agent as agent  # imported so the patch below is bound

APP = os.path.join(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
    "src",
    "instar_wiki_agent",
    "main.py",
)

_DEFAULT_TIMEOUT = 25

_MOCK_ANSWER = "Answer part one. part two."


# --------------------------------------------------------------------------- #
# Mock wiring                                                                  #
# --------------------------------------------------------------------------- #

def _patch_stream_ok() -> None:
    def stream(query: str):  # noqa: ANN001  (UI-agnostic stand-in)
        yield ("status", "thinking")
        yield ("status", "search")
        for piece in ("Answer ", "part one. ", "part two."):
            yield ("token", piece)
        yield ("done", _MOCK_ANSWER)

    agent.stream_query = stream


def _patch_stream_error() -> None:
    def stream(query: str):  # noqa: ANN001
        yield ("status", "thinking")
        yield ("error", "boom: simulated failure")
        return

    agent.stream_query = stream


def _run():
    from streamlit.testing.v1 import AppTest

    return AppTest.from_file(APP, default_timeout=_DEFAULT_TIMEOUT).run()


def _roles(at):
    return [m["role"] for m in at.session_state["messages"]]


def _by_role(at, role: str):
    return [m["content"] for m in at.session_state["messages"] if m["role"] == role]


# --------------------------------------------------------------------------- #
# Tests                                                                        #
# --------------------------------------------------------------------------- #

def test_renders_empty_state() -> None:
    _patch_stream_ok()
    at = _run()
    assert not at.exception, [str(e.value) for e in at.exception]
    assert at.title and "INSTAR Wiki" in at.title[0].value
    assert at.chat_input, "expected a native st.chat_input composer"
    assert at.segmented_control, "expected the interface-language toggle"
    assert at.button, "expected the New chat button"
    assert at.session_state["messages"] == []


def test_chat_turn_streams_the_answer() -> None:
    _patch_stream_ok()
    at = _run()
    question = "How do I configure the INSTAR MQTT broker?"
    at.chat_input[0].set_value(question).run()

    assert not at.exception, [str(e.value) for e in at.exception]
    assert _roles(at) == ["user", "assistant"]
    assert _by_role(at, "user") == [question]
    # The streamed text must equal the mock's full answer — proving the
    # two-phase (status → write_stream) handoff reassembles every token.
    assert _by_role(at, "assistant") == [_MOCK_ANSWER]
    # Native chat bubbles rendered for either turn.
    assert len(at.chat_message) >= 2


def test_error_path_is_handled() -> None:
    _patch_stream_error()
    at = _run()
    at.chat_input[0].set_value("hi").run()

    # No crash, and a failed turn must NOT fabricate an assistant answer.
    assert not at.exception, [str(e.value) for e in at.exception]
    assert _roles(at) == ["user"]
    assert _by_role(at, "assistant") == []


def test_new_chat_clears_history() -> None:
    _patch_stream_ok()
    at = _run()
    at.chat_input[0].set_value("first question").run()
    assert len(at.session_state["messages"]) == 2

    at.button(key="clear").click().run()
    assert not at.exception, [str(e.value) for e in at.exception]
    assert at.session_state["messages"] == []


# --------------------------------------------------------------------------- #
# Runner (so pytest isn't required)                                            #
# --------------------------------------------------------------------------- #

if __name__ == "__main__":
    import traceback

    tests = [
        test_renders_empty_state,
        test_chat_turn_streams_the_answer,
        test_error_path_is_handled,
        test_new_chat_clears_history,
    ]
    failures = 0
    for t in tests:
        try:
            t()
        except Exception:
            failures += 1
            print(f"FAIL  {t.__name__}")
            traceback.print_exc()
        else:
            print(f"PASS  {t.__name__}")
    print(f"\n{len(tests) - failures}/{len(tests)} passed")
    raise SystemExit(1 if failures else 0)
