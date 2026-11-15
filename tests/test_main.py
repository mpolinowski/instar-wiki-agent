"""Headless smoke tests for the INSTAR wiki/camera Streamlit UI (``main.py``).

These run the real app in-process with ``st.testing.v1.AppTest`` and a **mocked**
``instar_wiki_agent.agent.stream_query`` / ``resume_query``. That lets us
exercise the actual UI - native widgets, the chat turn, live status cues,
token streaming, the approval panel with its Approve / Reject buttons, and
error handling - deterministically, with **no Ollama, no camera, no network,
and no browser**.

The mocks are installed by patching ``instar_wiki_agent.agent`` module
attributes *before* ``AppTest`` runs ``main.py``; when ``main.py`` executes
``from instar_wiki_agent.agent import stream_query, resume_query`` it binds
those mocks, and the "assert the assistant message equals the mock's text"
checks are self-validating (they only pass if the mocks - not the live agent -
are what ran).

The agent module requires a full environment (camera, wiki EN/DE, LLM). The
``os.environ.setdefault`` block below makes the suite runnable from a bare
clone without a ``.env``; real environment variables (or a ``.env``) always
take precedence.

Run without pytest::

    .venv/bin/python tests/test_main.py
# or with pytest, if available::
    .venv/bin/python -m pytest tests/test_main.py -q
"""

from __future__ import annotations

import os

# --- required configuration (setdefault: never clobber a real value) --------
os.environ.setdefault("INSTAR_DEVICE_URL", "http://127.0.0.1:9")
os.environ.setdefault("INSTAR_DEVICE_USERNAME", "admin")
os.environ.setdefault("INSTAR_DEVICE_PASSWORD", "test-only-not-a-real-password")
os.environ.setdefault("INSTAR_WIKI_BASE_EN", "https://wiki.instar.com/en")
os.environ.setdefault("INSTAR_WIKI_BASE_DE", "https://wiki.instar.com/de")
os.environ.setdefault("INSTAR_SEARCH_EN", "https://search.instar.wiki/wiki_en/_search")
os.environ.setdefault("INSTAR_SEARCH_DE", "https://search.instar.wiki/wiki_de/_search")
os.environ.setdefault("LLM_MODEL", "qwen3.8:latest")
os.environ.setdefault("LLM_BASE_URL", "http://localhost:11434/v1")

import instar_wiki_agent.agent as agent  # imported so the patches below bind


APP = os.path.join(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
    "src",
    "instar_wiki_agent",
    "main.py",
)

_DEFAULT_TIMEOUT = 25

_MOCK_ANSWER = "Answer part one. part two."

_APPROVAL_PAYLOAD = {
    "type": "device_configuration_approval",
    "message": "Review the proposed camera configuration. No changes have been made yet.",
    "plan_id": "a1b2c3d4e5f6",
    "changes": [
        {"command_id": "mdattr", "key": "1", "params": {"enable": "1", "s": "85"}},
    ],
    "expires_in_seconds": 600,
    "pair": "EN",
}

_RESUME_TEXT_APPROVE = "Area 1 is now enabled and the write has been verified."
_RESUME_TEXT_REJECT = "Plan rejected. Nothing was written to the camera."


# --------------------------------------------------------------------------- #
# Mock wiring                                                                  #
# --------------------------------------------------------------------------- #

def _patch_stream_ok() -> None:
    def stream(query: str, thread_id: str | None = None):  # noqa: ANN001 (UI-agnostic stand-in)
        assert thread_id, "the UI must pass a thread id so pauses can be resumed"
        yield ("status", "thinking")
        yield ("status", "search")
        for piece in ("Answer ", "part one. ", "part two."):
            yield ("token", piece)
        yield ("done", _MOCK_ANSWER)

    agent.stream_query = stream


def _patch_stream_error() -> None:
    def stream(query: str, thread_id: str | None = None):  # noqa: ANN001
        yield ("status", "thinking")
        yield ("error", "boom: simulated failure")
        return

    agent.stream_query = stream


def _patch_stream_approval() -> None:
    """The turn ends paused at the approval gate (no answer text yet)."""

    def stream(query: str, thread_id: str | None = None):  # noqa: ANN001
        yield ("status", "thinking")
        yield ("status", "search")
        yield ("approval", _APPROVAL_PAYLOAD)
        return

    agent.stream_query = stream


def _patch_resume(decision: str = "approve") -> None:
    answer = _RESUME_TEXT_APPROVE if decision == "approve" else _RESUME_TEXT_REJECT

    def resume(thread_id: str, decision_sent: str, plan_id: str):  # noqa: ANN001
        assert decision_sent == decision, f"expected {decision!r}, got {decision_sent!r}"
        assert thread_id, "the UI must resume on the same thread as the pause"
        assert plan_id == _APPROVAL_PAYLOAD["plan_id"]
        yield ("status", "executing" if decision_sent == "approve" else "rejecting")
        mid = answer.index(" ")  # split on a word boundary; pieces concat exactly
        for piece in (answer[:mid], answer[mid:]):
            yield ("token", piece)
        yield ("done", answer)
        return

    agent.resume_query = resume


def _run():
    from streamlit.testing.v1 import AppTest

    return AppTest.from_file(APP, default_timeout=_DEFAULT_TIMEOUT).run()


def _roles(at):
    return [m["role"] for m in at.session_state["messages"]]


def _by_role(at, role: str):
    return [m["content"] for m in at.session_state["messages"] if m["role"] == role]


# --------------------------------------------------------------------------- #
# Tests - plain wiki Q&A turns                                                 #
# --------------------------------------------------------------------------- #

def test_renders_empty_state() -> None:
    _patch_stream_ok()
    _patch_resume()
    at = _run()
    assert not at.exception, [str(e.value) for e in at.exception]
    assert at.title and "INSTAR Wiki" in at.title[0].value
    assert at.chat_input, "expected a native st.chat_input composer"
    assert at.segmented_control, "expected the interface-language toggle"
    assert at.button, "expected the New chat button"
    assert at.session_state["messages"] == []
    assert at.session_state["pending_approval"] is None
    assert at.session_state["thread_id"], "expected a checkpoint thread id"


def test_chat_turn_streams_the_answer() -> None:
    _patch_stream_ok()
    _patch_resume()
    at = _run()
    question = "How do I configure the INSTAR MQTT broker?"
    at.chat_input[0].set_value(question).run()

    assert not at.exception, [str(e.value) for e in at.exception]
    assert _roles(at) == ["user", "assistant"]
    assert _by_role(at, "user") == [question]
    # The streamed text must equal the mock's full answer - proving the
    # two-phase (status -> write_stream) handoff reassembles every token.
    assert _by_role(at, "assistant") == [_MOCK_ANSWER]
    # No camera plan was involved.
    assert at.session_state["pending_approval"] is None
    # Native chat bubbles rendered for either turn.
    assert len(at.chat_message) >= 2


def test_error_path_is_handled() -> None:
    _patch_stream_error()
    _patch_resume()
    at = _run()
    at.chat_input[0].set_value("hi").run()

    # No crash, and a failed turn must NOT fabricate an assistant answer.
    assert not at.exception, [str(e.value) for e in at.exception]
    assert _roles(at) == ["user"]
    assert _by_role(at, "assistant") == []


def test_new_chat_clears_history() -> None:
    _patch_stream_ok()
    _patch_resume()
    at = _run()
    at.chat_input[0].set_value("first question").run()
    assert len(at.session_state["messages"]) == 2

    at.button(key="clear").click().run()
    assert not at.exception, [str(e.value) for e in at.exception]
    assert at.session_state["messages"] == []


# --------------------------------------------------------------------------- #
# Tests - the approval gate (camera writes need an explicit decision)         #
# --------------------------------------------------------------------------- #

def test_approval_turn_shows_plan_and_buttons() -> None:
    _patch_stream_approval()
    _patch_resume()
    at = _run()
    at.chat_input[0].set_value("Turn on motion alarm in area 1").run()

    assert not at.exception, [str(e.value) for e in at.exception]
    # The turn ends at the approval gate: user message only, no answer yet.
    assert _roles(at) == ["user"]
    assert _by_role(at, "assistant") == []
    # The plan is parked and the panel rendered with clickable buttons.
    assert at.session_state["pending_approval"] == _APPROVAL_PAYLOAD
    assert at.button(key="approve_plan"), "expected the Approve button"
    assert at.button(key="reject_plan"), "expected the Reject button"


def test_approve_streams_the_resume_result() -> None:
    _patch_stream_approval()
    _patch_resume("approve")
    at = _run()
    at.chat_input[0].set_value("Turn on motion alarm in area 1").run()
    assert at.session_state["pending_approval"] is not None

    at.button(key="approve_plan").click().run()

    assert not at.exception, [str(e.value) for e in at.exception]
    # The consumed plan must be cleared...
    assert at.session_state["pending_approval"] is None
    # ...and the resumed run's stream becomes the assistant message.
    assert _roles(at) == ["user", "assistant"]
    assert _by_role(at, "assistant") == [_RESUME_TEXT_APPROVE]


def test_reject_streams_the_resume_result() -> None:
    _patch_stream_approval()
    _patch_resume("reject")
    at = _run()
    at.chat_input[0].set_value("Turn on motion alarm in area 1").run()
    assert at.session_state["pending_approval"] is not None

    at.button(key="reject_plan").click().run()

    assert not at.exception, [str(e.value) for e in at.exception]
    assert at.session_state["pending_approval"] is None
    assert _roles(at) == ["user", "assistant"]
    assert _by_role(at, "assistant") == [_RESUME_TEXT_REJECT]


def test_new_chat_clears_pending_approval_and_thread() -> None:
    _patch_stream_approval()
    _patch_resume()
    at = _run()
    at.chat_input[0].set_value("Turn on motion alarm in area 1").run()
    assert at.session_state["pending_approval"] is not None

    old_thread = at.session_state["thread_id"]
    at.button(key="clear").click().run()

    assert not at.exception, [str(e.value) for e in at.exception]
    assert at.session_state["messages"] == []
    assert at.session_state["pending_approval"] is None
    # A different chat must not reuse the paused thread.
    assert at.session_state["thread_id"] != old_thread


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
        test_approval_turn_shows_plan_and_buttons,
        test_approve_streams_the_resume_result,
        test_reject_streams_the_resume_result,
        test_new_chat_clears_pending_approval_and_thread,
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
