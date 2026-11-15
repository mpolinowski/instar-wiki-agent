"""A/B live parity — Phase 6, step 22 (go_migration.md; plan §4.3 mirror).

The GO-track twin of ``tests/ab_parity.py`` (the Rust harness). Runs the same
fixed questions through BOTH the Python and the Go engine, live against the
real Ollama model and the production wiki search:

  * Python — ``instar_wiki_agent.agent.stream_query`` (in-process)
  * Go     — the ``go build -o build/bin/ab_parity ./cmd/ab_parity`` driver
             over the real ``core.RunStream`` engine

Per-side assertions are identical to the Rust harness (``tests/e2e_live.py``
protocol checks, then the cross-checks the plan requires):

  * shape      ``status* → token+ → exactly one terminal event, last``
  * first      the first event is ``status/thinking``; a ``status/search``
               is seen before any token
  * terminal   ``done`` (never ``error``) on both sides
  * payload    the ``done`` text equals the concatenation of all tokens
  * answer     non-empty and language-matched to the question
               (EN question → English, DE question → German)
  * citations  at least one ``wiki.instar.com`` reference per side

Both the Python side and the Go driver emit the SAME canonical wire form —
``{"type":… , "code"?:… , "text"?:…}`` — so the checker below is byte-for-byte
the same as the Rust harness's, and the transcript's event stream is diffable
line-for-line across all three implementations.

The full event streams are written to ``tests/reference_transcripts/ab_go_<date>.txt``
(one transcript, both languages, both sides). The ``ab_go_`` prefix keeps this
record from clobbering the Rust track's ``ab_<date>.txt``.

One deliberate harness behavior (mirrors the Rust harness): if the local model
drops the required evaluator tool call, ``stream_query`` can crash; such a
failure is retried here up to ``PYTHON_ATTEMPTS`` times — exactly the Rust/Go
engine's own 3-attempt evaluator budget — and every attempt is recorded so the
record stays honest.

Usage:
    .venv/bin/python tests/ab_parity_go.py          # both pairs, fresh file
    .venv/bin/python tests/ab_parity_go.py de       # one pair, appends a
                                                     # clearly-labelled re-run

First build the Go driver:
    cd src/instar-wiki-agent-go && GOPROXY=https://goproxy.cn,direct \\
        go build -o build/bin/ab_parity ./cmd/ab_parity

Needs Ollama running locally and outbound HTTPS to ``search.instar.wiki``.
Live turns take ~1–5 minutes each, so allow several minutes per side.
"""

from __future__ import annotations

import json
import os
import re
import subprocess
import sys
import time
import uuid
from dataclasses import dataclass, field
from datetime import date
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
GO_BIN = REPO / "src/instar-wiki-agent-go/build/bin/ab_parity"
GO_TIMEOUT_S = 3600

# The EN question is ``e2e_live.py``'s own default; the DE one is its German
# counterpart (routes the evaluator to the ``wiki_de`` endpoint).
QUESTIONS: list[tuple[str, str]] = [
    ("en", "How do I configure the INSTAR MQTT broker?"),
    ("de", "Wie richte ich den INSTAR MQTT-Broker ein?"),
]

# Mirrors the engine's evaluator retry budget (EVALUATOR_MAX_ATTEMPTS = 3,
# core/agent.go evaluator + the Rust track's core/agent.rs).
PYTHON_ATTEMPTS = 3

# Function words that mark a prose answer as that language. German "the"
# does not exist and English "ist"/"den"/"und" are not English words, so
# the two vocabularies are effectively disjoint for this purpose.
DE_WORDS = re.compile(r"\b(sie|und|mit|auf|den|dem|der|einen|eine|ist|unter|auch|kann|wird|werden|dass|diese)\b", re.I)
EN_WORDS = re.compile(r"\b(the|and|you|your|with|set|to|use|this|that|is|are|can|should|into|from|when)\b", re.I)
CITATION = "wiki.instar.com"


@dataclass
class SideResult:
    side: str  # "python" | "go"
    question: str
    events: list[dict] = field(default_factory=list)
    elapsed: float = 0.0
    harness_error: str | None = None  # crash/timeout/bad exit — captured, not raised


@dataclass
class Attempt:
    result: SideResult
    answer: str
    terminal: str
    issues: list[str] = field(default_factory=list)

    @property
    def ok(self) -> bool:
        return self.terminal == "done" and not self.issues


def run_python(question: str) -> SideResult:
    from instar_wiki_agent.agent import stream_query  # in-process, live

    events: list[dict] = []
    t0 = time.monotonic()
    try:
        # Fresh thread per attempt: without this, every attempt in one harness
        # run stacks onto the shared fallback thread ("instar-wiki-agent") and
        # the LangGraph checkpointer replays the previous attempt's full
        # conversation (question, tool calls, wiki results) into the next one.
        # A DE attempt inheriting an EN Q&A makes the model answer directly.
        # Go is immune — each attempt is a fresh process — so a per-attempt
        # thread id keeps both sides semantically equal.
        for kind, payload in stream_query(question, thread_id=str(uuid.uuid4())):
            if kind == "status":  # wire form: {"type":"status","code":…}
                events.append({"type": "status", "code": payload})
            else:  # token / done / error all carry the text payload
                events.append({"type": kind, "text": payload})
    except Exception as exc:  # a generator crash IS the failure; capture it
        return SideResult("python", question, events, time.monotonic() - t0, f"exception: {exc!r}")
    return SideResult("python", question, events, time.monotonic() - t0, None)


def run_go(question: str) -> SideResult:
    # Inherit the .env that config.py already loaded into os.environ, so the
    # Go binary targets the exact same LLM endpoint + wiki endpoints as the
    # Python side (single config source of truth).
    t0 = time.monotonic()
    try:
        proc = subprocess.run(
            [str(GO_BIN), question], capture_output=True, text=True,
            timeout=GO_TIMEOUT_S, env=dict(os.environ),
        )
    except subprocess.TimeoutExpired:
        return SideResult("go", question, [], time.monotonic() - t0, f"timeout after {GO_TIMEOUT_S}s")
    events: list[dict] = []
    for line in proc.stdout.splitlines():
        line = line.strip()
        if line:
            events.append(json.loads(line))
    harness_error = None
    if proc.returncode != 0:
        harness_error = f"exit {proc.returncode}: {proc.stderr.strip()[:400]}"
    return SideResult("go", question, events, time.monotonic() - t0, harness_error)


def check_side(result: SideResult, german: bool, problems: list[str]) -> tuple[str, str]:
    """Validate one attempt's event stream. Returns ``(answer, terminal_type)``."""
    ev = result.events
    label = f"[{result.side}] "
    if result.harness_error:
        problems.append(f"{label}{result.harness_error}")
    if not ev:
        problems.append(f"{label}no events at all")
        return "", "none"

    # -- shape: status* → token+ → one terminal, last --------------------
    if ev[0] != {"type": "status", "code": "thinking"}:
        problems.append(f"{label}first event is not status/thinking: {ev[0]!r}")
    first_token = next((i for i, e in enumerate(ev) if e["type"] == "token"), None)
    before_tokens = ev[:first_token] if first_token is not None else ev
    if not any(e["type"] == "status" and e.get("code") == "search" for e in before_tokens):
        problems.append(f"{label}no status/search event before the first token")

    terminals = [e for e in ev if e["type"] in ("done", "error")]
    if len(terminals) != 1:
        problems.append(f"{label}expected exactly one terminal event, got {len(terminals)}")
        return "", "none"
    if ev[-1] is not terminals[0]:
        problems.append(f"{label}terminal event is not the LAST event: {ev[-1]!r}")

    terminal_type = terminals[0]["type"]
    if terminal_type != "done":
        problems.append(f"{label}terminal event is '{terminal_type}': {terminals[0]!r}")
        return "", terminal_type

    # -- payload ---------------------------------------------------------
    tokens = [e["text"] for e in ev if e["type"] == "token"]
    if not tokens:
        problems.append(f"{label}done terminal but zero token events")
        return "", terminal_type
    if terminals[0].get("text") != "".join(tokens):
        problems.append(f"{label}done text != concatenation of token events")
    return terminals[0]["text"], terminal_type


def check_answer(german: bool, answer: str, side: str, problems: list[str]) -> None:
    label = f"[{side}] "
    if not answer.strip():
        problems.append(f"{label}answer is empty")
        return
    if german and not (DE_WORDS.search(answer) or any(c in answer for c in "äöüßÄÖÜ")):
        problems.append(f"{label}DE question but answer does not read German: {answer[:120]!r}…")
    if not german and not EN_WORDS.search(answer):
        problems.append(f"{label}EN question but answer does not read English: {answer[:120]!r}…")
    if answer.lower().count(CITATION) < 1:
        problems.append(f"{label}no '{CITATION}' citation in answer")


def run_python_attempts(question: str, german: bool) -> list[Attempt]:
    attempts: list[Attempt] = []
    for n in range(1, PYTHON_ATTEMPTS + 1):
        print(f"  [python] attempt {n}/{PYTHON_ATTEMPTS} …")
        result = run_python(question)
        issues: list[str] = []
        answer, terminal = check_side(result, german, issues)
        check_answer(german, answer, "python", issues)
        attempts.append(Attempt(result, answer, terminal, issues))
        note = "; ".join(issues[:2]) if issues else "ok"
        print(f"  [python] terminal={terminal} ({len(result.events)} events, {result.elapsed:.1f} s) — {note}")
        if attempts[-1].ok:
            break
    return attempts


def select(attempts: list[Attempt]) -> Attempt:
    """The success to report on, or the last (failed) attempt if none."""
    for attempt in reversed(attempts):
        if attempt.ok:
            return attempt
    return attempts[-1]


def render_section(lang: str, question: str, py_attempts: list[Attempt],
                   selected: Attempt, go: SideResult) -> tuple[str, list[str]]:
    """Render the transcript section. Returns ``(text, cross_probs)``."""
    cross: list[str] = []
    go_issues: list[str] = []
    go_answer, go_terminal = check_side(go, lang == "de", go_issues)
    check_answer(lang == "de", go_answer, "go", go_issues)

    out = [f"== Q ({lang.upper()}): {question} ==", ""]

    def side_block(result: SideResult, answer: str, terminal: str, title: str) -> list[str]:
        rows = [f"--- {title} ({result.elapsed:.1f} s) — terminal: {terminal} ---"]
        if result.harness_error:
            rows.append(f"    harness: {result.harness_error}")
        rows.append("    event stream:")
        for i, e in enumerate(result.events, 1):
            rows.append(f"      {i}. {json.dumps(e, ensure_ascii=False)}")
        rows.append("    answer:")
        for line in (answer.splitlines() or ["(empty)"]):
            rows.append(f"      {line}")
        rows.append("")
        return rows

    if len(py_attempts) > 1:
        out.append("    python attempts "
                   "(no evaluator retry in the reference — the harness retries, as the Go engine does):")
        for i, att in enumerate(py_attempts, 1):
            used = " (used)" if att is selected else " (recorded, not used)"
            detail = f" — {'; '.join(att.issues[:1])}" if att.issues else ""
            out.append(f"      #{i} terminal={att.terminal} in {att.result.elapsed:.1f}s{detail}{used}")
        out.append("")
    out += side_block(selected.result, selected.answer, selected.terminal, "python")
    out += side_block(go, go_answer, go_terminal, "go")

    def cites(a: str) -> int:
        return a.lower().count(CITATION)

    py_terminal = selected.terminal
    if py_terminal != go_terminal:
        cross.append(f"terminals differ: python={py_terminal} go={go_terminal}")
    out += [
        "    cross-check:",
        f"      terminal:      python={py_terminal}  go={go_terminal}",
        f"      answer chars:  python={len(selected.answer)}  go={len(go_answer)}",
        f"      citations:     python={cites(selected.answer)}  go={cites(go_answer)}  (want ≥1 both)",
        "",
    ]
    return "\n".join(out), cross + go_issues + (selected.issues if not selected.ok else [])


def main() -> int:
    only = None
    if len(sys.argv) > 1:
        only = sys.argv[1].strip().lower()
        if only not in dict(QUESTIONS):
            sys.exit(f"unknown pair '{only}' (use: en | de)")

    if not GO_BIN.exists():
        sys.exit(f"refusing to run: {GO_BIN} not found — build it first "
                 f"(cd src/instar-wiki-agent-go && GOPROXY=https://goproxy.cn,direct "
                 f"go build -o build/bin/ab_parity ./cmd/ab_parity)")

    questions = [qs for qs in QUESTIONS if only in (None, qs[0])]
    scope = ", ".join(q[0].upper() for q in questions)
    problems: list[str] = []
    timings: list[str] = []

    header = [
        "=" * 72,
        "INSTAR wiki agent — A/B parity transcript (Go track, Phase 6, step 22)",
        f"Date:      {date.today().isoformat()}",
        "Sides:     Python stream_query  vs  Go core.RunStream (ab_parity bin)",
        "Ollama:    http://localhost:11434/v1, model qwen3.8:latest (both sides)",
        "Search:    https://search.instar.wiki (production, both sides)",
        "=" * 72,
        "",
    ]
    out_dir = REPO / "tests" / "reference_transcripts"
    out_dir.mkdir(parents=True, exist_ok=True)
    path = out_dir / f"ab_go_{date.today().isoformat()}.txt"

    # Incremental writes: the header goes in BEFORE the first run, and every
    # completed pair is appended the moment it renders — a crash mid-run can
    # never again lose finished work.
    if only:  # a re-run: append a clearly-labelled block to the existing record
        reheader = [
            "=" * 72,
            f"RE-RUN ({scope}) — {date.today().isoformat()}, appended after the initial run",
            "=" * 72,
            "",
        ]
        with path.open("a", encoding="utf-8") as fh:
            fh.write("\n" + "\n".join(reheader))
    else:  # a full run: fresh file, header first
        path.write_text("\n".join(header), encoding="utf-8")

    for lang, question in questions:
        print(f"→ {lang.upper()}  {question}")
        attempts = run_python_attempts(question, lang == "de")
        selected = select(attempts)
        print("  [go]     running …")
        go = run_go(question)
        print(f"  [go]     {len(go.events)} events in {go.elapsed:.1f} s")
        section, probs = render_section(lang, question, attempts, selected, go)
        problems.extend(probs)
        with path.open("a", encoding="utf-8") as fh:
            fh.write("\n" + section)
        timings.append(
            f"{lang.upper()}: python {'ok' if selected.ok else 'FAILED'} "
            f"({selected.result.elapsed:.1f} s, {len(selected.answer)} chars)"
            f" / go ({go.elapsed:.1f} s, {len(go.events)} events)")

    verdict_title = "RE-RUN VERDICT" if only else "VERDICT"
    if problems:
        verdict = [f"== {verdict_title}: FAIL ==", *[f"  - {p}" for p in problems], ""]
        failed = True
    else:
        verdict = [f"== {verdict_title}: PASS ==",
                   f"  pairs checked: {scope}",
                   *timings,
                   "  shape / first-status / search-before-tokens / terminal=done / token payload,",
                   "  non-empty language-matched answers, ≥1 wiki.instar.com citation",
                   "  — matched on BOTH sides for ALL pairs", ""]
        failed = False

    with path.open("a", encoding="utf-8") as fh:
        fh.write("\n" + "\n".join(verdict))

    print()
    if failed:
        print(f"A/B PARITY FAIL ({scope}):")
        for p in problems:
            print(f"  - {p}")
    else:
        print(f"A/B PARITY PASS ({scope}): shape, terminal, payload, language, citations all match.")
    print(f"transcript: {path}")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
