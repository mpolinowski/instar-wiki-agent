"""Streamlit front-end for the INSTAR wiki agent.

This module is **presentation only**. Every bit of agent logic (the
language-detecting evaluator node, the ReAct ``agent``/``tool`` loop, the wiki
search/scrape tools and the compiled LangGraph) lives in
:mod:`instar_wiki_agent.agent`; the only thing this file imports from it is
:func:`instar_wiki_agent.agent.stream_query`.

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

The page uses Material Symbols icons instead of emoji, and the dark look comes
from ``.streamlit/config.toml`` rather than inline CSS.

There is an English / German **interface** toggle — it only switches the
on-screen labels. Which language the *answer* is written in is decided
independently by the agent's evaluator node, based on the language of the
user's question.
"""

from __future__ import annotations

import streamlit as st

from instar_wiki_agent.agent import stream_query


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
            "the official INSTAR Wiki and cited with their URLs."
        ),
        "placeholder": (
            "Type your question here, e.g. 'How do I configure the INSTAR MQTT Broker?'"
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
    },
    "de": {
        "title": "INSTAR Wiki",
        "subtitle": (
            "Stelle alles rund um INSTAR Kameras. Antworten werden live aus dem "
            "offiziellen INSTAR-Wiki geholt und mit ihren URLs zitiert."
        ),
        "placeholder": (
            "Gib hier deine Frage ein, z. B. 'Wie konfiguriere ich den INSTAR MQTT Broker?'"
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
t = STRINGS[st.session_state.lang]


# --------------------------------------------------------------------------- #
# Helpers                                                                      #
# --------------------------------------------------------------------------- #

def lang_options(code: str) -> str:
    """Human label for a UI language code (used by the segmented control)."""
    return "English" if code == "en" else "German"


def token_stream(events, first_token: str):
    """Adapt the agent's ``(kind, payload)`` event stream for ``st.write_stream``.

    ``st.write_stream`` renders string chunks only, but ``stream_query`` yields
    a mix of ``("status", …)``, ``("token", …)`` and a terminal event. All the
    status hints ("thinking", "search") precede every token by design — the
    evaluator runs first, then the search rounds, then the final answer streams
    — so by the time a generator is handed to ``st.write_stream`` the only
    events worth surfacing are ``token`` (plus the terminal ``done``/``error``).

    ``first_token`` is the first answer token already pulled in the preceding
    "thinking" phase; the rest are resumed from the same, partially-consumed
    ``events`` generator, so nothing is dropped and nothing is duplicated.
    """
    yield first_token
    for kind, payload in events:
        if kind == "token":
            yield payload
        elif kind == "error":
            # A mid-stream failure: stop cleanly rather than crash the page.
            return
        # "done" and any late "status": nothing to display — the answer has
        # already ended (or is finishing over the wire).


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
        st.session_state.messages = []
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
        events = stream_query(q)

        # Phase A — surface the agent's status hints ("thinking", "search") live
        # in the compact expander, up to the first answer token.
        status = st.status(f":shimmer[{t['thinking']}]", type="compact")
        first_token = None
        error = None
        for kind, payload in events:
            if kind == "status":
                status.update(label=f":shimmer[{t.get(payload, payload)}]")
            elif kind == "token":
                first_token = payload
                break
            elif kind == "error":
                error = payload
                break

        if error is not None:
            status.update(label=f"{t['error_prefix']}{error}", state="error")
        elif first_token is not None:
            status.update(label=t["thought"], state="complete")
        else:
            # The run finished without producing any answer text.
            status.update(label=t["no_response"], state="complete")

        # Phase B — stream the already-started answer token-by-token.
        if first_token is not None:
            response = st.write_stream(token_stream(events, first_token))
            if response:
                st.session_state.messages.append({"role": "assistant", "content": response})
