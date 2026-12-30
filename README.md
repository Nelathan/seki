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
  mutations are recorded with declared effect classes (`@readonly`,
  `@compensable`, `@irreversible`) in a session `effect_log`. When step `k`
  fails, handles `1..k-1` (plus any non-zero command output) are salvaged so
  the agent rolls forward without re-fetching completed work.
- **Typed Capabilities Over Nested Quoting:** Local directories and background
  jobs compose cleanly as handles; remote SSH, Proxmox CT, and Docker targets
  (`ssh("pve").ct(104).docker("app")`) are wired and currently experimental.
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

Early `v0.2` standalone Go core + `pi` client extension.

- **Implemented:** Persistent daemon & CLI, expression runtime & static preflight, immutable L2 handles & named recipes (`fn`), typed pipelines & decoders (`json`, `jsonl`, `csv`, `tsv`), roll-forward failure salvage, disk-backed session persistence, L3 history & chapter compaction wired into `pi`, supervised background jobs, and async trunk→branch sub-agents.
- **Experimental / in progress:** Remote `ssh`/`ct`/`docker` target parity, compaction edge cases, and durability/perf hardening tracked in [`docs/PLAN.md`](docs/PLAN.md).
- **Benchmarks:** Early. On short 3–5 turn tasks `seki` costs about the same as classic tools once the ~2,000-token `seki guide` is included. Longer multi-chapter sessions (where L2 handle reuse across compaction is the actual thesis) are not yet benchmarked.

## Docs

- [`docs/SPEC.md`](docs/SPEC.md) — authoritative v0.2 language and runtime contract.
- [`docs/RATIONALE.md`](docs/RATIONALE.md) — lineage, design philosophy, token economics, and build discipline.
- [`docs/PLAN.md`](docs/PLAN.md) — open design questions.
- [`clients/pi/README.md`](clients/pi/README.md) — `pi` extension setup and commands.

## License

MIT. See [`LICENSE`](LICENSE).
