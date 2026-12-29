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

- **`session_start`:** loads `seki guide` once and calls `pi.setActiveTools(["seki"])`.
- **`before_agent_start`:** injects `seki guide` into `event.systemPromptOptions.sections.seki_guide` (stable across turns for prefix KV-caching).
- **Per-session `cwd` isolation:** forwards `ctx.cwd` via `seki eval --cwd` so multiple `pi` sessions in different directories share one persistent daemon cleanly.
- **`@irreversible` approval gate:** prompts via `ctx.ui.confirm(...)` in TUI mode before running cells tagged `@irreversible` or calling `.kill(...)` (ignoring matches inside comments and string literals).
- **Commands:** `/seki-handles`, `/seki-effects`, and `/seki-toggle` (switch between pure `seki` mode and hybrid mode with classic `pi` tools).
