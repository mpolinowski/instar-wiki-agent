# Rust migration report — Python/Streamlit → Rust/Tauri

*Companion to `rust_migration.md`. Each phase records: what was done, issues hit
and how they were fixed, wall-clock time taken, and a running difficulty
read-out. The goal is to measure the cost of migrating this app so the same
app (or a more complex one) can be compared across languages.*

Timing note: "time" = wall-clock time the migration work was active in that
phase (includes debugging and fix iteration, excludes waiting on user
decisions). Model calls to local Ollama count since they are part of the work.

---

## Phase 0 — Baseline & toolchain

- **Result:** all §2 baseline checks re-confirmed on the execution day:
  Rust 1.98.1, Node 26.7.0, Ollama v0.40.6 at `localhost:11434`, and the
  Python reference app runs green.
- The optional step (capture reference transcripts) was executed so the Phase 6
  A/B parity run has a concrete baseline:
  - `tests/reference_transcripts/python_en_2026-10-20.txt` — EN question,
    `E2E_PASS`, protocol `thinking → search×3 → 815 tokens → done`.
  - `tests/reference_transcripts/python_de_2026-10-20.txt` — DE question,
    `E2E_PASS` on retry, protocol `thinking → search → 642 tokens → done`.
- **Issues:**
  1. *The first German e2e run of the Python reference app failed* with
     `error: 'NoneType' object has no attribute 'language'` — the evaluator's
     structured-output call returned `None` for one prompt (model
     non-determinism of `qwen3.8:latest`, the tool call sometimes missing).
     Retry succeeded. **Impact on the port:** the Rust evaluator must treat
     "no tool call returned" as a retryable condition rather than crashing
     (the Python version propagates an ugly `AttributeError` into the UI).
     Recorded as a known reference-implementation quirk, not fixed in Python.
- **Time taken:** ~10 min (toolchain re-check + 3 live runs incl. one retry).
- **Difficulty read:** trivial; everything the plan assumed is present.

---
