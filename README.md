# seki

**A minimal, typed, roll-forward orchestration REPL for LLM agents operating on
real systems.**

*seki* (堰 / 関) — *weir / dam* (gating the `stdout` firehose into working
memory) and *checkpoint / barrier* (sub-second preflight checks and explicit
effect boundaries).

`seki` is an execution and memory substrate, not a general-purpose language or
human interactive shell. It treats **KV-cache stability**, **immutable data
handles**, and **failure salvage** as first-class invariants:

- **Data Plane ≠ Attention Plane:** Commands bind immutable, typed handles in
  working memory (L2) and return a one-line metadata receipt to active context
  (L1). Data enters L1 only through explicit, capped `emit(...)` projections.
- **Roll-Forward, Never Fake Rollback:** L2 handles are immutable; external
  effects are tagged honestly (`@readonly`, `@compensable`, `@irreversible`) in
  an append-only `effect_log`. Failures salvage every prior handle so retries
  roll forward with state intact.
- **Append-Only L1 & Cold L3:** Active context stays append-only during work to
  preserve prefix KV-caching, with explicit chapter-end compaction into an
  immutable L3 archive.
- **Typed Capabilities & Cache-Aware Sub-Agents:** Remote hosts, containers,
  and background jobs are session-bound handles (`ssh("pve").ct(104).docker("app")`),
  and sub-agents (`fork`, `creature`, `recall`) return a split channel: a short
  L1 narrative paired with a pass-by-reference L2 export struct.
- **Agent-Gated DX:** When an agent misuses a primitive or misreads an error,
  the fix belongs in the grammar, preflight checker, or diagnostic — not in a
  longer system prompt.

## Status

Early runnable `v0.1` Go core + `pi` client extension:

- Standalone Go daemon, CLI (`seki guide`, `seki eval`, `seki daemon`, `seki sessions`, `seki stop`), Pratt parser, static preflight checker, immutable L2 handle table, append-only `effect_log` & L3 cold history, composable `local`/`ssh`/`ct`/`docker` targets, and supervised `RunningHandle` jobs.
- Thin [`pi`](clients/pi/README.md) extension (`clients/pi/seki.ts`) exposing `seki` as the sole active tool.
- Sub-agents (`fork`, `creature`, `recall`), L2 disk spill/TTL, and L3 indexing (`OptMem` vs. `bili`-style) remain open in [`docs/PLAN.md`](docs/PLAN.md).

## Docs

- [`docs/SPEC.md`](docs/SPEC.md) — authoritative v0.1 architecture, types,
  effect classes, sub-agent primitives, and runtime contract.
- [`docs/RATIONALE.md`](docs/RATIONALE.md) — lineage, design philosophy,
  token economics, end-to-end walkthrough, and v0.1 build discipline.

## License

MIT. See [`LICENSE`](LICENSE).
