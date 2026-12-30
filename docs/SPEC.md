# seki — Agent Orchestration REPL (v0.2)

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
| **L1 — Attention** | Active prompt / message stream (owned by the host client) | Append-only until explicit `compact(...)`. Optimized for prefix KV-cache hit rate. |
| **L2 — Working Memory** | Immutable typed handle table (`h1`, `app`, `oom_logs`) & named recipes (`fn`) | Append-only bindings per session in the `seki` daemon, persisted atomically under `~/.seki/sessions/<id>-<hash>/` with content-addressed blob spill (`SEKI_SPILL_BYTES`, default `8 KB`) and TTL eviction (`SEKI_SESSION_TTL`, default `168h`). Survives L1 compaction and daemon restarts. |
| **L3 — Cold History** | Append-only turn log (source, receipts, emits, errors) + compaction records | Immutable archive. Queried lazily via `l3.zoom(from, to)` or `l3.search(pattern)` without mutating L1. |
| **Execution Plane** | Persistent Unix-socket Go daemon (`seki daemon`) | Owns sessions, multiplexed SSH transports, background jobs, and structured exit/status metadata. Forwards per-request `cwd` and caller `env`; client disconnect cancels active statements; `seki stop` terminates running jobs. |

---

## 3. Data Model, Literals & Pipeline Semantics

### Core Types & Literals
* **Handle types:** `Blob` (raw bytes) | `Lines` (indexed text) | `Table` (columnar records) | `Record` (key-value map) | `Json` | `Exit` (status, duration, effect class) | `RunningHandle` (live background job) | `Agent` (async sub-agent run) | `Target` (execution capability)
* **Scalars & literals:** `String` (`"..."`, `'...'`, multiline `"""..."""` / `'''...'''`, raw `r"..."` / `r"""..."""` / `` `...` ``), `Int` (including negative literals), `Float`, `Bool` (`true`/`false`), `Duration` (`500ms`, `30s`, `2m`, `1h`), `null`, `List [...]`, `Record { k: v }`.
* **Field, index & slice access (0-based half-open; negative indices supported):**
  `rec.field`, `rec["key"]`, `lines[0]`, `lines[-1]`, `lines[10:30]`, `lines[-20:]`, `tbl[0:5]`.
  `sh`/`bash`/`zsh`/`run` `Lines` handles also expose separate `.stdout` and `.stderr` `Lines` views (and note `stderr=N` in their L1 receipt when `stderr` is non-empty), and preserve trailing newlines on byte-faithful `t.write(...)` round-trips.

### L1 Receipt Format
Every handle-producing expression returns a single receipt line to L1 unless explicitly projected:
```text
h1: Lines(4,820 lines, 312 KB) | exit=0 | 140ms | @readonly
files: Table(25 rows: path, type, size) | exit=0 | 93us | @readonly
```
Receipts include inline schema hints for `Table` columns, `Record` keys, and short `String` values (`<= 120 B`). Rebinding an existing handle name fails static preflight; handles are strictly immutable.

### Expressions & Failable Chaining
* **Structured decoders (constructors, not pipe verbs):** `json(x)`, `jsonl(x)` (standard JSON, with fallback normalizing bare `NaN`/`Infinity`/`-Infinity` tokens outside strings to `null`), `csv(x)`, and `tsv(x)` decode a single `Lines`, `String`, or `Blob` value into a `Record`, `Table`, or `List`. To decode a collection of files/lines, use `| map json` or `| map f => json(local.read(f.path))`.
* **Immutable pipelines (both `| tail 20` and `| tail(20)` are accepted):**
  ```text
  h2 = h1 | where line contains "OOM" | tail 20
  h2 | emit
  ```
  Supported verbs:
  * `where <pred>` or `where x => <expr>` (shorthand like `line contains "OOM" && line not contains "debug"` or inline lambda; ops: `&&`, `||`, `!`, `+`, `-`, `*`, `/`, `contains`, `not contains`, `matches`, `not matches`, `==`, `!=`, `<`, `<=`, `>`, `>=`)
  * `map x => <expr>` or `map <callable>` (transforms `Lines`, `Table`, or `List` using an inline lambda, unary decoder like `| map json`, or 1-arg `fn` recipe; homogeneous `Record` results auto-promote to `Table`)
  * `each x => <expr>` or `each <callable>` (per-item actions/commands; propagates committed effects and roll-forward salvage on failure)
  * `grep <regex> [numbered=true] [context=N] [before=N] [after=N]`
  * `nl` (1-based line numbers; preserves origin line numbers across `slice`/`[a:b]`/`head`/`tail`, as does `| grep ... numbered=true`), `head [N]`, `tail [N]`, `slice <start> [end]`
  * `select col1, col2`, `sort [col] [desc]`, `count`, `count_by [col]` (frequency `Table` sorted descending), `lines`, `unique`, `reverse`
  * `peek [n]` (projects bounded preview to L1 and passes full value, exit metadata, and effect class through unchanged), `emit [max_bytes]` (projects full value up to `max_bytes` to L1, expanding small nested `Record`/`List` structures while keeping bulky handles as 1-line summaries, and passes through; bare `expr | emit` does not auto-bind an `hN` handle)
* **Type safety on operators & sorting:** `+` concatenates `String` only with scalar values (never silently joining handle receipt summaries), and `| sort` validates column names against the `Table` schema.
* **Inline Lambdas & Named L2 Recipes (No Closures):**
  * Lambdas (`x => expr`) are inline-only inside `| map`, `| each`, and `| where`—never stored as L2 handle values.
  * Multi-step reusable logic is factored into immutable named L2 recipes:
    ```text
    fn line_count(t, path) {
      f = t.read(path)
      f | count
    }
    ```
    Recipes are stored by source/AST in the session store (closure-free, plain JSON persistence) and appear in `l2.handles()`.
* **Failable chaining (Verse `?`):** Short-circuiting fallbacks replace `try/except` boilerplate:
  ```text
  cfg = app.read("/etc/app.toml") ? app.read("/etc/app.default.toml") ? fail("no config found")
  ```
* **Explicit L1 Projection (`| emit` & `| peek`):** Data enters the attention window left-to-right via `| emit [max_bytes]` (default `4096`, hard cap `65536`) or `| peek [n]` (default `5`). Oversized `| emit` projections on bound handles are rejected at preflight (and on computed pipelines at runtime) with exact byte counts and a 1-line slice diagnostic; when `x = expr | emit` exceeds the cap at runtime, `x` is salvaged in `FailureReceipt.salvaged_handles` so the agent can slice it without re-running `expr`. `| peek [n]` emits a bounded preview (head + tail for `Lines`, top rows for `Table`/`List`, sampled fields for `Record`) and passes the **full** underlying value unchanged, so `logs = @ro local.exec("...") | peek 5` previews in L1 while keeping the full handle in L2.
* **Layer namespaces:** `l2.handles()` returns a `Table` of bound L2 handles and recipes; `l2.effects()` returns the append-only `effect_log` `Table`; `l3.zoom(...)`, `l3.search(...)`, and `l3.summaries()` inspect L3 cold history.

---

## 4. Effect Classes & Roll-Forward Failure Contract

Every callable declares exactly one honest effect class. Effect annotations are first-class prefix syntax (`@ro` / `@readonly`, `@compensable`, `@irreversible`). There is no `@transactional` illusion for external systems.

| Class | Meaning | Runtime Behavior |
|---|---|---|
| `@readonly` (`@ro`) | Zero external state mutation (`read`, `ls`, `glob`, `grep`, `tools`, `cd`, pipelines, `l2.*`, `l3.*`, `dry_run=true`, `@ro t.sh(...)`/`@ro t.bash(...)`/`@ro t.zsh(...)`) | Freely retryable and skips `effect_log`. Static preflight forbids annotating mutating methods (`write`, `edit`, `kill`) with `@ro`; on shell calls (`sh`/`bash`/`zsh`), `@ro` is self-declared by the caller rather than sandbox-enforced. |
| `@compensable` | Mutates world state; carries an optional best-effort `undo` note. Default for `sh`, `bash`, `zsh`, `run`, `write`, `edit`. | Appended and `fsync`ed to `effects.jsonl` before execution. Never assumed atomic across external systems. |
| `@irreversible` | Destructive or externally visible mutation (`job.kill()`, `@irreversible t.sh(...)`, `@irreversible t.write(...)`, `@irreversible t.edit(...)`) | Checked on the daemon's parsed AST (resolving named `fn` recipes) to trigger the host client approval gate when interactive, and permanently logged in `effects.jsonl`. |

### Failure Salvage (Roll-Forward Semantics)
When statement `k` of an `n`-statement cell fails (or is interrupted via `SIGINT`):
1. Statements `1..k-1` remain bound as immutable L2 handles—no work is discarded.
2. If statement `k` was a non-zero `sh`/`bash`/`zsh`/`run` (or `on_timeout="kill"`), its captured output is still bound into L2 (`salvaged_handles`) and a capped tail preview is included in `FailureReceipt.error`.
3. Statement `k` halts and emits a structured `FailureReceipt` (while still returning any compactions or spawns committed by statements `1..k-1`):
   ```text
   FailureReceipt {
     step: k,
     error: "short, single-fix diagnostic",
     salvaged_handles: { h1: Lines(4820), h2: Table(12 rows) },
     effects_committed: [ { step: 2, class: "@compensable", action: "...", undo: "..." } ]
   }
   ```
4. For expected non-zero exits (e.g., failing test runs), pass `allow_fail=true` on `t.sh(...)`/`t.bash(...)`/`t.zsh(...)` so the handle binds with `exit=N` and the cell continues executing.

---

## 5. Capability Handles & Background Execution

### Typed Targets
`local` is a pre-bound immutable `Target` rooted at the caller's working directory. Execution targets compose cleanly without nested shell escaping, carry an immutable working directory, and reuse multiplexed OpenSSH `ControlMaster` transports under the hood:
```text
sub = local.cd("pkg/cache")        # immutable scoped Target
pve = ssh("pve")
ct  = pve.ct(104)
app = ct.docker("app")

logs = @ro app.sh("cat /var/log/app.log")
```

### Target Methods
* `t.sh(cmd, ...)` / `t.bash(cmd, ...)` / `t.zsh(cmd, ...)` (kwargs: `timeout=30s, on_timeout="kill"|"detach", allow_fail=false, undo="..."`) → `Lines` (or `RunningHandle` on detach; prefix with `@ro` or `@irreversible` to override the `@compensable` default). Preflight verifies local shell availability against the caller's forwarded `PATH`. Output per job is capped (`SEKI_MAX_OUTPUT_BYTES`, default `64 MB`).
* `t.run(cmd, shell="sh"|"bash"|"zsh", timeout=60s, on_timeout="detach")` → `RunningHandle` (detaches immediately if `timeout` is omitted)
* `t.read(path)` → `Lines` (`@readonly`; captures stdout separately from remote stderr)
* `t.write(path, content, dry_run=false)` → `Exit` (`@compensable`; `@readonly` if `dry_run=true`; atomic mode-preserving write on local targets, preserving `Lines` trailing newlines)
* `t.edit(path, old, new, dry_run=false, all=false)` or atomic multi-hunk `t.edit(path, [{old: ..., new: ...}], dry_run=false)` → compact unified-diff `Lines` (`@compensable`; `@readonly` if `dry_run=true`). All hunks are validated for exact match uniqueness before any bytes are written; local edits resolve symlinks before renaming.
* `t.ls(path=".")` → `Table(name, type, size, mode)` (`@readonly`)
* `t.glob(pattern)` → `Table(path, type, size)` (`@readonly`, supports `**` and `{a,b}` brace expansion, skips `.git` unless explicitly targeted)
* `t.grep(pattern, path=".", glob="", context=0, before=0, after=0)` → `Table(path, line, text)` (`@readonly`; `glob` supports `{a,b}` brace expansion; 0 matches returns an empty table with `exit=0`)
* `t.tools()` → `Table(name, path)` (`@readonly`; probes available shells `sh`/`bash`/`zsh` and curated high-leverage CLI binaries on the target)
* `t.cd(dir)` → immutable scoped `Target` (`@readonly`)

### Background & Timeout Control (`RunningHandle`)
Job IDs are unique per daemon run (`j<prefix>-N`). Restored job handles from a previous daemon run are marked `lost_on_restart` and rejected rather than reusing another session's ID; `seki stop` terminates all live daemon jobs. Timeout policy is declared at creation to avoid wasted follow-up tool calls:
```text
job = app.run("cargo test --release", timeout=60s, on_timeout="detach")
```
* `on_timeout="kill"` — terminates the process group, salvages partial output handle + `Exit(timed_out)`.
* `on_timeout="detach"` — leaves the process running in the daemon and returns a `RunningHandle` supporting:
  * `job.status()` → `Record(id, status, exit_code, duration, bytes)`
  * `job.inspect()` → `Record(id, target, cmd, status, exit_code, duration, bytes)`
  * `job.tail(50, stream="all"|"stdout"|"stderr")` → `Lines`
  * `job.wait(30s)` → `Exit`
  * `job.wait_for("regex", timeout=60s)` → `Record(matched, status, line, exit_code, duration, timed_out)`
  * `job.kill()` → `Exit` (`@irreversible`)
* **Concurrent stream combinators** (accept a `List` of `RunningHandle`s or variadic job arguments):
  * `wait_all(jobs, timeout=60s)` → `Table(id, status, exit_code, duration, bytes, tail)`
  * `wait_any(jobs, pattern="", timeout=60s)` → `Record(id, matched, status, line, exit_code, duration, timed_out)`
  * `merge(jobs, tail=50, stream="all"|"stdout"|"stderr")` → chronologically interleaved `Lines` (`[j1] ...`, `[j2:err] ...`)

---

## 6. Sub-Agents & Concurrency

Sub-agents follow a flat **trunk → branch** model (no nested sub-agents; shutting down trunk aborts all active branches). Every spawn primitive returns an immutable `Agent` handle immediately and streams its spawn request mid-cell to the host client (`pi`) so both background fan-out and same-cell `a = fork(...); a.wait()` work seamlessly. Unwaited branches deliver completion notifications back to trunk as steering messages (referencing trunk's bound handle name, waking trunk if idle or steering if working); agents already observed via `a.wait()`, `wait_all()`, or `wait_any()` suppress duplicate steering delivery.

### Spawn Primitives
* **`fork(goal, inputs={}, timeout=5m, max_tokens=0)`** — Inherits trunk's exact L1 prefix (byte-identical system prompt + transcript up through the spawning `assistant` message, with a branch-specific `toolResult` handoff so trunk and branch diverge cleanly without fake user messages) plus a read-only clone of trunk's L2 handles and recipes (and any optional extra `inputs`).
* **`creature(goal, model="", prompt="", inputs={}, timeout=5m, max_tokens=0)`** — Clean L1 slate, optional model selector and prompt addendum, and only the explicitly passed L2 `inputs={...}`.
* **`recall(agent, message, inputs={}, model="", timeout=5m, max_tokens=0)`** — Spawns a fresh immutable `Agent` handle/ID continuing from a terminal agent's persisted `.jsonl` L1 transcript and cloned L2 handles (plus any new `inputs={...}`), keeping the prior `Agent` handle frozen forever.
* **Isolation & Persistence:** Sibling branches never share mutable L2 state; all data transfer is immutable handle-passing. Every child L1 transcript is persisted under `~/.seki/sessions/<parent>/children/<id>.jsonl` (`a1.transcript`) so trunk can inspect derailed branches directly with `jsonl(local.read(a1.transcript))` and `recall` survives restarts. Sub-agents have full `seki` access, including `compact(...)` for their own context.

### Inspecting & Waiting on `Agent` Handles
* `a1.status()` → `Record(id, kind, status, narrative, transcript, tokens, duration)` (`@readonly`)
* `a1.wait(timeout=5m)` → `Record(id, kind, status, narrative, export, salvage, effects, transcript, tokens, duration, timed_out)` (`@readonly`)
* `wait_all(agents, timeout=5m)` → `Table(id, kind, status, narrative, tokens, duration)` (`@readonly`)
* `wait_any(agents, timeout=5m)` → `Record(...)` (`@readonly`, wakes as soon as any branch returns, bails, or stops)
* Field access on terminal `Agent` handles: `a1.id`, `a1.kind`, `a1.export`, `a1.salvage`, `a1.narrative`, `a1.rendered`, `a1.effects`, `a1.transcript`.

### Split Return Channel & `bail`
```text
return_parent(
  narrative="Container app OOMed 3 times since 04:12 UTC; heap capped at 2G.",
  export={ oom_lines: h2, stats: h3 },
  status="completed",  # "completed" | "bailed" | "blocked" | "needs_input"
  template=null,       # optional inline rendering when text saves trunk a call
  bind={}              # zero-hallucination L2 value interpolation for template
)

bail("Cannot access prod DB credentials; need read-only DSN.", export={ partial: h1 })
```
* **Pass-by-reference default:** Bulky types (`Lines`, `Table`, `Blob`) belong in `export`. Trunk receives the concise narrative in L1 plus a 1-line schema summary (`a1.export: { oom_lines: Lines(412), stats: Record }`) bound directly into trunk L2.
* **First-class early exit (`bail`):** `bail(reason, export={...})` is explicit sugar for `return_parent(narrative=reason, export=export, status="bailed")`, giving branches clear permission to stop early on blockers, impossibilities, or questions so trunk can inspect `a1.salvage` and `recall(a1, ...)` with answers.
* **Sub-second preflight on return:** Validates placeholder bindings, export types, status values, and the 4,096-byte narrative cap *before* closing the branch. Violations bounce a 1-line fixable error back to the branch without closing it.
* **Opt-in verification:** `@ro preview(template, bind)` validates and renders a template within a subturn before committing `return_parent`.
* **Partial Return (`stopped` / `timed_out` / `aborted` / `failed`):** Clean `completed` returns expose explicit `a1.export` and omit noisy inherited handles from `a1.salvage`. If a branch stops without calling `return_parent` or `bail`, its status is `"stopped"` with its last assistant message as `narrative` and all of its L2 handles in `a1.salvage` (plus `a1.effects`). Token reporting and `max_tokens` enforcement measure only the branch's incremental delta tokens (excluding inherited `fork`/`recall` prefix totals): if `max_tokens` hits, the host steers the branch once to wrap up via `return_parent`/`bail` before aborting; on hard `timeout`, the branch aborts directly to `PartialReturn` (`timed_out`) with full `salvage` and `effects`. When trunk exits while branches are running, active branches abort; on `pi --resume`, the host reconciles any orphaned or undelivered aborted branches and queues their handle/salvage notices for trunk's next turn (`deliverAs: "nextTurn"`, no unprompted auto-resume).

---

## 7. Compaction, Preflight, Interrupts & Self-Description

* **Chapter-End Compaction (`s1`, `s2`, …):** `compact("summary")` records a numbered chapter summary (`s1`, `s2`, …) covering turns strictly *after* the latest summary up to before the current turn (leaving earlier summaries byte-identical for KV-cache prefix hits), while keeping L2 and raw L3 turns (including emits) untouched (`l3.search`, `l3.zoom`, `l3.summaries()`). Passing `from="s2"` rolls up `s2..sN` + subsequent turns; `from="all"` rolls up all prior chapters. Each `CompactionRecord` deterministically captures a capped snapshot of surviving L2 handles and recipes so the compacted L1 banner tells the model what is still bound without spending model tokens to transcribe names. Host clients like `pi` commit these boundaries via native `context_edit` drafts at `turn_end` while preserving all real user messages verbatim.
* **Sub-Second Preflight:** Every cell passes static checks (syntax, handle resolution, immutability, local shell availability, method/verb names with single-fix hints, kwarg validation, operator/sort safety, and static `emit` caps) before executing any statement. Diagnostics are one line, structured, and single-fix.
* **Interrupts (`SIGINT` / `Esc`):** Disconnecting the client socket cancels the active statement's context immediately, terminates the active command's process group (unless `on_timeout="detach"`), preserves handles from completed prior lines (roll-forward), and keeps L2 intact.
* **Self-Describing Spec (`seki guide`):** The full syntax, types, effect classes, and primitives fit inside a single ~2,000-token `seki guide` output—zero 25-tool JSON schema overhead.
