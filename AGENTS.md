# AGENTS.md

Operating contract for agents in the `seki` repo.

## Docs

- `README.md` — public overview and status.
- `docs/SPEC.md` — authoritative current runtime and language contract, present
  tense, **no history**. When a rule changes, state only the new rule and its
  mechanism.
- `docs/RATIONALE.md` — lineage, design philosophy, token economics, and v0.1
  build discipline.
- @docs/PLAN.md — grouped open design questions. Read before proposing
  architecture or writing runtime code; remove closed questions as they settle.

## Engineering discipline

- **Reality wins over docs.** Nothing is settled because it is written down.
  When real agent usage contradicts a rule, move the rule and fix the wrong
  claim where it lives.
- **Agent-gated DX.** When an agent misuses a primitive, guesses a method name
  wrong, or hits an unclear error, fix the grammar, preflight checker, or
  diagnostic — do not paper over it with a longer system prompt.
- **Hold exploration spaces open.** When the user frames axes or alternatives,
  map cost, prerequisites, and tradeoffs so he picks the direction; recommend a
  first path only when asked.
- **Release quality is honest about limits, not bulletproof.** Clear boundaries
  beat defensive scaffolding. Respect the explicit non-goals in
  `docs/RATIONALE.md`.

## Working with this user

- **Discuss open design questions before building.** "We could do X or Y" maps
  the space; it is not permission to build X. When his feedback simplifies a
  design, stop and let him review before building on it.
- **Respect his leanings without laundering choices.** He leans minimal,
  faithful-to-spec, and distrusts green tests over dead code paths. Flag
  divergences out loud.
- **Clear and direct.** Skip status-diary preambles and rule recitations.
  Before a batch of tool calls, say in one sentence what is being checked and
  why; surface findings as they land.
- **One coherent change per commit.** Do not bundle a design change, a refactor,
  and an unrelated doc edit. Commit messages explain *why*, not what the diff
  already shows.

## Code style

- Every line earns its place. No speculative flags, adapters, or dead compat
  paths.
- Keep the v0.1 surface small and runnable; let real tasks shape what gets
  added.
- Comments explain non-obvious invariants, protocol contracts, and failure
  modes — never obvious code.
