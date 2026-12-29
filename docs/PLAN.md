# Open design questions

What we are unsure about, the tradeoffs on each axis, and how each question
would be settled. `docs/SPEC.md` states the current runtime contract;
`docs/RATIONALE.md` explains why it is shaped that way. See `AGENTS.md` for how
this file is worked.

Questions are grouped so a session can take **one group** and leave the rest
alone. Nothing here is decided until explicitly closed.

---

## Closed decisions

- **Group A — Language: Go (2026-12-29).** Chosen for fast incremental compiles
  during the agent-gated DX loop and native goroutines/`context.Context` for
  daemon supervision, timeouts, `SIGINT`, and `RunningHandle`. A later port to
  Rust (or Blood) remains an option once the semantics settle.
- **Group B — Architecture split: Standalone `seki` daemon + CLI/JSON-RPC,
  with `pi` as Client #1 (2026-12-29).** `seki` owns L2, L3, preflight,
  capabilities, `effect_log`, and roll-forward salvage with zero host
  assumptions. `pi` plugs in as a thin extension (`clients/pi/`) using
  `setActiveTools(["seki"])` so we get a daily-driver TUI without compromising
  the standalone substrate. `Prime Agent` remains a reference for memory
  economics and evals.

---

## Group C. v0.1 Core Runtime Surface (active)

- **C1. Expression runtime:** Build a small, purpose-built Go lexer, Pratt
  parser, static preflight checker, and immutable typed pipeline evaluator
  (`Lines`, `Table`, `Record`, `Json`, `Blob`, `Exit`, `RunningHandle`,
  `Target`; `|`, `?`, `emit`, capability calls) rather than wrapping `nu`.
- **C2. SSH transport:** Wrap system `ssh` with `ControlMaster`/`ControlPersist`
  multiplexing so `~/.ssh/config`, `ProxyJump`, agents, and Tailscale SSH work
  out of the box, composing cleanly with `.ct(id)` (`pct exec`) and
  `.docker(name)` (`docker exec`) via argv (zero nested shell quoting).
- **C3. `seki guide`:** Ship the ~1,500-token self-describing spec as a first-
  class CLI command and test it directly in an LLM DX loop (Gemini Helium).

---

## Group D. L3 Cold History Structure (open)

- **D1. `OptMem` binary summary tree vs. `bili`-style chaptered archive:**
  `OptMem` is not decided. L3 starts as an immutable append-only event log with
  `l3.zoom(range)` and `l3.search(pattern)`; whether compaction indexes L3 as a
  binary summary tree (`OptMem`) or a simpler chaptered/flat archive (`bili`-like)
  will be decided after real multi-chapter sessions show what agents actually
  query.

---

## Group E. `pi` Client & Sub-Agent Bridge (next, after Group C)

- **E1. `clients/pi/` extension:** Thin TypeScript extension hiding built-in
  tools (`setActiveTools(["seki"])`), forwarding cells to the `seki` daemon,
  and wiring `@irreversible` approval gates to `ctx.ui.confirm()`.
- **E2. L1-touching primitives (`compact`, `fork`, `creature`, `recall`):**
  Validate how cleanly `pi`'s `createAgentSession` + `SessionManager.forkFrom()`
  and compaction hooks support warm-prefix `fork` and chapter-end range
  compaction without needing a `pi` fork.
