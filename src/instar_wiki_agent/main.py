"""Streamlit front-end for the INSTAR wiki + camera agent.

This module is **presentation only**. Every bit of agent logic (the
language-detecting evaluator node, the ReAct ``agent``/``tool`` loop, the wiki
search/scrape tools, the camera tools, the approval gate and the compiled
LangGraph) lives in :mod:`instar_wiki_agent.agent`; the only things this file
imports from it are :func:`instar_wiki_agent.agent.stream_query` and
:func:`instar_wiki_agent.agent.resume_query`.

Run it with::

    streamlit run src/instar_wiki_agent/main.py

The UI is a ChatGPT-style conversational clone built entirely from native
Streamlit primitives (no hand-rolled HTML/CSS):

* chat history is shown with ``st.chat_message`` (native avatars + layout),
* the composer is a bottom-pinned ``st.chat_input`` whose ``submit_mode=
  "disable"`` keeps the input from being interrupted while an answer streams,
* the answer streams in token-by-token with ``st.write_stream``,
* the "thinking / searching" cue is a compact ``st.status`` expander whose
  label shimmers while work is running and flips to a done label when it ends.

Device writes are gated behind an explicit approval: when the agent pauses
with a proposed configuration, the plan is rendered as its own panel with
Approve / Reject buttons (``key="approve_plan"`` / ``key="reject_plan"``).
The model usually narrates the plan as a normal answer first and the graph
pauses only afterwards, so the late ``approval`` event is captured out of the
token stream (``agent.stream_answer_tokens``) and the panel is rendered right
after the streamed text. Clicking a button clears the pending plan and streams
the resumed run as the next assistant message.

The page uses Material Symbols icons instead of emoji, and the dark look comes
from ``.streamlit/config.toml`` rather than inline CSS.

There is an English / German **interface** toggle — it only switches the
on-screen labels. Which language the *answer* is written in is decided
independently by the agent's evaluator node, based on the language of the
user's question.
"""

from __future__ import annotations

import uuid
from collections.abc import Iterator

import streamlit as st

from instar_wiki_agent.agent import resume_query, stream_answer_tokens, stream_query
from instar_wiki_agent.commands import format_change_lines


# --------------------------------------------------------------------------- #
# Page config (must be the first Streamlit command)                            #
# --------------------------------------------------------------------------- #

st.set_page_config(
    page_title="INSTAR Wiki Agent",
    page_icon=":material/videocam:",
    layout="centered",
    initial_sidebar_state="collapsed",
)


# --------------------------------------------------------------------------- #
# Localized interface strings. NOTE: cosmetic only — the reply language is     #
# chosen independently by the agent's evaluator node from the question's       #
# language.                                                                    #
# --------------------------------------------------------------------------- #

STRINGS = {
    "en": {
        "title": "INSTAR Wiki",
        "subtitle": (
            "Ask anything about INSTAR cameras. Answers are pulled live from "
            "the official INSTAR Wiki and cited with their URLs. You can also "
            "inspect or change settings on your own camera — every change "
            "needs your approval first."
        ),
        "placeholder": (
            "Type your question here, e.g. 'How do I configure the INSTAR MQTT Broker?'"
            " or 'Turn on motion area 1'"
        ),
        "thinking": "Thinking",
        "search": "Searching the wiki",
        "thought": "Thought",
        "interface_language": "Interface language",
        "language_note": (
            "Menus only — the answer always follows the language of your question."
        ),
        "error_prefix": "Something went wrong: ",
        "no_response": "The agent returned no answer.",
        "new_chat": "New chat",
        "try_asking": "Try asking:",
        "suggestions": [
            "How do I configure the INSTAR MQTT Broker?",
            "Which ONVIF profile do INSTAR cameras support?",
            "What PoE power do INSTAR cameras draw?",
        ],
        # Approval panel (device writes)
        "approval_title": "Approve these camera changes?",
        "approval_hint": "Nothing has been written to the camera yet.",
        "approval_ready": "Plan ready for your approval",
        "approve": "Approve & apply",
        "reject": "Reject",
        "executing": "Applying the approved changes...",
        "rejecting": "Cancelling the plan. No changes will be made.",
        "expires": "This approval expires in {seconds} seconds.",
    },
    "de": {
        "title": "INSTAR Wiki",
        "subtitle": (
            "Stelle alles rund um INSTAR Kameras. Antworten werden live aus dem "
            "offiziellen INSTAR-Wiki geholt und mit ihren URLs zitiert. Du kannst "
            "auch Einstellungen deiner eigenen Kamera prüfen oder ändern — jede "
            "Änderung braucht erst deine Genehmigung."
        ),
        "placeholder": (
            "Gib hier deine Frage ein, z. B. 'Wie konfiguriere ich den INSTAR MQTT "
            "Broker?' oder 'Schalte Bewegungsfläche 1 ein'"
        ),
        "thinking": "Denke nach",
        "search": "Durchsuche das Wiki",
        "thought": "Nachgedacht",
        "interface_language": "Oberflächensprache",
        "language_note": (
            "Betrifft nur die Menüs — die Antwort richtet sich immer nach der "
            "Sprache deiner Frage."
        ),
        "error_prefix": "Etwas ist schiefgelaufen: ",
        "no_response": "Der Agent hat keine Antwort zurückgegeben.",
        "new_chat": "Neuer Chat",
        "try_asking": "Probiere:",
        "suggestions": [
            "Wie konfiguriere ich den INSTAR MQTT Broker?",
            "Welches ONVIF-Profil unterstützen INSTAR Kameras?",
            "Welche PoE-Leistung ziehen INSTAR Kameras?",
        ],
        "approval_title": "Diese Kameraveränderungen genehmigen?",
        "approval_hint": "Es wurde noch nichts auf die Kamera geschrieben.",
        "approval_ready": "Plan bereit zur Genehmigung",
        "approve": "Genehmigen & anwenden",
        "reject": "Ablehnen",
        "executing": "Genehmigte Änderungen werden angewendet...",
        "rejecting": "Plan wird verworfen. Es werden keine Änderungen vorgenommen.",
        "expires": "Diese Genehmigung läuft in {seconds} Sekunden ab.",
    },
}

UI_CODES = ("en", "de")


# --------------------------------------------------------------------------- #
# Session state — initialized once, in one clear place                         #
# --------------------------------------------------------------------------- #

if "messages" not in st.session_state:
    st.session_state.messages = []  # list of {"role", "content"}
st.session_state.setdefault("lang", "en")
if st.session_state.lang not in UI_CODES:
    st.session_state.lang = "en"
# One checkpoint thread per local chat: the agent pauses/resumes per thread.
st.session_state.setdefault("thread_id", uuid.uuid4().hex)
# The camera plan awaiting the user's Approve/Reject decision (or None).
st.session_state.setdefault("pending_approval", None)
t = STRINGS[st.session_state.lang]


# --------------------------------------------------------------------------- #
# Helpers                                                                      #
# --------------------------------------------------------------------------- #

def lang_options(code: str) -> str:
    """Human label for a UI language code (used by the segmented control)."""
    return "English" if code == "en" else "German"


def _resume_answer(
    plan_id: str, decision: str, sink: dict
) -> Iterator[str]:
    """Stream the resumed run's answer tokens for ``st.write_stream``.

    Terminal events are recorded in ``sink`` (see ``stream_answer_tokens``);
    in particular a resumed run can pause again on a NEW plan (``sink``
    gains ``"approval"``), which the caller renders as a fresh panel.
    """
    yield from stream_answer_tokens(
        resume_query(st.session_state.thread_id, decision, plan_id),
        None,
        sink,
    )


def _render_approval_panel(t: dict[str, str]) -> bool:
    """Render the pending camera plan with Approve / Reject buttons.

    Called on every run in which a plan is still pending (top of the page, so
    it survives page reloads), and immediately when the turn that produced the
    plan ends. If the user clicked a button in this run, the decision is
    consumed: the pending plan is cleared and the resumed run is streamed as
    the next assistant message. Returns True when a decision was processed.
    """
    approval = st.session_state.pending_approval
    if not isinstance(approval, dict) or not approval.get("plan_id"):
        return False
    plan_id = str(approval["plan_id"])

    with st.chat_message("assistant"):
        st.markdown(f"**{t['approval_title']}**")
        st.caption(t["approval_hint"])
        changes = approval.get("changes") or []
        st.code("\n".join(format_change_lines(changes)), language=None)
        st.caption(t["expires"].format(seconds=approval.get("expires_in_seconds", "?")))
        col_approve, col_reject = st.columns(2)
        approve_clicked = col_approve.button(
            f":material/thumbs_up: {t['approve']}",
            key="approve_plan",
            type="primary",
            use_container_width=True,
        )
        reject_clicked = col_reject.button(
            f":material/thumbs_down: {t['reject']}",
            key="reject_plan",
            type="secondary",
            use_container_width=True,
        )
        if not (approve_clicked or reject_clicked):
            return False
        decision = "approve" if approve_clicked else "reject"
        st.caption(t["executing"] if decision == "approve" else t["rejecting"])

    # The decision is consumed here exactly once.
    st.session_state.pending_approval = None
    sink: dict = {}
    with st.chat_message("assistant"):
        response = st.write_stream(_resume_answer(plan_id, decision, sink))
    if sink.get("error") is not None:
        st.error(f"{t['error_prefix']}{sink['error']}")
    elif response:
        st.session_state.messages.append({"role": "assistant", "content": response})
    if sink.get("approval") is not None:
        # The resumed run paused on a NEW plan (the model re-proposed after
        # the decision): park it and render its panel for the replacement.
        st.session_state.pending_approval = sink["approval"]
        _render_approval_panel(t)
    return True


# --------------------------------------------------------------------------- #
# Header                                                                       #
# --------------------------------------------------------------------------- #

st.title(f":material/videocam: {t['title']}")
st.caption(t["subtitle"])


# Interface-language toggle + new-chat, on one responsive row; the note below.
with st.container(horizontal=True, vertical_alignment="bottom"):
    st.segmented_control(
        label=f":material/translate: {t['interface_language']}",
        options=list(UI_CODES),
        format_func=lang_options,
        key="lang",  # value seeded via session_state above (avoids the default/state warning)
    )
    if st.button(f":material/refresh: {t['new_chat']}", key="clear", type="secondary"):
        # A fresh chat also drops any pending approval and starts a new
        # checkpoint thread, so threads never share state across chats.
        st.session_state.messages = []
        st.session_state.pending_approval = None
        st.session_state.thread_id = uuid.uuid4().hex
        st.rerun()
st.caption(t["language_note"])

# Re-sync the localised strings in case the toggle just changed above.
t = STRINGS.get(st.session_state.lang, STRINGS["en"])


# --------------------------------------------------------------------------- #
# Conversation history (native chat bubbles)                                   #
# --------------------------------------------------------------------------- #

for message in st.session_state.messages:
    with st.chat_message(message["role"]):
        st.write(message["content"])


# A plan awaiting approval renders with live Approve / Reject buttons in every
# run (surviving page reloads); the turn handler below re-renders it right away
# when it first appears, so it is never left dangling without its buttons.
if st.session_state.pending_approval:
    _render_approval_panel(t)


# Composer. Bottom-pinned; disabled while a response is streaming so the stream
# is never interrupted. A suggestion pill can also become the first prompt.
prompt = st.chat_input(t["placeholder"], submit_mode="disable")
if not st.session_state.messages:
    _slot = st.empty()
    selected = _slot.pills(t["try_asking"], t["suggestions"], label_visibility="collapsed")
    if selected:
        prompt = selected
        _slot.empty()


# --------------------------------------------------------------------------- #
# Turn handler: show the user's message, then run the agent                    #
# --------------------------------------------------------------------------- #

if prompt and prompt.strip():
    q = prompt.strip()

    # 1. The user's turn, above any reply.
    st.session_state.messages.append({"role": "user", "content": q})
    with st.chat_message("user"):
        st.write(q)

    # 2. The assistant's turn: a compact "thinking / searching" cue that shimmers
    #    live as the agent works, then the answer streamed in above the composer.
    with st.chat_message("assistant"):
        events = stream_query(q, thread_id=st.session_state.thread_id)

        # Phase A — surface the agent's status hints ("thinking", "search") live
        # in the compact expander, up to the first answer token (or until the
        # run pauses for an approval decision, or fails).
        status = st.status(f":shimmer[{t['thinking']}]", type="compact")
        first_token = None
        error = None
        approval = None
        for kind, payload in events:
            if kind == "status":
                status.update(label=f":shimmer[{t.get(payload, payload)}]")
            elif kind == "token":
                first_token = payload
                break
            elif kind == "error":
                error = payload
                break
            elif kind == "approval":
                approval = payload
                break

        if error is not None:
            status.update(label=f"{t['error_prefix']}{error}", state="error")
        elif approval is not None:
            # The run paused with a camera plan: no answer text yet. Park the
            # plan for the decision and render its panel with the buttons.
            status.update(label=t["approval_ready"], state="complete")
            st.session_state.pending_approval = approval
            _render_approval_panel(t)
        elif first_token is not None:
            status.update(label=t["thought"], state="complete")
        else:
            # The run finished without producing any answer text.
            status.update(label=t["no_response"], state="complete")

        # Phase B — stream the already-started answer token-by-token. The turn
        # may STILL pause for approval after these tokens (the model narrates
        # the plan first, the graph pauses after), so capture the late
        # terminal event in ``sink`` and act on it once the stream is done.
        if first_token is not None:
            sink: dict = {}
            response = st.write_stream(
                stream_answer_tokens(events, first_token, sink)
            )
            if response:
                st.session_state.messages.append({"role": "assistant", "content": response})
            if sink.get("error") is not None:
                st.error(f"{t['error_prefix']}{sink['error']}")
            if sink.get("approval") is not None:
                # The run paused with a camera plan after the narration: park
                # it and render the panel with its Approve / Reject buttons.
                st.session_state.pending_approval = sink["approval"]
                _render_approval_panel(t)
