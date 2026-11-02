"""Camera HTTP layer: read the device, and write / verify an approved plan.

Two entry points cover everything (per the "one function per direction" rule):

* ``read_command(settings, command_id)``  - the ONLY way to read the camera.
* ``execute_plan(settings, changes)``     - the ONLY way to write the camera.

The LLM never constructs a device URL and never reaches ``execute_plan``
directly; only the approved actor node in the graph calls it.

GET responses use one of three line shapes, all handled here:

    key="value";                 flat                 (getodattr)
    key[N]="value";              indexed by int       (getmdattr, getcoverattr)
    key['label']="value";        indexed by string    (setscheduleex, setsdaction)
"""

from __future__ import annotations

import base64
import re
import time
import urllib.parse
import urllib.request
from typing import Any

from . import commands as C
from .config import NO_CAMERA_MESSAGE, Settings

# All device traffic uses this fixed CGI path. The parameter name/value come
# from the static registry - never from the model.
CGI_PATH = "/param.cgi"

# --- response line shapes -------------------------------------------------
_FLAT_RE = re.compile(r'^([A-Za-z_]+)="([^"]*)";', re.M)
_IDX_INT_RE = re.compile(r'^([A-Za-z_]+)\[(\d+)\]="([^"]*)";', re.M)
_IDX_STR_RE = re.compile(r"""^([A-Za-z_]+)\['([^']*)'\]="([^"]*)";""", re.M)


# ---------------------------------------------------------------------------
# Parsers
# ---------------------------------------------------------------------------


def parse_flat(body: str) -> dict[str, str]:
    """Parse ``key="value";`` lines (the flat command shape)."""
    return {field: value for field, value in _FLAT_RE.findall(body)}


def parse_group(body: str) -> dict[str, dict[str, str]]:
    """Parse indexed lines into ``{key: {field: value}}``.

    Handles both integer indices (``enable[1]="0";``) and string section
    labels (``week0['planrec']="PP..";``). Keys are returned as strings.
    """
    groups: dict[str, dict[str, str]] = {}
    for field, index, value in _IDX_INT_RE.findall(body):
        groups.setdefault(index, {})[field] = value
    for field, label, value in _IDX_STR_RE.findall(body):
        groups.setdefault(label, {})[field] = value
    return groups


def current_state(settings: Settings, command_id: str) -> dict[str, Any]:
    """Read the current state of one command, normalized by its scope.

    flat  -> ``{"fields": {name: value}}``
    group -> ``{"key_field": ..., "groups": {key: {name: value}}}``
    """
    command = C.COMMANDS_BY_ID[command_id]
    body = read_command(settings, command_id)
    if command.scope == "group":
        return {"key_field": command.key_field, "groups": parse_group(body)}
    return {"fields": {k: v for k, v in parse_flat(body).items() if k not in {"cmd", "response"}}}


# ---------------------------------------------------------------------------
# HTTP
# ---------------------------------------------------------------------------


def _device_request(settings: Settings, path: str, params: dict[str, str]) -> str:
    """GET a fixed CGI path on the camera with basic auth.

    Raises ``RuntimeError`` on an unconfigured camera, on empty or non-200
    responses - the camera answers unauthenticated requests with an empty 200
    body, which must be treated as a failure instead of fed to callers as
    empty state. The body is also checked for a ``response="…"`` status line:
    the camera signals refusals with HTTP 200 and a non-200 code in the body
    (verified live - a write it rejects answers ``response="301"``), which
    must surface as an error instead of ``applied: True``.
    """
    if not settings.device.configured:
        raise RuntimeError(NO_CAMERA_MESSAGE)
    if not path.startswith("/") or path.startswith("//"):
        raise ValueError(f"Invalid CGI path: {path!r}")

    url = settings.device.base_url + path
    if params:
        url += "?" + urllib.parse.urlencode(params)

    headers = {"User-Agent": "INSTAR-Config-Agent/1.0"}
    username = settings.device.username
    password = settings.device.password
    if username and password:
        token = base64.b64encode(f"{username}:{password}".encode("utf-8")).decode("ascii")
        headers["Authorization"] = f"Basic {token}"

    request = urllib.request.Request(url, headers=headers)
    with urllib.request.urlopen(request, timeout=settings.device.timeout) as response:
        if response.status != 200:
            raise RuntimeError(f"Device returned HTTP {response.status}")
        body = response.read().decode("utf-8", errors="replace")

    if not body.strip():
        raise RuntimeError(
            "Device returned an empty response (check URL and credentials)"
        )
    # Trust the body's own status line, not just the HTTP one: a refused
    # write arrives as HTTP 200 with ``response="…"`` != 200 and the value
    # left unchanged. (``cmd`` must lead the query or the camera refuses -
    # Python builds params in the right order by construction.)
    status = re.search(r'^response="([^"]*)";', body, re.MULTILINE)
    if status is not None and status.group(1) != "200":
        raise RuntimeError(
            f"Device rejected the request (response='{status.group(1)}')"
        )
    return body


# ---------------------------------------------------------------------------
# The single GET entry point
# ---------------------------------------------------------------------------


def read_command(settings: Settings, command_id: str) -> str:
    """Read one command's current state from the camera.

    This is the ONLY function that performs a device read. ``command_id`` must
    be a registered command id (e.g. "mdattr", "odattr"); the get CGI
    (``get<id>``) is resolved from the registry.
    """
    command = C.COMMANDS_BY_ID.get(command_id)
    if command is None:
        raise ValueError(
            f"Unknown command {command_id!r}. "
            f"Known: {', '.join(C.COMMANDS_BY_ID)}"
        )
    return _device_request(settings, CGI_PATH, {"cmd": command.get_cgi})


# ---------------------------------------------------------------------------
# The single SET entry point: execute the approved plan
# ---------------------------------------------------------------------------


def _build_write(
    command: C.CameraCommand,
    key: str | None,
    current_fields: dict[str, str],
    overrides: dict[str, str],
) -> dict[str, str]:
    """Build the full-field write params for one change.

    INSTAR set commands expect a coherent field set, so we carry through every
    registered field present in the current read, then apply the approved
    overrides on top. Fields outside the registry are never sent.
    """
    params: dict[str, str] = {"cmd": command.set_cgi}
    if command.scope == "group":
        if command.key_field is None or key is None:  # pragma: no cover - validated upstream
            raise ValueError(f"{command.id}: group command is missing its key")
        params[command.key_field] = key
    for field in command.fields:
        if field.name in current_fields:
            params[field.name] = current_fields[field.name]
    params.update(overrides)
    return params


def _failure(error: str, *, partial: bool = False) -> dict[str, Any]:
    result: dict[str, Any] = {"ok": False, "error": error}
    if partial:
        result["warning"] = "Some writes may have already landed; inspect the camera."
    return result


def execute_plan(settings: Settings, changes: Any) -> dict[str, Any]:
    """Execute a validated plan against the camera: write each change, then
    read the settings back to verify. Returns a JSON-serialisable result.

    ``changes`` is a raw plan (re-validated here as a defence in depth). This
    is the ONLY function that writes to the device. Nothing is written until a
    specific change has been read + built successfully, and a malformed change
    aborts the whole plan before any further write.
    """
    try:
        validated = C.validate_changes(changes)
    except ValueError as exc:
        return _failure(f"Plan validation failed: {exc}", partial=False)

    results: list[dict[str, Any]] = []
    writes: list[tuple[C.CameraCommand, str | None, dict[str, str], dict[str, str]]] = []

    # Phase 1: read + build every write up front so a bad later change is
    # discovered before ANY write is sent.
    for change in validated:
        command = C.COMMANDS_BY_ID[change["command_id"]]
        try:
            body = read_command(settings, change["command_id"])
        except Exception as exc:  # noqa: BLE001 - surface as a clean failure
            return _failure(
                f"Could not read current state of {command.id}: {exc}. Nothing was written."
            )

        if command.scope == "group":
            groups = parse_group(body)
            current = groups.get(change["key"], {})
            if not current:
                return _failure(
                    f"{command.id}: no current state found for "
                    f"{command.key_field}={change['key']!r}. Nothing was written.",
                    partial=True,
                )
        else:
            current = parse_flat(body)

        try:
            write_params = _build_write(
                command, change["key"], current, change["params"]
            )
        except ValueError as exc:
            return _failure(str(exc), partial=True)

        writes.append((command, change["key"], write_params, change["params"]))

    # Phase 2: send the writes.
    for command, key, write_params, _overrides in writes:
        label = command.id + (f"/{key}" if key is not None else "")
        try:
            _device_request(settings, CGI_PATH, write_params)
            results.append({"command": label, "applied": True})
        except Exception as exc:  # noqa: BLE001
            results.append({"command": label, "applied": False, "error": str(exc)})
            return {
                "ok": False,
                "results": results,
                "warning": "Stopped on the first failed write; earlier writes may have landed.",
            }

    # Phase 3: read back and verify the overwritten fields.
    verification: dict[str, Any] = {}
    for command, key, _write_params, overrides in writes:
        label = command.id + (f"/{key}" if key is not None else "")
        try:
            after_body = read_command(settings, command.id)
            if command.scope == "group":
                after = parse_group(after_body).get(key, {})
            else:
                after = parse_flat(after_body)
            matches = all(after.get(field) == value for field, value in overrides.items())
            verification[label] = {"verified": matches, "expected": overrides, "got": {f: after.get(f) for f in overrides}}
        except Exception as exc:  # noqa: BLE001
            verification[label] = {"verified": False, "error": f"unable to read back: {exc}"}

    all_verified = all(item.get("verified") for item in verification.values())
    result: dict[str, Any] = {
        "ok": all_verified,
        "results": results,
        "verification": verification,
    }
    if not all_verified:
        result["warning"] = (
            "The camera read back different values than proposed. "
            "Inspect the camera before retrying."
        )
    else:
        result["executed_at"] = time.time()
    return result


__all__ = [
    "CGI_PATH",
    "current_state",
    "execute_plan",
    "parse_flat",
    "parse_group",
    "read_command",
]
