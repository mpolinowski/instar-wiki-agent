#!/usr/bin/env bash
# Step 25 smoke (rust_migration.md): with Ollama DOWN, the Rust engine must
# terminate the turn with a *readable* error terminal — no panic, no hang.
# That's the contract a user gets from the packaged app when their local
# model server isn't running.
#
# Flow: stop the ollama service -> run the release `ab_parity` binary
# (real engine, real client, dead endpoint) -> assert the error shape ->
# restore the service and wait until it answers.
#
# The restore is on a trap, so the service comes back even if the binary
# panics, times out, or the script is Ctrl-C'd mid-run.
#
# Needs sudo (systemctl stop/start) — run it from a real terminal:
#   bash tests/smoke_ollama_down.sh

set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$ROOT/src/instar-wiki-agent-rust/src-tauri/target/release/ab_parity"
API_TAGS="http://localhost:11434/api/tags"
OUT="$(mktemp)"
verdict=1

wait_for_ollama() {
    local i
    for i in $(seq 1 120); do
        if curl -sf --max-time 2 "$API_TAGS" >/dev/null 2>&1; then
            echo "[smoke] ollama answering again (after ${i}s)"
            return 0
        fi
        sleep 1
    done
    echo "[smoke] ERROR: ollama still not answering after 120s" >&2
    return 1
}

restore() {
    echo "[smoke] --- restoring ollama (trapped) ---"
    sudo systemctl start ollama
    wait_for_ollama
}
trap restore EXIT

echo "[smoke] prerequisites"
command -v sudo >/dev/null || { echo "[smoke] FAIL: sudo not found"; exit 2; }
[ -x "$BIN" ] || { echo "[smoke] FAIL: no release binary at $BIN (cargo build --release)"; exit 2; }
curl -sf --max-time 2 "$API_TAGS" >/dev/null 2>&1 \
    || { echo "[smoke] FAIL: ollama is not even running right now; start it and retry"; exit 2; }

echo "[smoke] stopping ollama"
sudo systemctl stop ollama
sleep 1
echo "[smoke] ollama now: $(systemctl is-active ollama 2>/dev/null || echo stopped)"

echo "[smoke] running ab_parity against the dead endpoint"
timeout 120 "$BIN" "What does the INSTAR wiki say about the R750?" >"$OUT" 2>&1
rc=$?

echo "[smoke] ab_parity exit code: $rc"
echo "[smoke] ---- captured output ----"
cat "$OUT"
echo "[smoke] -------------------------"

if grep -q "Ollama unreachable" "$OUT"; then
    echo "[smoke] ok   : readable 'Ollama unreachable' error text"
else
    echo "[smoke] FAIL : no readable 'Ollama unreachable' error text"
fi
if grep -Eq "panicked at|signal: (SIGSEGV|SIGABRT)" "$OUT"; then
    echo "[smoke] FAIL : binary panicked — that's the bug this smoke guards against"
else
    echo "[smoke] ok   : no panic"
fi
if [ "$rc" -eq 1 ]; then
    echo "[smoke] ok   : exit code 1 (error terminal -> exit 1, as documented)"
else
    echo "[smoke] FAIL : expected exit code 1, got $rc"
fi
if [ "$rc" -eq 1 ] \
    && grep -q "Ollama unreachable" "$OUT" \
    && ! grep -Eq "panicked at|signal: (SIGSEGV|SIGABRT)" "$OUT"; then
    verdict=0
    echo "[smoke] VERDICT: PASS — readable error, no panic, exit 1"
else
    echo "[smoke] VERDICT: FAIL"
fi
exit "$verdict"
