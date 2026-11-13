"""Phase 7 packaged-app smoke (step 24) — Go/Wails track.

Runs the PRODUCTION-compiled Wails binary (same source, same tags, compiled
with the e2e probe payload embedded) **outside the repo clone, in a clean
shell environment**, and drives one turn per launch through the built-in
``e2e.json`` probe + the CORS capture hook (``tests/smoke_hook.py``):

  * EN      — Ollama up: a full turn must stream ``thinking → search* →
              token+ → done`` (done = Σ tokens, English answer, ≥1
              ``wiki.instar.com`` citation); the app must survive the turn.
  * DE      — Ollama up: same shape, German answer.
  * DOWN    — ``LLM_BASE_URL`` pointed at a dead port: ``thinking → error``
              with the engine's unreachable text, zero tokens, app survives.

Per launch the binary runs with a minimal environment (HOME + display +
PATH + optional LLM override) from a workdir under ``/tmp`` — no repo, no
Node, no Python on its side; the child-process check asserts nothing it
spawns is node/python. (The box has no second login account — root and
kentaro only, no passwordless sudo — so "clean user account" is executed as
"clean environment + fresh shell outside the clone", the closest executable
equivalent; the binary's self-containedness is proven by ``ldd``.)

Hygiene (learned the hard way — a stale, never-killed app instance re-fires
the probe on webview reload, and a killed agent's webkit children can outlive
it with capture POSTs still queued, contaminating whatever hook is live):
* every case's smoke binary embeds a capture URL tagged with its own case
  (``…/en/events``), and that case's hook admits **only** its own tag — any
  cross-case or stale-binary POST is 403'd and recorded as a DENY line, so
  a case's event file can only ever hold its own probe's events;
* each case gets its own hook process and its own outdir;
* before a case, any surviving agent binary and its webkit children are
  reaped (SIGTERM → SIGKILL, liveness-verified);
* after a case, the app's webkit descendants are reaped and verified gone
  before the hook is stopped.

Budget (distinct from the assertions): live cases get ``LIVE_TIMEOUT_S``
(5400 s) of wall time to reach a terminal event — sized off the slowest
*measured* legitimate turn on this box (EN: 1021 s headless, ~40 min
packaged; DE re-run: consumed a 2400 s budget without a terminal after
3 searches), not off a guess: qwen3.8 is a thinking model whose
``reasoning`` phase emits **no** wire events, on a 95 W power-capped GPU
at ~16 T/s. The structural checkers (shape, terminal-last, done==Σ tokens,
language, citation, down-case zero-tokens) are unchanged.

Evidence is saved to ``tests/reference_transcripts/smoke_go_<date>.txt``
(committed, like the A/B transcripts); the raw per-case event files stay in
``tests/ab_artifacts/go_phase7/<case>/`` (gitignored).

Usage:
    .venv/bin/python tests/smoke_packaged_go.py          # all three cases
    .venv/bin/python tests/smoke_packaged_go.py down     # one case, labelled
"""

from __future__ import annotations

import json
import os
import re
import shutil
import signal
import subprocess
import sys
import time
from datetime import date
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
GO_DIR = REPO / "src" / "instar-wiki-agent-go"
DIST = GO_DIR / "frontend" / "dist"
SMOKE_BIN = GO_DIR / "build" / "bin" / "instar-wiki-agent-smoke"
HOOK_PORT = 8931
RUN_SANDBOX = Path("/tmp/opencode/smoke-go")
ART_DIR = REPO / "tests" / "ab_artifacts" / "go_phase7"
# Per-live-case time budget (an allowance, not an assertion). Sized off
# MEASURED turns on this box, not a guess:
#   - EN, headless ab_parity driver (2026-11-12): `done` in 1021 s,
#     structurally perfect (5 searches / 642 tokens / 3 citations).
#   - EN, packaged (2026-11-12): full turn ~40 min — landed inside a 2400 s
#     budget, near its edge.
#   - DE, packaged (2026-11-12): the evaluator's CoT ran past the parity-
#     frozen 600 s non-streaming deadline (thinking → error, terminal).
#   - DE, packaged re-run (2026-11-13): evaluator passed, ReAct loop did
#     3 searches, then the turn consumed the ENTIRE 2400 s budget with no
#     terminal (thinking + 3×search, zero tokens at the deadline).
# Why turns are this long: qwen3.8 is a thinking model — its SSE
# `reasoning` phase emits no wire events at all (the UI sits on "Thinking"
# the whole time) — and this box's GPU is a 95 W power-capped SKU
# (~16 T/s measured; nvidia-smi: Default Power Limit 95 W / Max 130 W).
# 5400 s ≈ 2.25× the slowest observed legitimate turn (2400 s consumed),
# still a fence: a genuinely stuck turn is declared dead at the deadline.
# The structural checkers are untouched — this is wall-clock allowance for
# the box, not a loosened assertion.
LIVE_TIMEOUT_S = 5400
DOWN_TIMEOUT_S = 60

EN_WORDS = re.compile(
    r"\b(the|and|you|your|with|set|to|use|this|that|is|are|can|should|into|from|when)\b", re.I
)
DE_WORDS = re.compile(
    r"\b(sie|und|mit|auf|den|dem|der|einen|eine|ist|unter|auch|kann|wird|werden|dass|diese)\b", re.I
)
CITATION = "wiki.instar.com"

CASES = [
    ("en", "How do I configure the INSTAR MQTT broker?", {}),
    ("de", "Wie richte ich den INSTAR MQTT-Broker ein?", {}),
    ("down", "How do I configure the INSTAR MQTT broker?",
             {"LLM_BASE_URL": "http://127.0.0.1:9"}),
]

# /proc/<pid>/comm values of every agent binary this repo can produce.
# Match by comm name, never by command-line regex (a pkill -f pattern can
# match the tool's own shell wrapper — the Phase 4 lesson).
AGENT_COMMS = {
    "instar-wiki-agent",
    "instar-wiki-agent-smoke",
    "instar-wiki-agent-go",
    "instar-wiki-agent-go-dev-linux-amd64",
}


def clean_env(extra: dict) -> dict:
    """The minimal environment a fresh shell would give the binary."""
    env = {
        "HOME": os.environ.get("HOME", ""),
        "PATH": "/usr/local/bin:/usr/bin:/bin",
        "LANG": "C.UTF-8",
    }
    for key in ("WAYLAND_DISPLAY", "DISPLAY", "XDG_RUNTIME_DIR", "XDG_SESSION_TYPE"):
        if os.environ.get(key):
            env[key] = os.environ[key]
    env.update(extra)
    return env


def build_smoke_binary(case: str, q: str) -> None:
    """Embed this case's e2e.json into a production-flags go build."""
    DIST.mkdir(parents=True, exist_ok=True)
    # Per-case tag in the capture URL: this case's hook admits only
    # ``/<case>/events``, so a stale binary (retired ``/events``) or a
    # surviving sibling webview is refused — cross-case contamination is a
    # 403 with a DENY log line, not a luck-of-scheduling question.
    capture = f"http://127.0.0.1:{HOOK_PORT}/{case.lower()}/events"
    (DIST / "e2e.json").write_text(
        json.dumps({"q": q, "capture": capture}), encoding="utf-8"
    )
    # `wails build`'s production mode compiles with tags production +
    # webkit2_41 (see base.go: OutputType tag + UserTags + "production");
    # the Wails app core only builds with one of dev/production selected
    # (app_default_unix.go is a deliberate error stub without them), so
    # both are required here — webkit2_41 alone boots into that stub.
    env = dict(os.environ, GOPROXY="https://goproxy.cn,direct", PATH=os.environ.get("PATH", ""))
    subprocess.run(
        ["go", "build", "-tags", "production,webkit2_41", "-o", str(SMOKE_BIN), "."],
        cwd=GO_DIR, env=env, check=True,
        stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
    )


def read_events(case_dir: Path) -> list[dict]:
    p = case_dir / "events.jsonl"
    if not p.exists():
        return []
    out = []
    for line in p.read_text(encoding="utf-8").splitlines():
        if line.strip():
            out.append(json.loads(line))
    return out


def terminal_index(events: list[dict]) -> int | None:
    for i, e in enumerate(events):
        if e.get("kind") in ("done", "error", "approval"):
            return i
    return None


def wait_for_terminal(case_dir: Path, timeout: int) -> list[dict]:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        events = read_events(case_dir)
        if terminal_index(events) is not None:
            time.sleep(2.0)  # drain: the terminal must be the LAST line
            return read_events(case_dir)
        time.sleep(1.0)
    return read_events(case_dir)


def check_stream(case: str, events: list[dict], german: bool) -> list[str]:
    problems: list[str] = []
    if not events:
        return [f"[{case}] no events captured at all"]
    if events[0] != {"kind": "status", "code": "thinking"}:
        problems.append(f"[{case}] first event is not status/thinking: {events[0]!r}")
    ti = terminal_index(events)
    if ti is None:
        problems.append(f"[{case}] no terminal event within the budget")
        return problems
    if ti != len(events) - 1:
        problems.append(f"[{case}] terminal event is not the LAST event (idx {ti}/{len(events)})")
    terminal = events[ti]
    if case == "down":
        if terminal["kind"] != "error":
            problems.append(f"[{case}] terminal is {terminal['kind']!r}, expected error")
        elif "unreachable" not in terminal.get("text", ""):
            problems.append(f"[{case}] error text lacks the unreachable marker: {terminal.get('text','')[:120]!r}")
        if any(e["kind"] == "token" for e in events):
            problems.append(f"[{case}] tokens appeared on the down path")
        return problems

    if terminal["kind"] != "done":
        problems.append(f"[{case}] terminal is {terminal['kind']!r}, expected done")
        return problems
    first_token = next((i for i, e in enumerate(events) if e["kind"] == "token"), None)
    before = events[:first_token] if first_token is not None else events
    if not any(e["kind"] == "status" and e.get("code") == "search" for e in before):
        problems.append(f"[{case}] no status/search before the first token")
    tokens = [e["text"] for e in events if e["kind"] == "token"]
    if not tokens:
        problems.append(f"[{case}] done terminal with zero tokens")
    elif terminal.get("text") != "".join(tokens):
        problems.append(f"[{case}] done text != Σ tokens")
    answer = terminal.get("text", "")
    if not answer.strip():
        problems.append(f"[{case}] empty answer")
    if german and not (DE_WORDS.search(answer) or any(c in answer for c in "äöüßÄÖÜ")):
        problems.append(f"[{case}] DE question but answer does not read German: {answer[:100]!r}")
    if not german and not EN_WORDS.search(answer):
        problems.append(f"[{case}] EN question but answer does not read English: {answer[:100]!r}")
    if answer.lower().count(CITATION) < 1:
        problems.append(f"[{case}] no '{CITATION}' citation in the answer")
    return problems


def child_kinds(pid: int) -> set[str]:
    try:
        out = subprocess.run(["pgrep", "-P", str(pid)], capture_output=True, text=True).stdout
    except Exception:
        return set()
    kinds = set()
    for cpid in out.split():
        try:
            comm = Path(f"/proc/{cpid}/comm").read_text().strip()
            kinds.add(comm.lower())
        except Exception:
            pass
    return kinds


def find_agent_pids() -> list[int]:
    pids = []
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            comm = (entry / "comm").read_text().strip()
        except OSError:
            continue
        if comm in AGENT_COMMS:
            pids.append(int(entry.name))
    return sorted(pids)


def _ppid(pid: int) -> int:
    try:
        for line in Path(f"/proc/{pid}/status").read_text(encoding="utf-8").splitlines():
            if line.startswith("PPid:"):
                return int(line.split()[1])
    except (OSError, IndexError, ValueError):
        pass
    return 0


def _comm_lower(pid: int) -> str:
    try:
        return Path(f"/proc/{pid}/comm").read_text(encoding="utf-8").strip().lower()
    except OSError:
        return ""


def _webkit_descendants(agent_pids: list[int]) -> set[int]:
    """WebKit children/grandchildren of the given agent pids — and only those.

    A killed agent's webkit processes can outlive it (WebKitGTK spawns
    them as independent processes), and a webview with queued capture POSTs
    can still land them in whatever hook is listening. Scoped strictly to
    descendants of *these* agents so an unrelated webkit app of the user's
    is never touched.
    """
    if not agent_pids:
        return set()
    known: set[int] = set()
    for entry in Path("/proc").iterdir():
        if entry.name.isdigit():
            known.add(int(entry.name))
    children: dict[int, list[int]] = {}
    for p in sorted(known):
        parent = _ppid(p)
        if parent:
            children.setdefault(parent, []).append(p)

    descended: set[int] = set()
    queue = [p for p in agent_pids if p in known]
    while queue:
        for c in children.get(queue.pop(), []):
            if c not in descended and c not in agent_pids:
                descended.add(c)
                queue.append(c)
    return {p for p in descended if _comm_lower(p).startswith(("webkit", "webview"))}


def kill_strays() -> list[int]:
    """Reap leftover agent binaries and their webkit children (verified).

    A surviving app instance is not just a resource leak: its probe keeps
    a live capture queue, and a stale webview that reloads re-fires a turn
    that lands in whatever hook is listening — corrupting a case.
    """
    pids = find_agent_pids()
    if not pids:
        return []
    webkit = sorted(_webkit_descendants(pids))  # snapshot before the kill
    for pid in pids:
        try:
            os.kill(pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
    time.sleep(2.0)
    for pid in pids + webkit:
        try:
            os.kill(pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
    time.sleep(1.0)
    leftovers = find_agent_pids() or _pids_alive(webkit)
    if leftovers:
        raise RuntimeError(
            f"could not reap stray agent processes or their webkit children: {leftovers}"
        )
    return pids + webkit


def _pids_alive(pids: list[int]) -> list[int]:
    alive: list[int] = []
    for p in pids:
        try:
            os.kill(p, 0)
            alive.append(p)
        except (ProcessLookupError, PermissionError):
            pass
    return alive


def reap_webkit_orphans(agent_pids: list[int]) -> list[int]:
    """Kill the webkit children of agents we already tore down, verified.

    Complements ``kill_strays``: that one runs before a case (and skips
    webkit children when the agents are already gone); this one closes the
    window *after* teardown, while this case's hook is still the last
    listener on the port.
    """
    orphans = sorted(_webkit_descendants(agent_pids))
    if not orphans:
        return []
    for pid in orphans:
        try:
            os.kill(pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
    time.sleep(1.0)
    for pid in orphans:
        try:
            os.kill(pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
    time.sleep(0.5)
    still = _pids_alive(orphans)
    if still:
        raise RuntimeError(f"webkit children of our torn-down agent survived: {still}")
    return orphans


def start_hook(case: str, case_dir: Path) -> subprocess.Popen:
    log_path = case_dir / "hook.stderr"
    hook = subprocess.Popen(
        [sys.executable, str(REPO / "tests" / "smoke_hook.py"),
         str(HOOK_PORT), str(case_dir), case],
        stdout=subprocess.DEVNULL, stderr=log_path.open("ab", buffering=0),
    )
    time.sleep(1.0)
    if hook.poll() is not None:
        detail = log_path.read_text(errors="replace").strip()
        hook.kill()
        hook.wait()
        raise RuntimeError(
            f"capture hook failed to start (port {HOOK_PORT} busy?): {detail}"
        )
    return hook


def stop_hook(hook: subprocess.Popen) -> None:
    hook.terminate()
    try:
        hook.wait(timeout=5)
    except subprocess.TimeoutExpired:
        hook.kill()
        hook.wait(timeout=5)


def run_case(case: str, question: str, extra_env: dict) -> tuple[list[str], dict]:
    evidence: dict = {}
    case_dir = ART_DIR / case
    case_dir.mkdir(parents=True, exist_ok=True)
    for name in ("events.jsonl", "access.log"):
        (case_dir / name).unlink(missing_ok=True)

    evidence["strays_reaped_before_case"] = kill_strays()

    hook = start_hook(case, case_dir)
    try:
        build_smoke_binary(case, question)
        workdir = RUN_SANDBOX / case
        workdir.mkdir(parents=True, exist_ok=True)
        env = clean_env(extra_env)

        proc = subprocess.Popen(
            [str(SMOKE_BIN)], cwd=workdir, env=env,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
        )
        evidence["launch"] = {
            "binary": str(SMOKE_BIN),
            "cwd (fresh, outside repo)": str(workdir),
            "env": {k: v for k, v in sorted(env.items())},
        }
        problems: list[str] = []
        try:
            deadline = time.monotonic() + (DOWN_TIMEOUT_S if case == "down" else LIVE_TIMEOUT_S)
            while time.monotonic() < deadline:
                if terminal_index(read_events(case_dir)) is not None:
                    break
                if proc.poll() is not None:
                    break
                time.sleep(1.0)
            events = wait_for_terminal(case_dir, 10)
            # Survive-check BEFORE we kill the app ourselves.
            alive_after = proc.poll() is None
            kids = child_kinds(proc.pid) if alive_after else set()
            stdout = stderr = ""
            if proc.poll() is not None:  # exited on its own during the turn
                stdout, stderr = proc.communicate(timeout=5)
            else:  # expected end of case: tear it down, then confirm the death
                proc.send_signal(signal.SIGTERM)
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=5)
            if proc.poll() is None:
                problems.append(f"[{case}] app would not terminate even on SIGKILL — state unknown")
        finally:
            if proc.poll() is None:  # safety net on any early return
                proc.kill()
                proc.wait(timeout=5)

        evidence["app_alive_after_turn"] = alive_after
        evidence["child_process_kinds"] = sorted(kids)
        evidence["app_exit_code"] = proc.returncode if proc.returncode is not None else None
        evidence["app_stdout_tail"] = (stdout or "").strip()[-400:]
        evidence["app_stderr_tail"] = (stderr or "").strip()[-400:]
        evidence["hook_requests"] = _request_tally(case_dir)

        if not alive_after:
            problems.append(
                f"[{case}] app EXITED on its own (rc={proc.returncode}) — zero-crash violated; "
                f"stderr: {evidence['app_stderr_tail']!r}"
            )
        if any(k in ("node", "python", "python3", "bun", "deno") for k in kids):
            problems.append(f"[{case}] spawned a JS/Python runtime: {kids}")
        problems += check_stream(case, events, german=(case == "de"))
        evidence["events"] = events
        evidence["problems"] = problems
        return problems, evidence
    finally:
        # No webview may outlive its case: a killed agent's webkit children
        # can keep a capture queue alive and fire into whatever hook starts
        # next. Reap + verify them before this hook goes down.
        try:
            reap_webkit_orphans([proc.pid])
        except NameError:  # Popen never completed → nothing to reap
            pass
        stop_hook(hook)


def _request_tally(case_dir: Path) -> str:
    p = case_dir / "access.log"
    if not p.exists():
        return "0 requests"
    lines = [l for l in p.read_text(encoding="utf-8").splitlines() if l.strip()]
    posts = sum(1 for l in lines if l.startswith("POST"))
    return f"{len(lines)} requests ({posts} POSTs)"


def render_case(case: str, question: str, evidence: dict, problems: list[str]) -> str:
    out = [
        f"== SMOKE CASE {case.upper()}: {question} ==",
        f"  stray cleanup: pids {evidence.get('strays_reaped_before_case') or '(none)'} "
        f"(agent binaries + their webkit children, reaped before launch)",
        f"  launch cwd : {evidence['launch']['cwd (fresh, outside repo)']}",
        "  env        : " + ", ".join(f"{k}={v}" for k, v in evidence["launch"]["env"].items()),
        f"  alive?     : {evidence['app_alive_after_turn']} "
        f"(after our teardown exit code {evidence['app_exit_code']})",
        f"  children   : {evidence['child_process_kinds'] or '(none)'}",
        f"  hook saw   : {evidence.get('hook_requests', 'n/a')}",
        f"  events     : {len(evidence['events'])}",
        "  event stream:",
    ]
    for i, e in enumerate(evidence["events"], 1):
        text = e.get("text") or ""
        shown = text[:200] + ("…" if len(text) > 200 else "")
        line = {k: v for k, v in e.items() if not (k == "text" and len(text) > 200)}
        if "text" not in line and e.get("text"):
            line["text"] = shown
        out.append(f"    {i}. {json.dumps(line, ensure_ascii=False)}")
    out.append("  assertions : " + ("PASS" if not problems else "FAIL"))
    out += [f"    - {p}" for p in problems]
    out.append("")
    return "\n".join(out)


def main() -> int:
    only = sys.argv[1].strip().lower() if len(sys.argv) > 1 else None
    if only and only not in {c[0] for c in CASES}:
        sys.exit(f"unknown case '{only}' (use: en | de | down)")

    if shutil.which("go") is None:
        sys.exit("go not on PATH — cannot compile the smoke build")

    ART_DIR.mkdir(parents=True, exist_ok=True)
    RUN_SANDBOX.mkdir(parents=True, exist_ok=True)
    transcript = REPO / "tests" / "reference_transcripts" / f"smoke_go_{date.today().isoformat()}.txt"

    header = [
        "=" * 72,
        "INSTAR wiki agent — packaged-app smoke (Go track, Phase 7, step 24)",
        f"Date:      {date.today().isoformat()}",
        "Binary    : production-flags compile (tags production,webkit2_41) + embedded e2e probe",
        "Launch    : outside the repo clone, clean env, one turn per launch; one hook per case,\n"
        "             capture admitted by per-case path tag (cross-case/stale probes are 403 + DENY-logged)",
        "Ollama    : local Ollama qwen3.8:latest (up cases); "
                    "down case = LLM_BASE_URL dead port 127.0.0.1:9",
        "Note      : box has no second login account — 'clean account' executed "
                    "as clean env + fresh shell",
        "=" * 72,
        "",
    ]
    if transcript.exists() and only:
        with transcript.open("a", encoding="utf-8") as fh:
            fh.write("\n" + "\n".join(["=" * 72, f"RE-RUN ({only.upper()})", "=" * 72, ""]))
    else:
        transcript.write_text("\n".join(header), encoding="utf-8")

    all_problems: list[str] = []
    sections: list[str] = []
    for case, question, extra_env in CASES:
        if only and case != only:
            continue
        print(f"→ {case.upper()}  {question}")
        problems, evidence = run_case(case, question, extra_env)
        sections.append(render_case(case, question, evidence, problems))
        all_problems += problems
        print(f"  {'PASS' if not problems else 'FAIL ' + '; '.join(problems[:2])}")

    # Self-containedness evidence, once (against whichever smoke build is current).
    self_contained = subprocess.run(
        ["ldd", str(SMOKE_BIN)], capture_output=True, text=True
    ).stdout
    missing = [l for l in self_contained.splitlines() if "not found" in l]
    verdict_line = (
        "ldd: all shared objects resolved (self-contained; needs only system "
        "WebKitGTK/GTK libs)"
        if not missing else "ldd MISSING: " + "; ".join(missing)
    )
    sections.append(f"  self-containedness: {verdict_line}\n")

    scopes = only.upper() if only else ", ".join(c[0].upper() for c in CASES)
    if all_problems:
        verdict = "== SMOKE VERDICT: FAIL ==\n" + "\n".join(f"  - {p}" for p in all_problems)
    else:
        verdict = (
            "== SMOKE VERDICT: PASS ==\n"
            f"  cases: {scopes}\n"
            "  shape / search-before-tokens / terminal last / done==Σ tokens / language /\n"
            "  ≥1 wiki.instar.com citation / down case thinking→error — all matched;\n"
            "  app launched outside the clone in a clean env and survived every turn"
        )
    with transcript.open("a", encoding="utf-8") as fh:
        fh.write("\n" + "\n".join(sections) + "\n" + verdict + "\n")
    print()
    print(verdict)
    print(f"transcript: {transcript}")
    return 1 if all_problems else 0


if __name__ == "__main__":
    sys.exit(main())
