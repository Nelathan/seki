# Open design questions

What we are unsure about, the tradeoffs on each axis, and how each question
would be settled. [`SPEC.md`](SPEC.md) states the current runtime contract;
[`RATIONALE.md`](RATIONALE.md) explains why it is shaped that way. See
[`AGENTS.md`](../AGENTS.md) for how this file is worked.

Questions are grouped so a session can take **one group** and leave the rest
alone. Remove groups as they settle.

---

## Group D. L3 Cold History Structure

- **D1. Whether L3 needs anything beyond full-log `search`/`zoom` + chapter summaries:**
  L3 currently stores an immutable append-only turn log and `s1`/`s2` compaction
  records queried via `l3.zoom(from, to)`, `l3.search(pattern)`, and
  `l3.summaries()`. `OptMem`-style binary summary trees remain an unproven idea
  — full L3 search may already be more turn-efficient. Keep this deferred until
  real multi-chapter sessions show concrete friction.

---

## Group G. Remote Target Verification

- **G1. Live SSH / Proxmox CT / Docker integration harness:**
  `ssh(host)`, `.ct(id)`, and `.docker(name)` compose via `ControlMaster` and
  argv today, but need live end-to-end verification (including `ControlPersist`
  stdio behavior, remote `ls` schema parity with `Table(name, type, size, mode)`,
  and remote `grep`/`glob` compatibility inside minimal/Alpine containers).
