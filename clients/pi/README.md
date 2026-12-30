# `seki` client for `pi`

Thin [`pi`](https://github.com/badlogic/pi-mono) extension (`@earendil-works/pi-coding-agent`)
that replaces `pi`'s default `bash`/`read`/`write`/`edit` toolset with a single
`seki` tool backed by the standalone `seki` Go daemon.

## Setup

1. Build and place `seki` on your `PATH` (or export `SEKI_BIN=/path/to/seki`):
   ```bash
   go build -o ~/.local/bin/seki ./cmd/seki
   ```
2. Symlink [`seki.ts`](seki.ts) into `pi`'s extensions directory from the repo root:
   ```bash
   mkdir -p ~/.pi/agent/extensions
   ln -sf "$(pwd)/clients/pi/seki.ts" ~/.pi/agent/extensions/seki.ts
   ```

## What it wires

- **`session_start`:** loads `seki guide` + `seki tools --brief` once and calls `pi.setActiveTools(["seki"])`.
- **`before_agent_start`:** injects `seki guide` (plus the 1-line local CLI tool list) into `event.systemPromptOptions.sections.seki_guide` (stable across turns for prefix KV-caching).
- **Direct daemon RPC:** talks to the standalone `seki` daemon over its Unix socket (`~/.seki/daemon.sock`, auto-starting via `seki ping`), forwarding per-session `ctx.cwd` and caller `env` so multiple `pi` sessions share one persistent daemon cleanly; aborting (`Esc`) destroys the socket and cancels the active command in the daemon.
- **`@irreversible` approval gate:** asks the daemon's AST-based `check_irreversible` RPC (resolving named `fn` recipes and ignoring strings/comments) before prompting via `ctx.ui.confirm(...)` in TUI mode, both in trunk and in sub-agent branches.
- **Async sub-agent branches (`fork`, `creature`, `recall`, `return_parent`, `bail`):** streams mid-cell spawn events from the daemon (`stream_spawns: true`) so both background fan-out and same-cell `spawn + wait` work seamlessly; launches child `AgentSession`s via `createAgentSession` with persisted child JSONL transcripts (`~/.seki/sessions/<parent>/children/<id>.jsonl`), trunk/branch `toolResult` prefix splitting for warm-cache `fork`, L2 handle pass-by-reference, branch-delta token tracking for `max_tokens` and reporting, deduplicated steering delivery (`deliverAs: "steer"`, `triggerTurn: true`, suppressed when trunk already awaited via `wait*`), automatic child abort on `session_shutdown`, and `agent_reconcile` on `session_start` (`deliverAs: "nextTurn"`, `triggerTurn: false`) so `pi --resume` informs trunk of aborted branches and their salvage without auto-resuming.
- **`turn_end` chapter compaction (`bili`-style):** commits `seki`'s `compact("...")` and `compact("...", from="s2"|"all")` directives as `pi`-native `context_edit` boundary entries (via testable `seki_core.ts`), preserving all real user messages verbatim, attaching deterministic surviving L2 handle lists to the banner, and persisting `seki_summary` markers for `--resume` and `--fork`.
- **Commands:** `/seki-compact [all | sN] [-- summary]`, `/seki-summaries`, `/seki-handles`, `/seki-effects`, and `/seki-toggle` (switch between pure `seki` mode and hybrid mode with classic `pi` tools).
