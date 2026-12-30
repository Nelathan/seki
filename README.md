![seki — Typed Roll-Forward Agent REPL](https://raw.githubusercontent.com/Nelathan/seki/main/assets/banner.jpg)

# seki

**A minimal, typed, roll-forward orchestration REPL for LLM agents operating on
real systems.**

*seki* (堰 / 関) — *weir / dam* (gating the `stdout` firehose into working
memory) and *checkpoint / barrier* (sub-second preflight checks and explicit
effect boundaries).

`seki` is a standalone Go daemon and expression runtime, not a general-purpose
programming language or human interactive shell. It replaces stateless `bash` +
20-tool JSON schemas with a single typed REPL designed around **KV-cache
stability**, **immutable data handles**, and **roll-forward failure salvage**.

## Why seki

- **Data Plane ≠ Attention Plane:** Commands bind immutable, typed handles
  (`Lines`, `Table`, `Record`, `Json`, `RunningHandle`, `Agent`, `Target`) in working
  memory (L2) and return a one-line metadata receipt to active context (L1).
  Data enters L1 only through explicit, byte-capped `| emit` or `| peek` projections.
- **Roll-Forward, Never Fake Rollback:** L2 handles are immutable; external
  mutations are logged honestly (`@readonly`, `@compensable`, `@irreversible`)
  in an append-only `effect_log`. When step `k` fails, handles `1..k-1` (plus
  any non-zero command output) are salvaged so the agent rolls forward without
  re-fetching completed work.
- **Typed Capabilities Over Nested Quoting:** Local directories, multiplexed
  SSH hosts, Proxmox containers, Docker containers, and background jobs compose
  as session-bound handles (`ssh("pve").ct(104).docker("app")`) with zero shell
  escaping layers.
- **Agent-Gated DX:** The entire language fits in one ~2,000-token `seki guide`
  call. Every cell passes sub-second static preflight with single-fix
  diagnostics before any mutating statement executes.

## Example

One cell searches a 1,500-line log, greps across Go files, runs a failing test
suite without aborting, and projects only the relevant rows into L1:

```text
logs  = jsonl(local.read("logs/events.jsonl")) | where level != "INFO" | peek 5
hits  = local.grep("ExpiresAt", path="pkg", glob="*.go")
test1 = @ro local.exec("go test ./...", allow_fail=true, timeout=60s)

hits  | emit
test1 | emit
```

Only 1-line receipts and explicit `| peek` / `| emit` projections enter L1:

```text
logs: Table(2 rows: ts, level, service, msg) | exit=0 | 1ms | @readonly
hits: Table(3 rows: path, line, text) | exit=0 | 70us | @readonly
test1: Lines(7 lines, 273 B) | exit=1 | 140ms | @readonly
--- emit: peek: jsonl(...) | where level != "INFO" ---
...
```

Surgical, atomic multi-hunk edits work across local or remote targets and
return a compact diff handle:

```text
diff = local.edit("pkg/cache/cache.go", [
  { old: "time.Now().Add(-s.ttl)", new: "time.Now().Add(s.ttl)" },
  { old: "return len(s.entries)",  new: "return s.activeLen()" }
])
diff | emit
```

## Quickstart

Requires Go `>=1.24` (zero external dependencies).

```bash
# Build and install
go build -o ~/.local/bin/seki ./cmd/seki

# Print the self-describing language & runtime guide (~2,000 tokens)
seki guide

# Evaluate cells against a persistent session (auto-starts the daemon)
seki eval --session demo 'files = local.glob("**/*.go"); files | head 5 | emit'

# Reuse bound L2 handles across subsequent turns
seki eval --session demo 'files | sort size desc | head 3 | emit'

# Inspect local CLI tools, sessions, or stop the daemon
seki tools --brief
seki sessions
seki stop
```

### Use with `pi`

`clients/pi/seki.ts` is a thin extension for
[`pi`](https://github.com/badlogic/pi-mono) that replaces the default
`bash`/`read`/`write`/`edit` toolset with a single `seki` tool backed by the
standalone daemon, injects `seki guide` into the KV-cache-stable system prompt,
and wires `@irreversible` confirmation prompts. See
[`clients/pi/README.md`](clients/pi/README.md) for setup.

## Architecture

| Component | Path | Responsibility |
|---|---|---|
| CLI | [`cmd/seki/main.go`](cmd/seki/main.go) | `guide`, `tools`, `eval`, `ping`, `daemon`, `sessions`, `stop` |
| Daemon | [`internal/daemon/`](internal/daemon/daemon.go) | Persistent Unix-socket JSON-RPC server (`~/.seki/daemon.sock`) with per-request `cwd` |
| Language & Preflight | [`internal/lang/`](internal/lang/parser.go), [`internal/preflight/`](internal/preflight/preflight.go) | Lexer (multiline/raw strings, negative indices), Pratt parser, static validator |
| Runtime & Store | [`internal/eval/`](internal/eval/eval.go), [`internal/store/`](internal/store/store.go), [`internal/val/`](internal/val/val.go) | Immutable L2 handles & named recipes (`fn`), typed pipelines (`map`/`each`/`where`), roll-forward salvage, `effect_log`, disk spill & restart persistence, L3 archive |
| Execution Plane | [`internal/exec/`](internal/exec/runner.go) | Composable `local`/`ssh`/`ct`/`docker` targets, `edit`/`grep`/`glob`, supervised `RunningHandle` jobs (`wait_for`, `tail`, `kill`) |
| `pi` Client | [`clients/pi/`](clients/pi/seki.ts) | Thin TypeScript extension hiding classic tools behind `seki` |

## Status

Runnable `v0.2` standalone Go core + `pi` client extension.

- **Implemented:** Persistent daemon & CLI (`guide`, `tools`, `eval`, `ping`, `daemon`, `sessions`, `stop`), expression runtime & static preflight, first-class `@ro`/`@compensable`/`@irreversible` prefix annotations, native duration literals (`500ms`, `30s`, `2m`), `null`, pre-bound `local`, symmetric `l2.*`/`l3.*` namespaces, immutable L2 handles with inline schema peeks & `| peek`/`| emit` (expanding small nested `Record`/`List` structures and salvaging named bindings on cap overflow), Tier 1 inline pipeline lambdas (`map`, `each`, `where` with `&&`/`||`/`!` and arithmetic) + point-free `| map <callable>`, Tier 2 immutable named L2 recipes (`fn`), structured decoder constructors (`json`/`jsonl` with `NaN`/`Infinity` fallback, `csv`, `tsv`), typed pipelines (`where`, `grep` with context & origin line numbers, `nl` preserving slice offsets, `slice`, `select`, `sort`, `count`, `count_by`, `lines`, `unique`, `reverse`), `?` fallback, roll-forward `FailureReceipt` salvage, `effect_log`, `.stdout`/`.stderr` stream views on `exec`/`run` handles, disk-backed session persistence with content-addressed blob spill & TTL eviction, L3 `zoom`/`search`/`summaries` + `s1`/`s2`-addressed chapter `compact(...)` wired to `pi` `context_edit` boundaries (`/seki-compact`), composable `local`/`ssh`/`ct`/`docker` targets with `cd`, `read`/`write`/`edit`/`ls`/`glob`/`grep` (with `{a,b}` brace expansion)/`tools`/`exec`/`run`, supervised `RunningHandle` (`status`, `inspect`, `tail`, `wait`, `wait_for`, `kill`) + concurrent stream combinators (`wait_all`, `wait_any`, `merge`), async trunk→branch sub-agents (`fork`, `creature`, `recall`, `return_parent`, `bail`, `@ro preview`, `Agent` `wait`/`status`/`export`/`salvage`/`transcript`) wired end-to-end in `pi` with mid-cell spawn streaming, persisted child JSONL transcripts, branch-delta token limits, deduplicated steering delivery, and `pi --resume` reconciliation.
- **Open in [`docs/PLAN.md`](docs/PLAN.md):** Live SSH/CT/Docker integration verification, trimming/tiering the `seki guide` token budget, and whether L3 ever needs indexing beyond full-log `search`/`zoom` + chapter summaries.

### Head-to-Head Snapshot (`seki` vs. classic `pi` tools)

Measured on `google/gemini-helium` across 3 tasks (`v0.2`, 6/6 verified passes):

| Task | Mode | Turns | Tool Calls (Err) | KV Cache Hit | Wall Time | Cost |
|---|---|---:|---:|---:|---:|---:|
| 4,000-line log + 1,500-line JSONL triage | `seki` | 3 | 2 (0) | 32.6% | 8.2s | $0.021 |
| | `classic` | 3 | 3 (0) | 18.5% | 7.8s | $0.019 |
| Multi-file Go bugfix & test loop | `seki` | 4 | 3 (0) | 36.6% | 8.4s | $0.023 |
| | `classic` | 5 | 7 (1) | 13.3% | 9.2s | $0.021 |
| 25-file JSON config audit & batch edit | `seki` | 4 | 3 (0) | 33.9% | 10.2s | $0.025 |
| | `classic` | 5 | 7 (0) | 31.5% | 8.1s | $0.027 |

**Takeaway:** `seki` cuts tool calls by **53%** (8 vs. 17) with **0 errors**,
uses fewer or equal turns on every task (11 vs. 13), and achieves higher
KV-cache hit rates on every task (32.6%–36.6% vs. 13.3%–31.5%) at near-parity
total cost ($0.069 vs. $0.067, and cheaper on the 25-file batch audit). On
short 3–5 turn tasks, injecting the ~2,000-token `seki guide` still adds
upfront prompt tokens relative to classic tools; `seki`'s token savings
compound over longer multi-chapter sessions and large-output triage.

## Docs

- [`docs/SPEC.md`](docs/SPEC.md) — authoritative v0.2 language and runtime contract.
- [`docs/RATIONALE.md`](docs/RATIONALE.md) — lineage, design philosophy, token economics, and build discipline.
- [`docs/PLAN.md`](docs/PLAN.md) — open design questions.
- [`clients/pi/README.md`](clients/pi/README.md) — `pi` extension setup and commands.

## License

MIT. See [`LICENSE`](LICENSE).
