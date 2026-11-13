"""CORS capture hook for the e2e.json probe (Phase 4 pattern, Phase 7 reuse).

The e2e probe in the Wails webview POSTs each wire event (JSON body) to the
URL given in its ``e2e.json`` ``capture`` field. A webview is a real browser,
so the hook must answer the JSON-POST preflight (Phase 4 lesson: without
``Access-Control-Allow-Origin`` + an ``OPTIONS`` answer, zero events arrive).

Source tagging (Phase 7 isolation fix): every smoke binary embeds a capture
URL tagged with its own case (``…/en/events``), and a hook admits ONLY
requests whose path matches its own tag. Anything else — a stale binary's
retired ``/events`` URL, a surviving sibling-case webview — is rejected with
403 (its preflight never gets CORS headers, so the browser refuses the real
POST outright) and recorded as a DENY line in ``access.log``. A case's event
file can therefore only ever contain its own probe's events; cross-case
contamination is impossible by construction, not by hook ordering alone.

Usage:
    .venv/bin/python tests/smoke_hook.py <port> <outdir> <case>

Admitted POST bodies are appended as one line to ``<outdir>/events.jsonl``.
Exits with the server (SIGINT/SIGTERM). The hook is deliberately inert: it
serves CORS, admits its tagged path, appends lines — nothing else.
"""

from __future__ import annotations

import http.server
import os
import sys


def main() -> None:
    if len(sys.argv) != 4:
        sys.exit("usage: smoke_hook.py <port> <outdir> <case>")
    port = int(sys.argv[1])
    outdir = sys.argv[2]
    case = sys.argv[3].strip().lower()
    expected_path = f"/{case}/events"
    os.makedirs(outdir, exist_ok=True)

    class Hook(http.server.BaseHTTPRequestHandler):
        def _cors(self) -> None:
            self.send_header("Access-Control-Allow-Origin", "*")
            self.send_header("Access-Control-Allow-Methods", "POST, OPTIONS")
            self.send_header("Access-Control-Allow-Headers", "Content-Type")

        def _log(self, line: str) -> None:
            try:
                with open(os.path.join(outdir, "access.log"), "a", encoding="utf-8") as fh:
                    fh.write(line + "\n")
            except OSError:
                pass

        def _admitted(self) -> bool:
            return (self.path or "").split("?", 1)[0] == expected_path

        def _denied(self, method: str) -> None:
            origin = self.headers.get("Origin") or "-"
            self._log(f"DENY {method} {self.path} expected {expected_path} origin={origin}")
            self.send_response(403)  # no CORS headers: the browser blocks the real POST too
            self.end_headers()

        def do_OPTIONS(self) -> None:  # the preflight — admitted on our tag only
            if self._admitted():
                self._log(f"OPTIONS {self.path} origin={self.headers.get('Origin') or '-'}")
                self.send_response(204)
                self._cors()
            else:
                self._denied("OPTIONS")
            self.end_headers()

        def do_POST(self) -> None:
            n = int(self.headers.get("Content-Length", 0))
            body = self.rfile.read(n)  # drain even on deny, keeps the socket sane
            if self._admitted():
                self._log(f"POST {self.path} origin={self.headers.get('Origin') or '-'}")
                with open(os.path.join(outdir, "events.jsonl"), "a", encoding="utf-8") as fh:
                    fh.write(body.decode("utf-8", errors="replace") + "\n")
                self.send_response(204)
                self._cors()
            else:
                self._denied("POST")
            self.end_headers()

        def log_message(self, *args: object) -> None:
            pass  # keep stdout quiet; the orchestrator reads the files

    http.server.ThreadingHTTPServer(("127.0.0.1", port), Hook).serve_forever()


if __name__ == "__main__":
    main()
