"""INSTAR wiki ReAct agent.

Package layout:

* :mod:`instar_wiki_agent.agent` — all the agent logic: the language-detecting
  evaluator node, the ReAct ``agent``/``tool`` loop, the wiki search/scrape
  tools, the compiled LangGraph, and the ``run_query`` / ``stream_query`` API.
* :mod:`instar_wiki_agent.main` — the Streamlit front-end (a ChatGPT-style
  dark chat UI) that only imports :func:`instar_wiki_agent.agent.stream_query`.

The ``instar-wiki-agent`` console command is a thin launcher for the UI.
You can also start it directly with::

    streamlit run src/instar_wiki_agent/main.py
"""

from __future__ import annotations

__all__ = ["main"]


def main() -> None:
    """Start the Streamlit user interface.

    Kept deliberately tiny: the real front-end lives in ``main.py`` and the
    agent in ``agent.py``. This just launches the UI so ``instar-wiki-agent``
    opens it with one command.
    """
    import os
    import subprocess
    import sys

    here = os.path.dirname(os.path.abspath(__file__))
    script = os.path.join(here, "main.py")
    cmd = [sys.executable, "-m", "streamlit", "run", script]
    print(f"Launching INSTAR Wiki Agent UI → {script}")
    try:
        subprocess.run(cmd, check=False)
    except FileNotFoundError as exc:
        sys.exit(f"Could not start the UI ({exc}). Is `streamlit` installed?")


if __name__ == "__main__":
    main()
