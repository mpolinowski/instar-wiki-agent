# Phase 8 · Live camera approval flow — verification transcript (Go track)

_Driver: `src/instar-wiki-agent-go/cmd/live_camera/main.go`, run 2026-12-12 12:15 HKT against
the real camera at `http://192.168.2.224/` (admin), LLM `qwen3.8:latest` via Ollama.
Exit code **0**, terminal line `LIVE_CHECK_OK`._

## Why this check exists (the Rust false-positive lesson)

The Rust track's `live_camera_flow.rs` "passed" its live write check only because the target
value was **already** at the desired state — a net-zero write that proved nothing about the
write path. This driver is **state-independent**: it reads the camera first, picks a field that
can genuinely move, moves it through the production approval gate, verifies the move by reading
back, restores the original value, then rejects a fresh plan and verifies the camera did not move.
Nothing here assumes any particular current camera state, so a net-zero outcome is a hard failure
(exit 5), never a pass.

## The four phases (all against the live device)

### 1 · BEFORE (ground truth read)

`cmd="getmdattr"` returned all eight motion-detection areas armed: `enable[1]="1"` … `enable[8]="1"`,
`response="200"`. The driver picks the first area whose `enable` is `"1"` (here: area **1**) as the
movable target, so the approve check can never be net-zero.

### 2 · APPROVE path — value genuinely moved

Query: `Please turn off motion detection for area 1 on the camera.`

The model investigated and proposed a real plan:

```text
[turn] approval planID=3b1b603fe902 changes=[{"command_id": "mdattr", "key": "1", "params": {"enable": "0"}}] expires=600s
[approve] done  "The change was applied successfully. Motion detection area 1 is now disabled (enable = 0), ..."
```

Read-back after the gate approved:

```text
enable[1]="0";   ← was "1" in BEFORE
```

Driver assertion: `VERIFY: all 1 approved change(s) reflected by read-back; 1 value(s) moved vs BEFORE`.
The value moved — this is the write-path proof the net-zero check could never give.

### 3 · REVERT — original state restored through the same gate

A driver-built restore plan (`mdattr` key `1` `enable="1"`) was parked via `core.ValidateChanges` →
`core.ParkPlan` and approved via `agent.Resume`, exercising the real write path. Read-back:

```text
enable[1]="1";   ← restored
```

Driver assertion: `REVERT: original state restored (0 differing lines)`.

### 4 · REJECT path — camera state unchanged

A fresh model-proposed plan (`planID=5e355f52f90b`, same `enable: "0"` change) was **rejected**.
Read before vs after the reject:

```text
REJECT: camera state unchanged (82 lines identical)
```

`enable[1]` remained `"1"` — the reject wrote nothing, exactly as the approval gate's reject branch
promises.

## Gate evidence at close

| Gate | Result |
|---|---|
| `go vet ./...` | clean |
| `go test -count=1 ./...` | `ok instar-wiki-agent-go/core` (133 top-level Test funcs) |
| `uv run pytest tests/ -q` | **103 passed, 0 skipped** |
| `npx vitest run` | **12 passed** |
| `wails build -tags 'production,webkit2_41'` | `instar-wiki-agent` 11,125,984 bytes |

## Notes

- The reject-path query must request a **genuine** change relative to the current state; an inverted
  request ("turn area 1 back on" when it is already on) is correctly refused by the model as a no-op,
  which would leave no plan to reject. The driver reuses the approve-path query to guarantee a real change.
- The 27B model is nondeterministic across runs: one revert re-narration improvised a stray `odattr`
  approval (inert — parked, never approved, never read); a second run produced a clean restore table.
  Neither outcome touches the verified camera state.
- Camera left exactly as found (all areas armed), consistent with the revert phase.