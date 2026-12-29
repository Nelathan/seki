# Open design questions

What we are unsure about, the tradeoffs on each axis, and how each question
would be settled. [`SPEC.md`](SPEC.md) states the current runtime contract;
[`RATIONALE.md`](RATIONALE.md) explains why it is shaped that way. See
[`AGENTS.md`](../AGENTS.md) for how this file is worked.

Questions are grouped so a session can take **one group** and leave the rest
alone. Remove groups as they settle.

---

## Group D. L3 Cold History Structure

- **D1. `OptMem` binary summary tree vs. `bili`-style chaptered archive:**
  L3 currently stores an immutable append-only turn log and compaction records
  queried via `l3.zoom(from, to)` and `l3.search(pattern)`. Whether chapter
  compaction indexes L3 as a binary summary tree (`OptMem`) or a flatter
  chaptered archive (`bili`-like) remains open until real multi-chapter sessions
  show what agents actually query.

---

## Group E. L1-Touching Primitives & Sub-Agent Bridge

- **E1. Wiring `compact`, `fork`, `creature`, `recall`, and `return_parent`:**
  The standalone `seki` daemon owns L2/L3 state, while L1 message history and
  LLM model invocation live in the host client (e.g. `pi`). Open questions:
  - How cleanly `pi`'s `createAgentSession`, `SessionManager.forkFrom()`, and
    compaction hooks support warm-prefix `fork` and chapter-end range
    compaction without requiring a `pi` fork.
  - What minimal host-callback protocol lets the daemon expose `fork` /
    `creature` / `recall` / `return_parent` without leaking `pi`-specific
    assumptions into `seki`.

---

## Group F. L2 Persistence, Disk Spill & TTL

- **F1. Disk-backed L2 handles and restart survival:**
  L2 handles currently live in daemon RAM for the lifetime of the daemon
  process. Open questions:
  - At what byte threshold large `Lines` and `Blob` handles spill to disk under
    `~/.seki/sessions/<id>/` with TTL eviction.
  - Whether session L2/L3 state persists across daemon restarts by default or
    only when explicitly enabled.

---

## Group G. Remote Target Verification & Stderr / Git Ergonomics

- **G1. Live SSH / Proxmox CT / Docker harness & stderr separation:**
  `ssh(host)`, `.ct(id)`, and `.docker(name)` compose via `ControlMaster` and
  argv today, and `exec` merges `stdout`/`stderr` into one `Lines` stream.
  Open questions:
  - Adding an integration test harness against live container/SSH targets.
  - Whether `exec` handles should expose separate `.stdout` / `.stderr` views
    alongside combined `Lines` to eliminate `2>&1` / `2>/dev/null` plumbing.
  - Whether read-only `git` helpers (`status`, `diff`, `log`) earn first-class
    builtins or stay concise via `host.exec("git ...", effect="@readonly")`.
