# Go migration report — Python/Streamlit → Go/Wails

*Companion to `go_migration.md`. Each phase/step records: what was done,
issues hit and how they were fixed, wall-clock time taken, and a running
difficulty read-out. The goal is to measure the cost of migrating this app so
the same app can be compared against the Rust/Tauri track
(`rust_migration_report.md`) and a language can be chosen for production.*

Timing note: "time" = wall-clock time the migration work was active in that
phase (includes debugging and fix iteration, excludes waiting on user
decisions). Model calls to local Ollama count since they are part of the work.

Every phase closes with: green gate → plan ticked → report entry → commit.

---

## Phase 0 — Baseline & toolchain

- **Result:** all §2 baseline checks valid on the execution day:
  Go 1.27.3, Node 26.7.0, wails CLI 2.17.0 (bundled binary), GTK 3.24 +
  webkit2gtk-4.1 present, Ollama **v0.40.7** live at `localhost:11434` with
  both models the whole migration needs (`qwen3.8:latest`,
  `qwen3-embedding:0.6b` — the embeddings model matters for Phase 9).
- The optional step (capture reference transcripts) is closed by **reusing**
  the Python-side captures from 2026-10-20
  (`tests/reference_transcripts/python_en_2026-10-20.txt`,
  `python_de_2026-10-20.txt`). They are the ground truth for the Phase 6 A/B
  run; re-running them would add cost without new information, since the Go
  side is what changes, not the Python reference.
- **Issues:** none — the planning pass had already paid every baseline cost.
- **Time taken:** ~5 min (artifact + tool liveness checks; no build run —
  the §2 verification stands as-is).
- **Difficulty read:** trivial. The Go track starts strictly ahead of where
  the Rust track started, because the planning pass executed the entire
  toolchain + network + webkit verification matrix live before a line of
  application code existed.
