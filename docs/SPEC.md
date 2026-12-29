# seki — Agent Orchestration REPL (v0.1)

A minimal, typed, roll-forward orchestration REPL designed for LLM agents operating on real systems. Not a general-purpose programming language and not a human interactive shell—an execution and memory substrate that treats **KV-cache stability**, **immutable data handles**, and **failure salvage** as first-class invariants.

---

## 1. Core Invariants

1. **Data Plane ≠ Attention Plane:** Execution never dumps raw `stdout` into the model's context (L1). Every command binds an immutable, typed handle in working memory (L2) and returns a one-line metadata receipt to L1.
2. **Roll-Forward, Never Fake Rollback:** L2 handles are immutable; external side effects are never rollbackable. Failures preserve every handle bound prior to the fault alongside an honest side-effect audit log so retries roll forward with state intact.
3. **Append-Only L1:** Active context is strictly append-only during work to preserve prefix KV-caching. Compaction is explicit, range-scoped, and triggered by user or model at natural chapter boundaries.
4. **Split Return Channel:** Sub-agents return a narrative summary (L1) paired with a typed, schema-inspectable export struct (L2) passed by reference.
5. **Typed Capabilities Over Nested Quoting:** Remote hosts, containers, and processes are session-bound capability handles, not escaped shell strings.
6. **Agent-Gated DX:** Whenever an agent misuses a primitive or misreads an error, the fix belongs in the REPL's grammar, preflight checker, or diagnostic—not in a longer system prompt.

---

## 2. Four-Layer Architecture

| Layer | Role | Mutability & Retention |
|---|---|---|
| **L1 — Attention** | Active prompt / message stream | Append-only until explicit `compact(...)`. Optimized for prefix KV-cache hit rate. |
| **L2 — Working Memory** | Immutable typed handle table (`h1`, `app`, `oom_logs`) | Append-only bindings per session/agent. Survives L1 compaction and `recall` (TTL-backed on disk/daemon). |
| **L3 — Cold History** | Append-only event log + `OptMem`-style binary summary tree | Immutable archive. Queried lazily via `l3.zoom(range)` or `l3.search(pattern)` without mutating L1. |
| **Execution Plane** | Persistent local/remote daemon (Rex-style) | Owns multiplexed transports, background jobs, PTYs, and structured exit/status metadata. Survives disconnects and `SIGINT`. |

---

## 3. Data Model & Pipeline Semantics

### Core Types
`Blob` (raw bytes) | `Lines` (indexed text) | `Table` (columnar records) | `Record` (key-value map) | `Json` | `Exit` (status, duration, effect class) | `RunningHandle` (live background job) | `Target` (execution capability)

### L1 Receipt Format
Every handle-producing expression returns a single receipt line to L1 unless explicitly projected:
```text
h1: Lines(4,820 lines, 312 KB) | exit=0 | 140ms | @readonly
```

### Expressions & Failable Chaining
* **Immutable pipelines (Nushell-style):**
  ```text
  h2 = h1 | where line contains "OOM" | tail 20
  ```
* **Failable chaining (Verse `?`):** Short-circuiting fallbacks replace `try/except` boilerplate:
  ```text
  cfg = app.read("/etc/app.toml") ? app.read("/etc/app.default.toml") ? fail("no config found")
  ```
* **Explicit L1 Projection:** Data only enters the attention window via `emit(expr, max_bytes=4096)`. Oversized projections are rejected at preflight with a 1-line size/slice diagnostic.

---

## 4. Effect Classes & Roll-Forward Failure Contract

Every callable declares exactly one honest effect class. There is no `@transactional` illusion for external systems.

| Class | Meaning | Runtime Behavior |
|---|---|---|
| `@readonly` | Zero external state mutation | Freely retryable, parallelizable, and cacheable. |
| `@compensable` | Mutates world state; declares a best-effort inverse recipe (`undo`) | Logged to the session's `effect_log` before execution. Never assumed atomic. |
| `@irreversible` | Destructive or externally visible mutation (deletes, deploys, external messages) | Supports `dry_run=true` or human approval gate; permanently logged in `effect_log`. |

### Failure Salvage (Roll-Forward Semantics)
When statement `k` of an `n`-statement cell fails (or is interrupted via `SIGINT`):
1. Statements `1..k-1` remain bound as immutable L2 handles—no work is discarded.
2. Statement `k` halts and emits a structured `FailureReceipt`:
   ```text
   FailureReceipt {
     step: k,
     error: "short, single-fix diagnostic",
     salvaged_handles: { h1: Lines(4820), h2: Table(12 rows) },
     effects_committed: [ { step: 2, class: "@compensable", action: "...", undo: "..." } ]
   }
   ```
3. The agent inspects the salvaged handles and committed effects, then rolls forward—retrying smarter, invoking an explicit `undo`, or branching—rather than pretending the prior execution never happened.

---

## 5. Capability Handles & Background Execution

### Typed Targets
Execution targets compose cleanly without nested shell escaping and reuse multiplexed transports under the hood:
```text
pve = ssh("pve")
ct  = pve.ct(104)
app = ct.docker("app")

logs = app.exec("cat /var/log/app.log")
```

### Background & Timeout Control
Timeout policy is declared at creation to avoid wasted follow-up tool calls:
```text
job = app.run("cargo test --release", timeout="60s", on_timeout="detach")
```
* `on_timeout="kill"` — terminates the process, returns partial output handle + `Exit(timed_out)`.
* `on_timeout="detach"` — leaves the process running in the daemon and returns a `RunningHandle` supporting `job.status()`, `job.tail(50)`, `job.wait("30s")`, `job.inspect()`, and `job.kill()`.

---

## 6. Sub-Agents & Concurrency

### Spawn Primitives
* **`fork(goal, budget=...)`** — Inherits the parent's exact L1 prefix (warm KV-cache hit) plus a **read-only snapshot** of parent L2 handles. Ideal for speculative branches and deep debugging where parent context is already paid for.
* **`creature(goal, model=..., prompt=..., inputs={...}, budget=...)`** — Clean L1 slate, dedicated model/effort tier, and explicitly passed read-only L2 handles (`inputs`). Ideal for noisy log scanning, broad codebase reads, or specialized subtasks on cheaper models.
* **`recall(agent_id, message)`** — Wakes a finished, timed-out, or failed sub-agent with **both** its L1 transcript and its frozen L2 handle table intact. Eliminates re-fetching and re-parsing when a follow-up question arises.
* **Isolation Rule:** Sibling `fork`s and `creature`s never share mutable L2 state. All parent-child data transfer is immutable handle-passing.

### Split Return Channel
```text
return_parent(
  narrative="Container app OOMed 3 times since 04:12 UTC; heap capped at 2G.",
  export={ oom_lines: h2, stats: h3 },
  template=None,   # optional inline rendering when text saves parent a call
  bind={}          # zero-hallucination L2 value interpolation for template
)
```
* **Pass-by-reference default:** Bulky types (`Lines`, `Table`, `Blob`) belong in `export`. Parent receives the narrative in L1 plus a 1-line schema summary (`child_1.export: { oom_lines: Lines(412), stats: Record }`) bound directly into parent L2.
* **Sub-second preflight on return:** Validates placeholder bindings, export types, and narrative byte budget *before* closing the child. Violations bounce a 1-line fixable error back to the child.
* **Opt-in verification:** `@readonly preview(template, bind)` is available if the child wants to check formatting within a subturn before committing `return_parent`, without adding a mandatory turn on the happy path.
* **Partial Return on Failure:** If a sub-agent hits its budget, times out, or aborts, the runtime automatically emits a `PartialReturn` containing its last known state, its `salvaged_handles` (L2), and its `effects_committed` log—preserving the ability to `recall` or salvage directly from parent L2.

### Optional Orchestra Inspection (Dormant by Default)
Not injected into default workflows (strict parent-child trees remain the norm), but exposed by the daemon if needed:
* `orchestra.ls()` → `@readonly Table(id, parent, status, goal, tokens)`
* `orchestra.msg(id, text)` → async inbox message delivery

---

## 7. Compaction, Preflight, Interrupts & Self-Description

* **Chapter-End Compaction:** `compact(from_turn, to_turn, summary)` replaces a completed range in L1 with `summary`, archives the raw turns into the L3 binary tree, and leaves L2 untouched. Best invoked at the trailing edge of a finished subtask so downstream KV-cache prefixes are never invalidated.
* **Sub-Second Preflight:** Every cell passes static checks (syntax, handle resolution, effect permissions, projection caps) before executing any mutating effect. Diagnostics are one line, structured, and single-fix.
* **Interrupts (`SIGINT` / `Esc`):** Cancels the active statement, preserves handles from completed prior lines (roll-forward), keeps daemon jobs and L2 intact.
* **Self-Describing Spec (`seki guide`):** The full syntax, types, effect classes, and primitives fit inside a single ~1,500-token `guide` output—zero 25-tool JSON schema overhead.
