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

- **E1. `bili`-style range compaction (`compact`) & sub-agent host bridge (`fork`, `creature`, `recall`, `return_parent`):**
  The standalone `seki` daemon owns L2/L3 state, while L1 message history and
  LLM model invocation live in the host client (e.g. `pi`). Open questions:
  - **Range compaction in `pi`:** `pi`'s native `CompactionEntry` is prefix-only
    (`firstKeptEntryId` collapses everything before a boundary). Supporting
    `bili`-style range compaction `[from_turn, to_turn]` without forking `pi`
    has two viable hook paths—transient projection via `pi.on("context")` +
    custom session entries vs. persistent `agent_before_settle` `context_edit`
    entries—with distinct KV-cache and TUI/transcript tradeoffs.
  - **Host-callback protocol for sub-agents:** What minimal callback contract
    lets the daemon expose `fork` / `creature` / `recall` / `return_parent`
    without leaking `pi`-specific assumptions into `seki`.

---

## Group G. Remote Target Verification & Git Ergonomics

- **G1. Live SSH / Proxmox CT / Docker harness & optional git helpers:**
  `ssh(host)`, `.ct(id)`, and `.docker(name)` compose via `ControlMaster` and
  argv today. Open questions:
  - Adding an integration test harness against live container/SSH targets.
  - Whether read-only `git` helpers (`status`, `diff`, `log`) earn first-class
    builtins or stay concise via `host.exec("git ...", effect="@readonly")`.
