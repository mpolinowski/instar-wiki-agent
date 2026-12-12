"""Tests for the wiki agent's camera layer (commands, camera, approval, actor).

Camera-touching tests are read-only by construction: the graph-flow tests run
against a scripted fake LLM plus a fake camera that records every request, so
no write can ever reach a real device. The last test performs one real
read-only GET against the configured camera and skips gracefully when it is
not reachable.

The agent module requires the full environment (camera, wiki EN/DE, LLM); the
``os.environ.setdefault`` block below keeps the suite runnable from a bare
clone without a ``.env``. Real environment values (or a ``.env``) always win.

The setdefault block must come AFTER loading the project ``.env``; otherwise
the fallbacks below would clobber the real configuration and the live camera
test could never see the device (load_dotenv never overrides pre-set values).
Importing the config module is enough to trigger that load — importing the
agent module here would build ``Settings`` eagerly and break bare-clone runs.

Run with pytest::

    .venv/bin/python -m pytest tests/test_camera.py -q
"""

from __future__ import annotations

import os

# Load the project .env FIRST, so the setdefault fallbacks below only fill in
# what a real .env does not provide (see the docstring above). Importing the
# config module triggers load_dotenv without eagerly building Settings.
import instar_wiki_agent.config  # noqa: F401,E402  (side effect: load_dotenv)

# --- required configuration (setdefault: never clobbers a real value) -------
os.environ.setdefault("INSTAR_DEVICE_URL", "http://127.0.0.1:9")
os.environ.setdefault("INSTAR_DEVICE_USERNAME", "admin")
os.environ.setdefault("INSTAR_DEVICE_PASSWORD", "test-only-not-a-real-password")
os.environ.setdefault("INSTAR_WIKI_BASE_EN", "https://wiki.instar.com/en")
os.environ.setdefault("INSTAR_WIKI_BASE_DE", "https://wiki.instar.com/de")
os.environ.setdefault("INSTAR_SEARCH_EN", "https://search.instar.wiki/wiki_en/_search")
os.environ.setdefault("INSTAR_SEARCH_DE", "https://search.instar.wiki/wiki_de/_search")
os.environ.setdefault("LLM_MODEL", "qwen3.8:latest")
os.environ.setdefault("LLM_BASE_URL", "http://localhost:11434/v1")

import json
import time

import pytest
from langchain_core.messages import HumanMessage
from langgraph.types import Command
from pydantic import ValidationError

import instar_wiki_agent.agent as agent
from instar_wiki_agent import camera as camera_mod
from instar_wiki_agent import commands as C
from instar_wiki_agent.config import DeviceConfig, LLMConfig, Settings, WikiConfig


# ---------------------------------------------------------------------------
# Fixture data shaped like the real camera's getmdattr response
# ---------------------------------------------------------------------------

AREA_GEOMETRY = {
    1: {"x": "0", "y": "0", "w": "960", "h": "1080",
        "polyX": "0,960,960,0", "polyY": "0,0,1080,1080"},
    2: {"x": "960", "y": "0", "w": "960", "h": "1080",
        "polyX": "960,1920,1920,960", "polyY": "0,0,1080,1080"},
    3: {"x": "1920", "y": "0", "w": "960", "h": "1080",
        "polyX": "1920,2880,2880,1920", "polyY": "0,0,1080,1080"},
    4: {"x": "2880", "y": "0", "w": "960", "h": "1080",
        "polyX": "2880,3840,3840,2880", "polyY": "0,0,1080,1080"},
    5: {"x": "0", "y": "1080", "w": "960", "h": "1080",
        "polyX": "0,960,960,0", "polyY": "1080,1080,2160,2160"},
    6: {"x": "960", "y": "1080", "w": "960", "h": "1080",
        "polyX": "960,1920,1920,960", "polyY": "1080,1080,2160,2160"},
    7: {"x": "1920", "y": "1080", "w": "960", "h": "1080",
        "polyX": "1920,2880,2880,1920", "polyY": "1080,1080,2160,2160"},
    8: {"x": "2880", "y": "1080", "w": "960", "h": "1080",
        "polyX": "2880,3840,3840,2880", "polyY": "1080,1080,2160,2160"},
}


def make_mdattr_body(enables: dict[int, str]) -> str:
    """Build a getmdattr body with one field per line (the real wire format)."""
    lines = ['cmd="getmdattr";']
    for area in range(1, 9):
        geom = AREA_GEOMETRY[area]
        lines.append(f'enable[{area}]="{enables[area]}";')
        lines.append(f'rect[{area}]="1";')
        lines.append(f's[{area}]="80";')
        lines.append(f'x[{area}]="{geom["x"]}";')
        lines.append(f'y[{area}]="{geom["y"]}";')
        lines.append(f'w[{area}]="{geom["w"]}";')
        lines.append(f'h[{area}]="{geom["h"]}";')
        lines.append(f'polyX[{area}]="{geom["polyX"]}";')
        lines.append(f'polyY[{area}]="{geom["polyY"]}";')
        lines.append(f'name[{area}]="";')
    lines.append('response="200";')
    return "\n".join(lines)


ALL_DISABLED = make_mdattr_body({n: "0" for n in range(1, 9)})
AREA1_ENABLED = make_mdattr_body(
    {n: ("1" if n == 1 else "0") for n in range(1, 9)}
)

OD_DISABLED = 'cmd="getodattr";\nenable="0";\nresponse="200";\n'
OD_ENABLED = 'cmd="getodattr";\nenable="1";\nresponse="200";\n'


def make_settings() -> Settings:
    """A self-contained Settings object: no .env, no network needed."""
    return Settings(
        device=DeviceConfig(
            base_url="http://127.0.0.1:9",
            username="admin",
            password="test-password",
        ),
        wiki=WikiConfig(
            en_base="https://wiki.instar.com/en",
            de_base="https://wiki.instar.com/de",
            en_search="https://search.instar.wiki/wiki_en/_search",
            de_search="https://search.instar.wiki/wiki_de/_search",
        ),
        llm=LLMConfig(model="test-model", base_url="http://localhost:11434/v1"),
    )


class FakeDevice:
    """Stands in for the camera. Records every request it receives.

    ``bodies`` maps a GET cgi name to a ``(before, after)`` pair of response
    bodies: the first two reads return ``before`` (investigate + actor's
    current-state read) and the third returns ``after`` (read-back verify).
    """

    def __init__(self, bodies: dict[str, tuple[str, str]]):
        self.bodies = bodies
        self.calls: list[dict] = []
        self._counts: dict[str, int] = {}

    def __call__(self, settings, path: str, params: dict) -> str:
        self.calls.append({"path": path, "params": dict(params)})
        cmd = params.get("cmd", "")
        if cmd in self.bodies:
            n = self._counts.get(cmd, 0) + 1
            self._counts[cmd] = n
            before, after = self.bodies[cmd]
            return before if n <= 2 else after
        return 'response="200";'

    @property
    def reads(self) -> list[dict]:
        return [c for c in self.calls if c["params"].get("cmd", "").startswith("get")]

    @property
    def writes(self) -> list[dict]:
        return [c for c in self.calls if c["params"].get("cmd", "").startswith("set")]

    def calls_for(self, cmd: str) -> list[dict]:
        return [c for c in self.calls if c["params"].get("cmd") == cmd]


def config_for(thread_id: str) -> dict:
    return {"configurable": {"thread_id": thread_id}}


# ---------------------------------------------------------------------------
# Parsers: flat, integer-indexed, and string-indexed (section) shapes
# ---------------------------------------------------------------------------


def test_parse_group_parses_all_areas_and_ignores_response_line():
    parsed = camera_mod.parse_group(ALL_DISABLED)

    assert sorted(parsed) == [str(n) for n in range(1, 9)]
    area1 = parsed["1"]
    assert area1["enable"] == "0"
    assert area1["rect"] == "1"
    assert area1["s"] == "80"
    assert area1["x"] == "0"
    assert area1["y"] == "0"
    assert area1["w"] == "960"
    assert area1["h"] == "1080"
    assert area1["polyX"] == "0,960,960,0"
    assert area1["polyY"] == "0,0,1080,1080"
    assert area1["name"] == ""
    # response="200" must not be picked up as an area entry
    assert "response" not in area1


def test_parse_flat_extracts_fields_and_ignores_indexed_lines():
    body = 'cmd="getodattr";\nenable="0";\nresponse="200";\n'
    parsed = camera_mod.parse_flat(body)

    assert parsed["enable"] == "0"
    assert "cmd" in parsed and "response" in parsed
    # an indexed line must not be folded into the flat map
    body2 = 'enable="1";\nenable[2]="0";\n'
    assert camera_mod.parse_flat(body2) == {"enable": "1"}


def test_parse_group_handles_string_sections():
    body = (
        'cmd="getsdaction";\n'
        "enable['snap']=\"0\";\n"
        "interval['snap']=\"15\";\n"
        "enable['rec']=\"1\";\n"
        "interval['rec']=\"0\";\n"
        'response="200";\n'
    )
    parsed = camera_mod.parse_group(body)

    assert parsed["snap"] == {"enable": "0", "interval": "15"}
    assert parsed["rec"] == {"enable": "1", "interval": "0"}
    assert "response" not in parsed


# ---------------------------------------------------------------------------
# validate_changes: happy + rejection paths (registry is the source of truth)
# ---------------------------------------------------------------------------


def test_validate_changes_accepts_a_valid_enable_change():
    valid = C.validate_changes([
        {"command_id": "mdattr", "key": 3, "params": {"enable": "0"}}
    ])
    assert valid == [
        {"command_id": "mdattr", "key": "3", "params": {"enable": "0"}}
    ]


def test_validate_changes_accepts_a_flat_command_change():
    valid = C.validate_changes([
        {"command_id": "odattr", "params": {"enable": "1"}}
    ])
    assert valid == [
        {"command_id": "odattr", "key": None, "params": {"enable": "1"}}
    ]


def test_validate_changes_accepts_a_section_command_change():
    week = "P" * 96
    valid = C.validate_changes([
        {"command_id": "scheduleex", "key": "planrec",
         "params": {"week0": week}}
    ])
    assert valid == [
        {"command_id": "scheduleex", "key": "planrec", "params": {"week0": week}}
    ]


@pytest.mark.parametrize("bad_changes,error_fragment", [
    # out-of-range area key
    ([{"command_id": "mdattr", "key": 9, "params": {"enable": "0"}}], "must be 1..8"),
    # unsupported field
    ([{"command_id": "odattr", "params": {"sensitivity": "50"}}], "unsupported field"),
    # a polygon field with the wrong number of coordinates
    ([{"command_id": "mdattr", "key": 1, "params": {"polyX": "0,0,1"}}], "comma-separated"),
    # a value outside its deterministic range
    ([{"command_id": "mdattr", "key": 1, "params": {"s": "150"}}], "1..100"),
    # a toggle given a non-boolean value
    ([{"command_id": "mdattr", "key": 1, "params": {"enable": "2"}}], "0 or 1"),
    # a schedule slot with the wrong length
    ([{"command_id": "scheduleex", "key": "planrec", "params": {"week0": "P" * 90}}], "96"),
    # section command with an unknown ename
    ([{"command_id": "scheduleex", "key": "bogus", "params": {"week0": "P" * 96}}], "ename"),
    # an empty params object
    ([{"command_id": "mdattr", "key": 1, "params": {}}], "at least one param"),
    # a group command missing its required key
    ([{"command_id": "mdattr", "params": {"enable": "0"}}], "missing required key"),
    # a command that is not in the registry at all
    ([{"command_id": "set_firmware", "key": 1, "params": {"enable": "0"}}], "not allowed"),
    # the same area proposed twice in one plan
    ([{"command_id": "mdattr", "key": 2, "params": {"enable": "0"}},
      {"command_id": "mdattr", "key": 2, "params": {"s": "10"}}], "duplicate"),
    # the same flat command proposed twice (fields belong in ONE entry)
    ([{"command_id": "alarmattr", "params": {"linkperson": "1"}},
      {"command_id": "alarmattr", "params": {"armed": "1"}}], "duplicate"),
    # not a list at all
    ("not a list", "JSON array"),
])
def test_validate_changes_rejects_invalid_input(bad_changes, error_fragment):
    with pytest.raises(ValueError, match=error_fragment):
        C.validate_changes(bad_changes)


def test_validate_changes_accepts_multiple_fields_in_one_flat_entry():
    # several fields of one command belong in a single entry's "params"
    valid = C.validate_changes([
        {"command_id": "odattr", "params": {"enable": "1"}},
        {"command_id": "alarmattr", "params": {"linkperson": "1", "armed": "1"}},
    ])
    assert valid == [
        {"command_id": "odattr", "key": None, "params": {"enable": "1"}},
        {"command_id": "alarmattr", "key": None,
         "params": {"linkperson": "1", "armed": "1"}},
    ]


def test_validate_changes_rejects_bool_values():
    # bool passes isinstance(x, int) in Python, so it must be rejected
    # explicitly: JSON true would otherwise validate as "True".
    with pytest.raises(ValueError, match="number or string"):
        C.validate_changes([
            {"command_id": "odattr", "params": {"enable": True}}
        ])


def test_validate_changes_rejects_a_flat_command_that_carries_a_key():
    # flat commands have no key; passing one is a scope mistake
    with pytest.raises(ValueError, match="flat command"):
        C.validate_changes([
            {"command_id": "odattr", "key": 1, "params": {"enable": "1"}}
        ])


# ---------------------------------------------------------------------------
# _build_write: full field set, merged with the current state (group + flat)
# ---------------------------------------------------------------------------


def test_build_write_merges_overrides_over_current_state():
    command = C.COMMANDS_BY_ID["mdattr"]
    current = camera_mod.parse_group(ALL_DISABLED)["1"]

    params = camera_mod._build_write(command, "1", current, {"enable": "1"})

    assert params == {
        "cmd": "setmdattr",
        "area": "1",
        "enable": "1",  # override applied
        "rect": "1",    # kept from current state
        "s": "80",
        "x": "0",
        "y": "0",
        "w": "960",
        "h": "1080",
        "polyX": "0,960,960,0",
        "polyY": "0,0,1080,1080",
        "name": "",
    }


def test_build_write_for_flat_command_omits_the_key():
    command = C.COMMANDS_BY_ID["odattr"]
    current = {"enable": "0"}

    params = camera_mod._build_write(command, None, current, {"enable": "1"})

    assert params == {"cmd": "setodattr", "enable": "1"}
    assert "key" not in params  # flat commands carry no section key


def test_validate_key_rejects_out_of_range_area():
    command = C.COMMANDS_BY_ID["mdattr"]
    with pytest.raises(ValueError, match="1..8"):
        command.validate_key(9)


def test_validate_key_accepts_valid_area_and_label():
    assert C.COMMANDS_BY_ID["mdattr"].validate_key("1") == "1"
    assert C.COMMANDS_BY_ID["sdaction"].validate_key("snap") == "snap"


def test_build_write_for_group_requires_a_key():
    # group commands must always be written for a specific key
    command = C.COMMANDS_BY_ID["mdattr"]
    with pytest.raises(ValueError, match="missing its key"):
        camera_mod._build_write(command, None, {"enable": "0"}, {"enable": "0"})


# ---------------------------------------------------------------------------
# Device guard rails: URL validation, CGI path, empty-response handling
# ---------------------------------------------------------------------------


def test_device_url_rejects_embedded_credentials():
    with pytest.raises(ValidationError, match="credentials"):
        DeviceConfig(
            base_url="http://user:pass@192.168.2.224",
            username="admin",
            password="x",
        )


def test_device_url_rejects_path_and_query():
    with pytest.raises(ValidationError, match="path"):
        DeviceConfig(
            base_url="http://192.168.2.224/param.cgi?cmd=x",
            username="admin",
            password="x",
        )


def test_device_request_rejects_bad_cgi_path():
    settings = make_settings()
    with pytest.raises(ValueError, match="Invalid CGI path"):
        camera_mod._device_request(settings, "param.cgi", {"cmd": "x"})


def test_device_request_treats_empty_body_as_failure():
    # The camera answers unauthenticated requests with an empty 200 body; that
    # must surface as a hard failure instead of being fed up as "empty state".
    import threading
    from http.server import BaseHTTPRequestHandler, HTTPServer

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.end_headers()

        def log_message(self, *args):
            pass

    server = HTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        settings = Settings(
            device=DeviceConfig(
                base_url=f"http://127.0.0.1:{server.server_address[1]}",
                username="admin",
                password="x",
            ),
            wiki=WikiConfig(
                en_base="https://wiki.instar.com/en",
                de_base="https://wiki.instar.com/de",
                en_search="https://search.instar.wiki/wiki_en/_search",
                de_search="https://search.instar.wiki/wiki_de/_search",
            ),
            llm=LLMConfig(model="m", base_url="http://localhost:11434/v1"),
        )
        with pytest.raises(RuntimeError, match="empty response"):
            camera_mod._device_request(settings, "/param.cgi", {"cmd": "getnetattr"})
    finally:
        server.shutdown()
        server.server_close()


def test_device_request_treats_a_refusal_body_as_failure():
    # The camera refuses some requests with HTTP 200 and its own status line
    # in the body (wire-captured against the real device: a write it rejects
    # answers ``response="301"`` and applies nothing). That must surface as a
    # failure, never as ``applied: True`` + a baffling read-back mismatch.
    import threading
    from http.server import BaseHTTPRequestHandler, HTTPServer

    class Handler(BaseHTTPRequestHandler):
        REFUSAL = b'cmd="";\nresponse="301";\n'

        def do_GET(self):
            self.send_response(200)
            self.send_header("Content-Type", "text/plain; charset=utf-8")
            self.send_header("Content-Length", str(len(self.REFUSAL)))
            self.end_headers()
            self.wfile.write(self.REFUSAL)

        def log_message(self, *args):
            pass

    server = HTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        settings = Settings(
            device=DeviceConfig(
                base_url=f"http://127.0.0.1:{server.server_address[1]}",
                username="admin",
                password="x",
            ),
            wiki=WikiConfig(
                en_base="https://wiki.instar.com/en",
                de_base="https://wiki.instar.com/de",
                en_search="https://search.instar.wiki/wiki_en/_search",
                de_search="https://search.instar.wiki/wiki_de/_search",
            ),
            llm=LLMConfig(model="m", base_url="http://localhost:11434/v1"),
        )
        with pytest.raises(RuntimeError, match=r"Device rejected the request \(response='301'\)"):
            camera_mod._device_request(settings, "/param.cgi", {"cmd": "setodattr", "enable": "1"})
    finally:
        server.shutdown()
        server.server_close()


# ---------------------------------------------------------------------------
# propose_device_changes tool: validates, stores for approval, writes nothing
# ---------------------------------------------------------------------------


def test_propose_rejects_invalid_plan_and_writes_nothing():
    result = agent.propose_device_changes.invoke({
        "changes_json": (
            '[{"command_id": "mdattr", "key": 1, "params": {"sensitivity": "50"}}]'
        )
    })
    data = json.loads(result)
    assert data["ok"] is False
    assert "sensitivity" in data["error"]
    assert "plan_id" not in data
    assert data.get("status") != "awaiting_user_approval"


def test_propose_returns_awaiting_approval_and_a_stored_plan():
    result = agent.propose_device_changes.invoke({
        "changes_json": (
            '[{"command_id": "mdattr", "key": 1, "params": {"enable": "1"}}]'
        )
    })
    data = json.loads(result)
    assert data["ok"] is True
    assert data["status"] == "awaiting_user_approval"
    plan = data["plan"]
    assert isinstance(plan["plan_id"], str) and len(plan["plan_id"]) == 12
    assert plan["changes"] == [
        {"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}
    ]
    assert "No device changes have been made" in data["message"]


def test_propose_rejects_invalid_json_input():
    result = agent.propose_device_changes.invoke({
        "changes_json": "this is not json"
    })
    data = json.loads(result)
    assert data["ok"] is False
    assert "not valid JSON" in data["error"]


# ---------------------------------------------------------------------------
# actor node: the ONLY code path that writes to the camera
# ---------------------------------------------------------------------------


def _valid_plan(changes=None, plan_id="a1b2c3d4e5f6"):
    if changes is None:
        changes = [{"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}]
    return {"plan_id": plan_id, "changes": changes, "created_at": time.time()}


def _deny_write(*args, **kwargs):
    raise AssertionError("execute_plan must never have been called")


def _reported(node_result: dict) -> dict:
    """Extract the JSON execution report from the actor's result message."""
    content = node_result["messages"][0].content
    assert content.startswith("Device execution result")
    return json.loads(content.split(": ", 1)[1])


def test_actor_without_pending_plan_reports_failure_and_writes_nothing(monkeypatch):
    seen = []
    monkeypatch.setattr(
        camera_mod, "execute_plan", lambda s, c: seen.append((s, c))
    )

    result = agent.actor_node({"messages": []})

    assert seen == []
    reported = _reported(result)
    assert reported["ok"] is False
    assert "No pending plan" in reported["error"]


def test_actor_refuses_when_approval_id_does_not_match(monkeypatch):
    monkeypatch.setattr(camera_mod, "execute_plan", _deny_write)
    plan = _valid_plan()

    result = agent.actor_node({
        "messages": [],
        "pending_plan": plan,
        "approved_plan_id": "ffffffffffff",  # a different plan's id
        "approval_status": "approved",
    })

    reported = _reported(result)
    assert reported["ok"] is False
    assert "approval" in reported["error"]


def test_actor_refuses_when_approval_status_is_rejected(monkeypatch):
    monkeypatch.setattr(camera_mod, "execute_plan", _deny_write)
    plan = _valid_plan()

    result = agent.actor_node({
        "messages": [],
        "pending_plan": plan,
        "approved_plan_id": plan["plan_id"],
        "approval_status": "rejected",
    })

    reported = _reported(result)
    assert reported["ok"] is False
    assert "approval" in reported["error"]


def test_actor_refuses_an_expired_plan(monkeypatch):
    monkeypatch.setattr(camera_mod, "execute_plan", _deny_write)
    plan = _valid_plan()
    plan["created_at"] = time.time() - (agent.settings.max_plan_age_seconds + 5)

    result = agent.actor_node({
        "messages": [],
        "pending_plan": plan,
        "approved_plan_id": plan["plan_id"],
        "approval_status": "approved",
    })

    reported = _reported(result)
    assert reported["ok"] is False
    assert "expired" in reported["error"]


def test_actor_executes_the_approved_plan_and_consumes_it(monkeypatch):
    seen = []
    canned = {
        "ok": True,
        "results": [{"command": "mdattr/1", "applied": True}],
        "verification": {"mdattr/1": {"verified": True, "expected": {"enable": "1"}, "got": {"enable": "1"}}},
    }

    def fake_execute(s, changes):
        seen.append((s, changes))
        return canned

    monkeypatch.setattr(camera_mod, "execute_plan", fake_execute)
    plan = _valid_plan()

    result = agent.actor_node({
        "messages": [],
        "pending_plan": plan,
        "approved_plan_id": plan["plan_id"],
        "approval_status": "approved",
    })

    assert len(seen) == 1
    settings_seen, changes_seen = seen[0]
    assert settings_seen is agent.settings
    assert changes_seen == plan["changes"]
    assert _reported(result) == canned
    # the plan is consumed: no pending plan or approval left in the update
    assert result["pending_plan"] is None
    assert result["approved_plan_id"] is None


def test_actor_reports_a_failed_execution_instead_of_raising(monkeypatch):
    def boom(s, changes):
        raise RuntimeError("boom")

    monkeypatch.setattr(camera_mod, "execute_plan", boom)
    plan = _valid_plan()

    result = agent.actor_node({
        "messages": [],
        "pending_plan": plan,
        "approved_plan_id": plan["plan_id"],
        "approval_status": "approved",
    })

    reported = _reported(result)
    assert reported["ok"] is False
    assert "Execution failed" in reported["error"]


# ---------------------------------------------------------------------------
# approval node: interrupt with the plan, resume with the typed decision
# ---------------------------------------------------------------------------


def _approval_state(monkeypatch, decision):
    """Install a fake interrupt() that records the payload and returns ``decision``."""
    payload_calls = []

    def fake_interrupt(payload):
        payload_calls.append(payload)
        return decision

    monkeypatch.setattr(agent, "interrupt", fake_interrupt)
    return payload_calls


def test_approval_node_approves_the_matching_plan(monkeypatch):
    plan = _valid_plan()
    payload_calls = _approval_state(monkeypatch, {"decision": "approve", "plan_id": plan["plan_id"]})

    out = agent.approval_node({"messages": [], "pending_plan": plan})

    assert out == {"approval_status": "approved", "approved_plan_id": plan["plan_id"]}
    # exactly one interrupt, carrying the exact plan for the UI to render
    assert len(payload_calls) == 1
    payload = payload_calls[0]
    assert payload["type"] == agent.APPROVAL_PAYLOAD_TYPE
    assert payload["plan_id"] == plan["plan_id"]
    assert payload["changes"] == plan["changes"]
    assert payload["expires_in_seconds"] == 600


def test_approval_node_rejects_a_decision_for_a_different_plan(monkeypatch):
    _approval_state(monkeypatch, {"decision": "approve", "plan_id": "deadbeefdead"})

    out = agent.approval_node({"messages": [], "pending_plan": _valid_plan()})

    assert out == {
        "approval_status": "rejected",
        "approved_plan_id": None,
        "pending_plan": None,
    }


def test_approval_node_rejects_a_reject_decision(monkeypatch):
    plan = _valid_plan()
    _approval_state(monkeypatch, {"decision": "reject", "plan_id": plan["plan_id"]})

    out = agent.approval_node({"messages": [], "pending_plan": plan})

    assert out["approval_status"] == "rejected"
    assert out["approved_plan_id"] is None
    assert out["pending_plan"] is None


def test_approval_node_rejects_a_malformed_decision(monkeypatch):
    plan = _valid_plan()
    _approval_state(monkeypatch, "approve")  # not a dict

    out = agent.approval_node({"messages": [], "pending_plan": plan})

    assert out["approval_status"] == "rejected"
    assert out["approved_plan_id"] is None


def test_approval_node_marks_a_stale_plan_expired(monkeypatch):
    plan = _valid_plan()
    plan["created_at"] = time.time() - (agent.settings.max_plan_age_seconds + 5)
    _approval_state(monkeypatch, {"decision": "approve", "plan_id": plan["plan_id"]})

    out = agent.approval_node({"messages": [], "pending_plan": plan})

    assert out == {
        "approval_status": "expired",
        "approved_plan_id": None,
        "pending_plan": None,
    }


def test_approval_node_rejects_when_there_is_no_pending_plan(monkeypatch):
    # interrupt() must never even be called without a plan to review
    payload_calls = _approval_state(monkeypatch, {"decision": "approve", "plan_id": "a1b2c3d4e5f6"})

    out = agent.approval_node({"messages": []})

    assert payload_calls == []
    assert out == {"approval_status": "rejected", "approved_plan_id": None}


# ---------------------------------------------------------------------------
# End-to-end graph flows: investigate -> propose -> approval -> actor
#
# The wiki graph starts with an evaluator node (structured language output),
# so both LLM call sites are faked here; the camera itself is the FakeDevice.
# ---------------------------------------------------------------------------


class FakeStructuredLLM:
    """Stands in for the evaluator's language client (``bind_tools`` + ``invoke``).

    Answers the way a well-behaved model does: one valid tool call with the
    schema arguments.
    """

    def bind_tools(self, tools):
        # the evaluator pipes it (prompt | client), so return a Runnable
        from langchain_core.runnables import RunnableLambda
        return RunnableLambda(self.invoke)

    def invoke(self, inputs):
        from langchain_core.messages import AIMessage
        return AIMessage(content="", tool_calls=[{
            "name": "model_schema",
            "id": "call_eval",
            "args": {
                "language": "English language",
                "wiki_base": "https://wiki.instar.com/en",
                "wiki_api": "https://search.instar.wiki/wiki_en/_search",
            },
        }])


class FakeChatLLM:
    """Scripted ReAct chat model: one canned message per agent_node call."""

    def __init__(self, messages: list):
        self.messages = list(messages)
        self.calls = 0

    def bind_tools(self, tools):
        return self

    def stream(self, messages):
        index = min(self.calls, len(self.messages) - 1)
        self.calls += 1
        message = self.messages[index]
        from langchain_core.messages import AIMessageChunk

        chunk = AIMessageChunk(
            content=message.content if isinstance(message.content, str) else ""
        )
        if getattr(message, "tool_calls", None):
            chunk.tool_calls = [dict(tc) for tc in message.tool_calls]
        yield chunk


def _scripted_llm(investigate_id: str = "mdattr", changes_json: str | None = None):
    """Scripted LLM: read the device, propose a plan, then give a plain answer.

    Message order follows the graph flow:
      1. investigate   (tool call)
      2. propose       (tool call)
      3. plain answer  (no tool calls + pending_plan set -> approval node)
      4. plain answer  (after the user approves/rejects)
    """
    from langchain_core.messages import AIMessage

    if changes_json is None:
        changes_json = (
            '[{"command_id": "mdattr", "key": 1, "params": {"enable": "1"}}]'
        )
    return FakeChatLLM([
        AIMessage(content="", tool_calls=[
            {"name": "investigate_device", "args": {"command_id": investigate_id},
             "id": "call_read"}]),
        AIMessage(content="", tool_calls=[
            {"name": "propose_device_changes",
             "args": {"changes_json": changes_json}, "id": "call_propose"}]),
        AIMessage(content="I prepared a plan. Please review."),
        AIMessage(content="Acknowledged - proceeding per your decision."),
    ])


def _patch_graph_llm(monkeypatch, chat):
    monkeypatch.setattr(agent, "evaluator_client", FakeStructuredLLM())
    monkeypatch.setattr(agent, "client", chat)


def _first_interrupt(result: dict) -> dict:
    assert "__interrupt__" in result, "expected the graph to pause for approval"
    payload = result["__interrupt__"][0].value
    assert payload is not None, "expected an interrupt payload"
    return payload


def _execution_report(state: dict) -> dict:
    for message in state["messages"]:
        content = str(getattr(message, "content", ""))
        if content.startswith("Device execution result"):
            return json.loads(content.split(": ", 1)[1])
    raise AssertionError("no execution result message in the final state")


def _initial_state(query: str) -> dict:
    # the wiki graph schema requires the raw query (the evaluator node reads it)
    return {
        "query": query,
        "messages": [HumanMessage(content=query)],
        "pending_plan": None,
        "approved_plan_id": None,
        "approval_status": None,
    }


def test_graph_approve_flow_writes_exactly_once_and_verifies(monkeypatch):
    fake = FakeDevice({"getmdattr": (ALL_DISABLED, AREA1_ENABLED)})
    monkeypatch.setattr(camera_mod, "_device_request", fake)
    _patch_graph_llm(monkeypatch, _scripted_llm())
    config = config_for("flow-approve")

    paused = agent.graph.invoke(_initial_state("Enable motion alarm in area 1"), config=config)

    payload = _first_interrupt(paused)
    assert payload["type"] == agent.APPROVAL_PAYLOAD_TYPE
    assert payload["changes"] == [
        {"command_id": "mdattr", "key": "1", "params": {"enable": "1"}}
    ]
    # the plan was proposed, approved later: NOTHING may be written pre-approval
    assert fake.writes == []

    final = agent.graph.invoke(
        Command(resume={"decision": "approve", "plan_id": payload["plan_id"]}),
        config=config,
    )

    assert final["approval_status"] == "approved"
    assert final["pending_plan"] is None
    # exactly one write, carrying the full merged field set for area 1
    assert len(fake.writes) == 1
    assert fake.writes[0]["params"] == {
        "cmd": "setmdattr",
        "area": "1",
        "enable": "1",   # the approved override
        "rect": "1",     # carried through from the current read
        "s": "80",
        "x": "0",
        "y": "0",
        "w": "960",
        "h": "1080",
        "polyX": "0,960,960,0",
        "polyY": "0,0,1080,1080",
        "name": "",
    }
    # the write was read back and verified
    reported = _execution_report(final)
    assert reported["ok"] is True
    assert reported["verification"]["mdattr/1"]["verified"] is True
    # investigate + actor current-state read + read-back verify
    assert len(fake.reads) == 3


def test_graph_reject_flow_writes_nothing(monkeypatch):
    fake = FakeDevice({"getmdattr": (ALL_DISABLED, AREA1_ENABLED)})
    monkeypatch.setattr(camera_mod, "_device_request", fake)
    _patch_graph_llm(monkeypatch, _scripted_llm())
    config = config_for("flow-reject")

    paused = agent.graph.invoke(_initial_state("Enable motion alarm in area 1"), config=config)
    payload = _first_interrupt(paused)

    final = agent.graph.invoke(
        Command(resume={"decision": "reject", "plan_id": payload["plan_id"]}),
        config=config,
    )

    assert final["approval_status"] == "rejected"
    assert fake.writes == []
    # the actor never ran: only the initial investigate read happened
    assert len(fake.reads) == 1


def test_graph_rejects_approval_for_the_wrong_plan(monkeypatch):
    fake = FakeDevice({"getmdattr": (ALL_DISABLED, AREA1_ENABLED)})
    monkeypatch.setattr(camera_mod, "_device_request", fake)
    _patch_graph_llm(monkeypatch, _scripted_llm())
    config = config_for("flow-wrong-plan")

    paused = agent.graph.invoke(_initial_state("Enable motion alarm in area 1"), config=config)
    _first_interrupt(paused)

    # approving a different plan_id must be refused, even though it looks valid
    final = agent.graph.invoke(
        Command(resume={"decision": "approve", "plan_id": "deadbeefdead"}),
        config=config,
    )

    assert final["approval_status"] == "rejected"
    assert fake.writes == []


def test_graph_flat_command_flow_odattr(monkeypatch):
    """Flat command (no key) through the same approval gate and write."""
    fake = FakeDevice({"getodattr": (OD_DISABLED, OD_ENABLED)})
    monkeypatch.setattr(camera_mod, "_device_request", fake)
    _patch_graph_llm(monkeypatch, _scripted_llm(
        investigate_id="odattr",
        changes_json='[{"command_id": "odattr", "params": {"enable": "1"}}]',
    ))
    config = config_for("flow-odattr")

    paused = agent.graph.invoke(_initial_state("Turn on object detection"), config=config)
    payload = _first_interrupt(paused)
    assert payload["changes"] == [
        {"command_id": "odattr", "key": None, "params": {"enable": "1"}}
    ]

    final = agent.graph.invoke(
        Command(resume={"decision": "approve", "plan_id": payload["plan_id"]}),
        config=config,
    )

    assert len(fake.writes) == 1
    assert fake.writes[0]["params"] == {"cmd": "setodattr", "enable": "1"}
    reported = _execution_report(final)
    assert reported["ok"] is True
    assert reported["verification"]["odattr"]["verified"] is True


def _propose_only_llm(changes_json: str):
    """Scripted LLM for an amendment turn: no read, just propose + narration."""
    from langchain_core.messages import AIMessage

    return FakeChatLLM([
        AIMessage(content="", tool_calls=[
            {"name": "propose_device_changes",
             "args": {"changes_json": changes_json}, "id": "call_propose_only"}]),
        AIMessage(content="Updated plan is awaiting your approval."),
    ])


# ---------------------------------------------------------------------------
# stream_query event contract: the approval event arrives AFTER the
# narration tokens, and the UI adapter must surface it instead of dropping it
# ---------------------------------------------------------------------------


def test_stream_answer_tokens_surfaces_approval_after_text():
    events = iter([
        ("token", "I've proposed the following changes."),
        ("token", " Please press Approve."),
        ("approval", {"plan_id": "a1b2c3d4e5f6", "changes": []}),
    ])
    sink = {}

    assert list(agent.stream_answer_tokens(events, None, sink)) == [
        "I've proposed the following changes.",
        " Please press Approve.",
    ]
    # the late approval must be handed to the caller, not dropped
    assert sink.get("approval") == {"plan_id": "a1b2c3d4e5f6", "changes": []}


def test_stream_answer_tokens_yields_preconsumed_first_token_first():
    events = iter([
        ("token", "second"),
        ("token", " third"),
        ("done", "firstsecond third"),
    ])
    sink = {}

    assert list(agent.stream_answer_tokens(events, "first", sink)) == [
        "first",
        "second",
        " third",
    ]
    assert sink.get("done") == "firstsecond third"


def test_stream_answer_tokens_stops_at_error_and_records_it():
    events = iter([("token", "partial"), ("error", "boom"), ("token", "never")])
    sink = {}

    assert list(agent.stream_answer_tokens(events, None, sink)) == ["partial"]
    assert sink.get("error") == "boom"


def test_stream_query_yields_approval_after_the_narration_tokens(monkeypatch):
    """Contract the UI depends on: a proposal turn with narration text ends
    in the approval event AFTER the tokens. Consume it the way main.py does
    (Phase A pulls to the first token, Phase B streams the rest) and the late
    approval must end up in the sink — that is what renders the panel.
    """
    fake = FakeDevice({"getodattr": (OD_DISABLED, OD_ENABLED)})
    monkeypatch.setattr(camera_mod, "_device_request", fake)
    _patch_graph_llm(monkeypatch, _scripted_llm(
        investigate_id="odattr",
        changes_json='[{"command_id": "odattr", "params": {"enable": "1"}}]',
    ))
    events = iter(agent.stream_query(
        "Turn on object detection", thread_id="stream-late-approval-1"))

    # Phase A: consume until the first answer token.
    first_token = None
    for kind, payload in events:
        if kind == "token":
            first_token = payload
            break
        assert kind == "status", f"unexpected event before first token: {kind}"
    assert first_token == "I prepared a plan. Please review."

    # Phase B: stream the rest; the pause must surface as sink["approval"].
    sink: dict = {}
    assert "".join(agent.stream_answer_tokens(events, first_token, sink)) == first_token
    assert sink.get("done") is None
    approval = sink.get("approval")
    assert isinstance(approval, dict) and approval.get("plan_id")
    assert approval["changes"] == [
        {"command_id": "odattr", "key": None, "params": {"enable": "1"}}
    ]
    # the plan awaits a decision: nothing may have been written to the camera
    assert fake.writes == []


def test_stream_query_new_turn_on_paused_thread_replaces_the_plan(monkeypatch):
    """The user can amend the plan by chatting while the thread is paused:
    a fresh run starts, the replacement plan re-pauses the graph, and the
    approval event carries the NEW plan (merged alarm fields included).
    """
    fake = FakeDevice({"getodattr": (OD_DISABLED, OD_ENABLED)})
    monkeypatch.setattr(camera_mod, "_device_request", fake)
    thread = "stream-paused-amend"

    changes_1 = (
        '[{"command_id": "odattr", "params": {"enable": "1"}},'
        ' {"command_id": "alarmattr", "params": {"linkperson": "1"}}]'
    )
    _patch_graph_llm(monkeypatch, _scripted_llm(
        investigate_id="odattr", changes_json=changes_1))
    events1 = list(agent.stream_query(
        "enable object detection and link persons", thread_id=thread))
    approval1 = [p for k, p in events1 if k == "approval"]
    assert len(approval1) == 1

    # turn 2 on the PAUSED thread: amend the plan (adds the master alarm).
    # The model must bundle both alarmattr fields into ONE entry — that is
    # the validated shape; two alarmattr entries would be a duplicate error.
    changes_2 = (
        '[{"command_id": "odattr", "params": {"enable": "1"}},'
        ' {"command_id": "alarmattr",'
        '  "params": {"linkperson": "1", "armed": "1"}}]'
    )
    _patch_graph_llm(monkeypatch, _propose_only_llm(changes_2))
    events2 = list(agent.stream_query(
        "also arm the master alarm", thread_id=thread))

    approval2 = [p for k, p in events2 if k == "approval"]
    assert len(approval2) == 1
    assert approval2[0]["plan_id"] != approval1[0]["plan_id"]
    assert approval2[0]["changes"] == [
        {"command_id": "odattr", "key": None, "params": {"enable": "1"}},
        # both alarm fields live in the single alarmattr entry
        {"command_id": "alarmattr", "key": None, "params": {
            "linkperson": "1", "armed": "1"}},
    ]
    # still nothing written: both plans only ever awaited approval
    assert fake.writes == []


# ---------------------------------------------------------------------------
# Live camera (read-only): one real GET; skips gracefully when unreachable
# ---------------------------------------------------------------------------


def test_live_camera_read_only():
    import socket
    from urllib.parse import urlsplit

    settings = agent.settings
    host = urlsplit(settings.device.base_url)
    try:
        with socket.create_connection((host.hostname, host.port or 80), timeout=2):
            pass
    except OSError:
        pytest.skip("camera not reachable from this environment")

    body = camera_mod.read_command(settings, "odattr")
    assert 'cmd="getodattr"' in body
    assert "enable" in camera_mod.parse_flat(body)
