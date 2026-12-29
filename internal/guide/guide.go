package guide

// Text is the ~1,200-token self-describing v0.1 spec printed by `seki guide`.
// Keep it exact to implemented behavior; never advertise unimplemented calls.
const Text = `# seki v0.1 — Agent Orchestration REPL Guide

seki separates the Data Plane (L2 immutable handles) from the Attention Plane
(L1 context). Commands never dump raw stdout into L1; every binding returns a
one-line metadata receipt:

  h1: Lines(4,820 lines, 312 KB) | exit=0 | 140ms | @readonly

To read data into L1, slice it in L2 and project explicitly with emit(...).

## 1. Statements & Immutable L2 Handles
- One or more statements per cell, separated by newlines or ';'.
- Bind a named handle:   logs = host.exec("dmesg")
- Unnamed expression:    host.exec("uptime")   # auto-binds h1, h2, ...
- Handles are IMMUTABLE. Rebinding an existing name fails preflight; pick a new
  name (e.g. logs_2).
- List bound handles:    emit(handles())
- List effect_log:       emit(effects())
- Named L2 recipe (immutable, no closures):
    fn line_count(t, p) { f = t.read(p); f | count }

## 2. Core Types & Literals
Blob | Lines | Table | Record | Json | Exit | RunningHandle | Target
Scalars: String ("...", '...', multiline """...""" / '''...''', raw r"..." / r"""...""" / backtick), Int, Float, Bool (true/false), None, List [...], Record { k: v }

Field, index & slice access (0-based half-open; negative indices supported):
  rec.field   rec["key"]   lines[0]   lines[-1]   lines[10:30]   lines[-20:]   tbl[0:5]
  out.stdout  out.stderr             # separate streams on exec/run Lines handles (receipt notes stderr=N)

## 3. Typed Capabilities (No Nested Shell Escaping)
  host = local()                     # caller working directory (or local("/path"))
  sub  = host.cd("subdir")           # immutable scoped Target (works local or remote)
  pve  = ssh("pve")                  # multiplexed OpenSSH ControlMaster
  ct   = pve.ct(104)                 # Proxmox pct exec
  app  = ct.docker("app")            # docker exec

Target methods:
  t.exec(cmd, timeout="30s", on_timeout="kill"|"detach", effect="@compensable"|"@readonly"|"@irreversible", allow_fail=false, undo="...")
      -> Lines (or RunningHandle if timed out with on_timeout="detach"); defaults to @compensable
      (set allow_fail=true for expected non-zero exits like failing tests so the cell continues)
  t.run(cmd, timeout="60s", on_timeout="detach", effect="@compensable"|"@readonly"|"@irreversible")
      -> RunningHandle (detaches immediately if timeout omitted); defaults to @compensable
  t.read(path)                       -> Lines   (@readonly)
  t.write(path, content, dry_run=false) -> Exit (@compensable; @readonly if dry_run=true)
  t.edit(path, old, new, dry_run=false, all=false) -> Lines diff (@compensable; @readonly if dry_run=true)
      (also accepts multi-hunk list: t.edit(path, [{old: "...", new: "..."}], dry_run=false))
  t.ls(path=".")                     -> Table(name, type, size, mode) (@readonly)
  t.glob(pattern)                    -> Table(path, type, size) (@readonly, supports **, skips .git)
  t.grep(pattern, path=".", glob="", context=0, before=0, after=0)
      -> Table(path, line, text) (@readonly; 0 matches returns empty Table with exit=0)

RunningHandle methods (live jobs survive across turns):
  job.status()                       -> Record(id, status, exit_code, duration, bytes)
  job.inspect()                      -> Record(id, target, cmd, status, exit_code, duration, bytes)
  job.tail(50, stream="all"|"stdout"|"stderr") -> Lines
  job.wait("30s")                    -> Exit
  job.wait_for("regex", timeout="60s") -> Record(matched, status, line, exit_code, duration, timed_out)
  job.kill()                         -> Exit (@irreversible)

## 4. Immutable Pipelines (|) & Failable Chaining (?)
Pipelines never mutate the source handle:
  ooms = logs | where line contains "OOM" | tail 20
  big  = files | where size > 1024 | sort size desc | select name, size | head 10
  n    = ooms | count

Pipeline verbs (both "| tail 20" and "| tail(20)" work):
  where <pred> | where x => <expr>   shorthand (line contains "OOM" && line not contains "debug") or lambda
                                     ops: &&, ||, !, +, -, *, /, contains, not contains, matches, not matches, ==, !=, <, <=, >, >=
  map x => <expr>                    transform each item (homogeneous Records auto-promote to Table)
  each x => <expr>                   run per-item actions/commands (propagates effects & roll-forward salvage)
  grep <regex> [numbered=true] [context=N] [before=N] [after=N]
                             filter Lines by Go regexp with optional line numbers and context
  nl                         prefix Lines with 1-based line numbers ("1: ...")
  head [N] / tail [N]        first/last N lines, rows, or list items (default 10)
  slice <start> [end]        0-based half-open slice of Lines, Table, or List (negative allowed)
  select col1, col2          project Table columns
  sort [col] [desc]          sort Lines, Table, or List
  count                      count Lines, Table rows, or List items -> Int
  json / jsonl               parse JSON or JSON Lines into Table/Record/List
  lines                      convert value or List to Lines
  unique / reverse           deduplicate Lines/List / reverse Lines, Table, or List

Helpers & Fallback:
  preview(template, bind={k: v})     -> String (@readonly template interpolation)
  cfg = host.read("/etc/app.toml") ? host.read("/etc/app.default.toml") ? fail("no config")

## 5. Explicit L1 Projection: emit(...)
  emit(expr, max_bytes=4096)         # hard cap: 65536
If projection exceeds max_bytes, seki rejects it with a 1-line size diagnostic;
slice with | head N, | tail N, | grep "...", or | select ... first.

## 6. Preflight, Effect Classes & Roll-Forward Salvage
- Every cell passes static preflight BEFORE any statement runs (syntax, handle
  resolution, immutability, method/verb names, emit cap).
- If statement k fails at runtime, statements 1..k-1 STAY BOUND in L2 and seki
  returns a FailureReceipt listing salvaged_handles and effects_committed.
  Inspect salvaged handles and roll forward—never re-fetch completed work.

## 7. Cold History (L3) & Compaction
  hist = l3.zoom(1, 5)               -> Table(turn, source, receipts, error)
  hits = l3.search("OOM")            -> Table(turn, source, receipts, error)
  compact(1, 3, "short chapter summary")
`
