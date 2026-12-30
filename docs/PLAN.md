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

---

## Group H. Guide Token Budget

- **H1. Trim or tier `seki guide` back toward ~1,200–1,400 tokens:**
  `seki guide` grew to ~8.7 KB (~2,000 tokens in `pi`, ~2,040 tokens over
  classic tools on Turn 1) as sub-agents, stream combinators, and chapter
  compaction landed in `v0.2`. On short 3–6 turn tasks this upfront prompt
  overhead outweighs per-turn tool-call savings. Options to evaluate:
  - Tighten wording and deduplicate examples in `internal/guide/guide.go` while
    keeping a single self-contained guide (zero runtime changes, preserves 100%
    prefix KV-cache stability).
  - Split rare/advanced sections (e.g. sub-agent branches, remote target
    composition, L3 compaction) into on-demand `seki guide <topic>` sub-pages
    linked from a terse 1-line index in the default guide.
  Settled when re-running the Head-to-Head Snapshot shows Turn-1 `seki` prompt
  overhead back near ~1,300 tokens without increasing preflight/runtime error
  rates on live agent tasks.

---

## Group I. Effect Classes & Undo Semantics

- **I1. Whether `@ro` / `@compensable` / `@irreversible` earn their syntax tax:**
  On shell commands, `@ro` is self-declared by the model rather than enforced,
  and `@compensable` `undo` strings are informational notes rather than
  executable inverses. Options to evaluate after real multi-chapter sessions:
  - Log declared `@ro` shell calls in `effect_log` too (tagged declared) so the
    audit trail is complete even when the model mislabels a command.
  - Back local `write`/`edit` `undo` with content-addressed pre-image blobs in
    the existing `blobs/` store, making file undo real.
  - Simplify `@compensable` to `@mutating` (or drop the `@ro` ceremony on shell
    calls) if live sessions show models spend tokens on labels without gaining
    safety or recovery value.
