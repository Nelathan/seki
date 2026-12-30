![seki — Agent Orchestration REPL](https://raw.githubusercontent.com/Nelathan/seki/main/assets/banner.jpg)

# seki

**seki is weird on purpose.**

IPython was shaped around a scientist at a notebook. `seki` replaces the
bash/IPython tool runtime with a persistent Go daemon and expression REPL
shaped around how an LLM actually lives: it pays for everything it looks at,
forgets what it mutated, can't undo the real world, and loses working memory
when context compacts or a kernel restarts.

*seki* (堰 / 関) — *weir / dam* (gating the `stdout` firehose out of active
context) and *checkpoint / barrier* (sub-second preflight checks and explicit
effect boundaries).

## Weird on purpose

| Weird thing | Because the model... |
|---|---|
| 1-line receipts instead of raw output | pays for every token it looks at |
| Immutable bindings (no rebinding) | forgets what it changed, so old summaries stay true |
| Preflight on the whole cell before execution | pays a full turn for every typo or missing shell |
| Failures return what survived + committed effects | can't roll back the real world |
| `compact("...")` as a first-class call | knows best when a thought is finished |
| Explicit `t.sh` / `t.bash` / `t.zsh` + typed targets | shouldn't guess shells or fight nested SSH escaping |

Working state lives in the daemon (disk-backed across compaction and restarts)
so the conversation window becomes disposable instead of acting as RAM.

## Example: read once, compact, keep working

Turn 1 parses a 1,500-line JSONL log into an immutable handle and previews only
the 3 non-INFO events:

```text
logs = jsonl(local.read("events.jsonl"))
errs = logs | where level != "INFO" | peek 5
```

Only 1-line receipts and the bounded `| peek` enter context:

```text
logs: Table(1,500 rows: level, msg, service, ts) | exit=0 | 93us | @readonly
errs: Table(3 rows: level, msg, service, ts) | exit=0 | 364us | @readonly
--- emit: peek: logs | where ---
level  msg                              service  ts
-----  -------------------------------  -------  ---------
ERROR  OutOfMemoryError: heap limit 2G  worker   04:06:52Z
ERROR  OutOfMemoryError: heap limit 2G  worker   04:16:27Z
WARN   token near expiry                auth     04:20:04Z
```

Turn 2 closes the chapter. The model writes only the short summary message;
`seki` deterministically attaches surviving handles and L3 lookup hints (and
the `pi` host keeps all user messages verbatim while collapsing intermediate
tool noise):

```text
s1 = compact("Isolated 3 non-INFO events in events.jsonl: two worker OOMs and one auth warning.")
s1 | emit
```

```text
s1: Record(7 fields: id, from_summary, from_turn, to_turn, summary, handles, l3) | exit=0 | 16us | @readonly
--- emit: s1 ---
{
  id: s1,
  from_summary: ,
  from_turn: 1,
  to_turn: 1,
  summary: Isolated 3 non-INFO events in events.jsonl: two worker OOMs and one auth warning.,
  handles: { logs: Table(1,500 rows: level, msg, service, ts), errs: Table(3 rows: level, msg, service, ts) },
  l3: l3.zoom(1, 1) / l3.search("...")
}
```

Turn 3 answers a new question from `logs` without re-reading `events.jsonl` —
the handle is immutable, so it still means exactly what it meant in Turn 1:

```text
logs | count_by service | emit
```

```text
--- emit: logs | count_by service ---
service  count
-------  -----
auth     501
worker   500
api      499
```

## Quickstart

Requires Go `>=1.24` (zero external dependencies).

```bash
# Build and install
go build -o ~/.local/bin/seki ./cmd/seki

# Print the self-describing language & runtime guide (~2,000 tokens)
seki guide

# Check installed shells and curated CLI tools
seki tools --brief

# Evaluate cells against a persistent session (auto-starts the daemon)
seki eval --session demo 'files = local.glob("**/*.go"); files | head 5 | emit'

# Reuse bound handles across subsequent turns
seki eval --session demo 'files | sort size desc | head 3 | emit'

# Inspect sessions or stop the daemon (stops running background jobs cleanly)
seki sessions
seki stop
```

### Use with `pi`

[`clients/pi/seki.ts`](clients/pi/seki.ts) wires `seki` into
[`pi`](https://github.com/badlogic/pi-mono) as a single tool with `seki guide`
in the cached system prompt, chapter compaction (`compact(...)` / `/seki-compact`),
AST-checked `@irreversible` confirmation prompts, and async trunk→branch
sub-agents (`fork`, `creature`, `recall`). See
[`clients/pi/README.md`](clients/pi/README.md) for setup.

## Status

Early `v0.2` standalone Go core + `pi` client extension.

- **Working today:** Persistent Go daemon & CLI with per-request `cwd`/`env` forwarding and disconnect cancellation; static preflight (immutability, local shell availability, operator/sort safety, single-fix diagnostics); immutable handles & named recipes (`fn`); typed pipelines & decoders (`json`, `jsonl`, `csv`, `tsv`); atomic multi-hunk `edit` & byte-faithful `read`/`write`; roll-forward failure salvage with `fsync`ed pre-execution `effects.jsonl`; disk-backed session persistence (8 KB content-addressed blob spill, restart-safe job IDs, surfaced recovery warnings); L3 archive (`zoom`/`search` including emits) + chapter compaction preserving user messages verbatim; supervised background jobs; and async trunk→branch sub-agents in `pi`.
- **Experimental / open in [`docs/PLAN.md`](docs/PLAN.md):** Live SSH / Proxmox CT / Docker end-to-end verification (currently unit-tested via fake `ssh`), trimming `seki guide` below ~2,000 tokens, and whether self-declared `@ro` / `@compensable` annotations earn their syntax tax on shell calls.
- **Benchmarks:** Not yet published. On short 3–5 turn tasks, `seki` costs roughly the same as classic tools once the ~2,000-token guide is amortized. The real hypothesis — cheaper, safer chapter compaction on long sessions compared against persistent IPython — is still untested.

## Docs

- [`docs/SPEC.md`](docs/SPEC.md) — authoritative v0.2 language and runtime contract.
- [`docs/RATIONALE.md`](docs/RATIONALE.md) — lineage, design philosophy, token economics, and build discipline.
- [`docs/PLAN.md`](docs/PLAN.md) — open design questions.
- [`clients/pi/README.md`](clients/pi/README.md) — `pi` extension setup and commands.

## License

MIT. See [`LICENSE`](LICENSE).
