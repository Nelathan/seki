# Open design questions

What we are unsure about, the tradeoffs on each axis, and how each question
would be settled. `docs/SPEC.md` states the current runtime contract;
`docs/RATIONALE.md` explains why it is shaped that way. See `AGENTS.md` for how
this file is worked.

Questions are grouped so a session can take **one group** and leave the rest
alone. Nothing here is decided until explicitly closed.

---

## Group A. Implementation language: Rust vs. Go

`seki` v0.1 needs a persistent local daemon, an immutable L2 handle store,
multiplexed remote transports (SSH / Proxmox `pct` / Docker), background job
supervision (`RunningHandle`), a tiny expression parser/preflight checker, and
a single binary (`seki`, `seki guide`, `seki attach`).

Environment note (2026-12-29): `go 1.27.5` (`linux/amd64`) is installed locally;
`rustc`/`cargo` are not currently on `PATH`.

### Axis: Rust vs. Go

| Dimension | Go | Rust |
|---|---|---|
| **Daemon, IPC, process & PTY supervision** | Goroutines + channels + `context.Context` make timeouts, `SIGINT`, `on_timeout="detach"`, and `RunningHandle` supervision trivial and idiomatic. | `tokio` + `async` works well, but lifetime/cancellation ergonomics (`select!`, `Pin`, `Send + 'static`) add ceremony during rapid prototyping. |
| **Remote transports (SSH, Docker, Unix sockets)** | Mature stdlib + `golang.org/x/crypto/ssh` (or shelling out to OpenSSH `ControlMaster`), native Docker HTTP-over-Unix-socket client, trivial JSON/NDJSON IPC. | `russh` / `openssh` crate work, smaller ecosystem, heavier compile times when iterating on transport edge cases. |
| **Parser, preflight & type checker** | Hand-written Pratt/recursive-descent parser (~400–600 LOC) is straightforward; no algebraic sum types (interface + type switch instead). | `enum` + exhaustive `match` + `miette`/span diagnostics make AST, type-checking, effect-checking, and single-fix error messages noticeably cleaner and safer to refactor. |
| **Agent-gated DX iteration speed** | Sub-second incremental builds (`go build`/`go test`) keep the 20-task DX loop fast when tweaking grammar, aliases, and diagnostics. | Slower incremental compiles (though fine for a small crate with minimal deps). |
| **Distribution & binary footprint** | Single static binary, effortless cross-compilation (handy if a remote helper ever runs on a target host). | Single static binary, smaller RSS, zero GC pauses (irrelevant at `seki` daemon scale unless holding huge in-memory `Lines`/`Blob` handles). |
| **Nushell embedding option** | Cannot embed `nu` crates in-process; would talk to `nu` over IPC/subprocess or write a small Go evaluator. | Could in principle reuse `nu-protocol`/`nu-engine` crates, though `nu`'s dependency tree is large and drags compile times up. |

### Open items
- **A1.** Pick the v0.1 implementation language (**Go** vs. **Rust**).
- **A2.** Decide transport strategy for SSH in v0.1: wrap system `ssh` with
  `ControlMaster`/`ControlPersist` (inherits `~/.ssh/config`, ProxyJump,
  agents, Tailscale SSH for free) vs. native SSH library.

---

## Group B. Harness & integration: `pi` vs. `Prime Agent` (reference vs. base)

`seki` is an execution and memory substrate (`SPEC.md` §1–§2), not an LLM API
client or TUI. Deciding how `pi` and `Prime Agent` relate to `seki` splits into
two separate choices: **what to use as a runtime base** vs. **what to use as an
architectural reference**.

### Axis: `pi` vs. `Prime Agent`

| Dimension | `pi` (minimalist coding harness) | `Prime Agent` / RLM (`prime-rl` / `nano-rlm`) |
|---|---|---|
| **What it is** | Minimal interactive agent harness (TypeScript): tiny tool surface, clean extension API, explicit user/model compaction, human-in-the-loop TUI. | Recursive Language Model runtime & eval loop (Python): L1/L2/L3 split, turn-collapsing REPL cells, sub-agent delegation, benchmark/cost harness. |
| **If used as a *base*** | Write a thin `pi` extension exposing one `seki` tool (replacing `bash`) + `seki guide`. You get a daily-driver interactive harness immediately while keeping `seki` itself a standalone daemon/CLI. | Build `seki` inside or as a backend of the RLM loop. Gives automated evals and sub-agent orchestration out of the box, but pulls in Python/IPython assumptions and heavier loop machinery (`RATIONALE.md` §2). |
| **If used as a *reference*** | Copy its minimalism discipline: single-tool surface, trailing-edge range compaction UX, zero bloated JSON schemas. | Copy its memory economics and sub-agent contract: L1/L2/L3 split, pass-by-reference handles, turn-collapsing, and cost/pass-rate measurement methodology. |
| **Boundary risk** | `fork` (warm KV-cache prefix sharing) and `compact(from, to, summary)` touch the host's L1 message stream — a pure tool plugin may need host-level hooks in `pi` for L1 compaction and `fork`. | Tight coupling to one Python harness makes `seki` harder to plug into other hosts (`pi`, Claude Code, MCP clients, standalone CLI). |

### Candidate topologies
1. **Standalone `seki` daemon + CLI/JSON-RPC, wired into `pi` as first host; `Prime Agent` as reference** — matches `RATIONALE.md` §6 ("Wire It as a Single Tool into `pi`"). Cleanest boundary; `fork`/`compact` either use `pi` extension hooks or wait for v0.2.
2. **Fork/extend `pi` directly for L1 (`compact`, `fork`, `creature`, `recall`), calling `seki` daemon for L2/L3 + execution** — full spec coverage end-to-end, at the cost of maintaining a `pi` fork or deeper extension.
3. **Use `Prime Agent` as the initial driver/eval base** — fastest path to automated 20-task benchmark runs and token-cost curves, at the cost of living in Python harness plumbing before getting a daily-driver interactive tool.

### Open items
- **B1.** Pick the primary v0.1 host/base (**`pi` extension/host** vs.
  **`Prime Agent` base** vs. **standalone daemon first, host later**).
- **B2.** Decide where L1-touching primitives (`compact`, `fork`, `creature`,
  `recall`) live in v0.1: strictly in the host harness (leaving `seki` daemon
  focused on L2, L3, preflight, and execution), or orchestrated by `seki`
  talking to LLM APIs directly.

---

## Group C. v0.1 Core Runtime Surface (blocked on A & B)

Once Group A and Group B are chosen, settle the minimum runnable v0.1 slice:

- **C1. Expression runtime:** Custom ~500-LOC evaluator (exact match to
  `SPEC.md` grammar, `?` fallback, effect tags, single-fix diagnostics) vs.
  wrapping Nushell (`nu`).
- **C2. L2 handle store:** On-disk layout, TTL/eviction policy, and typed
  representations (`Blob`, `Lines`, `Table`, `Record`, `Json`, `Exit`,
  `RunningHandle`, `Target`).
- **C3. `seki guide` draft:** Write the ~1,500-token self-describing spec
  early so it serves as the contract for the preflight checker and the 20-task
  agent-gated DX loop.
