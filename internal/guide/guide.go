package guide

// Text is the ~2,000-token self-describing v0.2 spec printed by `seki guide`.
// Keep it exact to implemented behavior; never advertise unimplemented calls.
const Text = `# seki v0.2 — Agent Orchestration REPL Guide

seki separates the Data Plane (L2 immutable handles) from the Attention Plane
(L1 context). Commands never dump raw stdout into L1; every binding returns a
one-line metadata receipt:

  h1: Lines(4,820 lines, 312 KB) | exit=0 | 140ms | @readonly

To read data into L1, slice it in L2 and project left-to-right with | emit or | peek.

## 1. Statements, Immutable L2 & Named Recipes
- One or more statements per cell, separated by newlines or ';'.
- Bind a named handle:   logs = @ro local.sh("dmesg")
- Unnamed expression:    @ro local.sh("uptime")   # auto-binds h1, h2, ...
- Handles are IMMUTABLE. Rebinding an existing name fails preflight; pick a new
  name (e.g. logs_2).
- Inspect L2 state:      l2.handles() | emit     l2.effects() | emit
- Named L2 recipe (immutable, no closures):
    fn line_count(t, p) { f = t.read(p); f | count }

## 2. Core Types & Literals
Blob | Lines | Table | Record | Json | Exit | RunningHandle | Agent | Target
Scalars: String ("...", '...', multiline """...""" / '''...''', raw r"..." / r"""...""" / backtick), Int, Float, Bool (true/false), Duration (500ms, 30s, 2m, 1h), null, List [...], Record { k: v }
Decoders (Lines/String/Blob -> Record/Table/List): json(x)  jsonl(x)  csv(x)  tsv(x)

Field, index & slice access (0-based half-open; negative indices supported):
  rec.field   rec["key"]   lines[0]   lines[-1]   lines[10:30]   lines[-20:]   tbl[0:5]
  out.stdout  out.stderr             # separate streams on sh/bash/zsh/run Lines handles (receipt notes stderr=N)

## 3. Typed Capabilities & Effect Annotations
  local                              # pre-bound immutable Target at caller cwd
  sub = local.cd("subdir")           # immutable scoped Target (works local or remote)
  pve = ssh("pve")                   # multiplexed OpenSSH ControlMaster (experimental)
  ct  = pve.ct(104)                  # Proxmox pct exec (experimental)
  app = ct.docker("app")             # docker exec (experimental)

First-class effect prefixes (default for sh/bash/zsh/run/write/edit is @compensable):
  @ro local.sh("git status")         # @ro / @readonly: self-declared for shell calls; skips effect_log (forbidden on write/edit/kill)
  @irreversible app.bash("rm -rf /tmp/cache")   # prompts host approval gate + permanent audit

Target methods:
  t.sh(cmd, ...) / t.bash(cmd, ...) / t.zsh(cmd, ...)
      (kwargs: timeout=30s, on_timeout="kill"|"detach", allow_fail=false, undo="...")
      -> Lines (or RunningHandle if timed out with on_timeout="detach")
      (pick an installed shell from local.tools(); preflight checks local shell availability;
       set allow_fail=true for expected non-zero exits like failing tests so the cell continues)
  t.run(cmd, shell="sh"|"bash"|"zsh", timeout=60s, on_timeout="detach")
      -> RunningHandle (detaches immediately if timeout omitted)
  t.read(path)                       -> Lines   (@readonly)
  t.write(path, content, dry_run=false) -> Exit (@compensable; @readonly if dry_run=true)
  t.edit(path, old, new, dry_run=false, all=false) -> Lines diff (@compensable; @readonly if dry_run=true)
      (also accepts multi-hunk list: t.edit(path, [{old: "...", new: "..."}], dry_run=false))
  t.ls(path=".")                     -> Table(name, type, size, mode) (@readonly)
  t.glob(pattern)                    -> Table(path, type, size) (@readonly, supports ** and {a,b}, skips .git)
  t.grep(pattern, path=".", glob="", context=0, before=0, after=0)
      -> Table(path, line, text) (@readonly; glob supports {a,b}; 0 matches returns empty Table)
  t.tools()                          -> Table(name, path) (@readonly; installed shells & CLI tools on target)

RunningHandle methods & concurrent combinators (live jobs survive across turns):
  job.status()                       -> Record(id, status, exit_code, duration, bytes)
  job.inspect()                      -> Record(id, target, cmd, status, exit_code, duration, bytes)
  job.tail(50, stream="all"|"stdout"|"stderr") -> Lines
  job.wait(30s)                      -> Exit
  job.wait_for("regex", timeout=60s) -> Record(matched, status, line, exit_code, duration, timed_out)
  job.kill()                         -> Exit (@irreversible)
  wait_all(jobs, timeout=60s)        -> Table(id, status, exit_code, duration, bytes, tail)
  wait_any(jobs, pattern="", timeout=60s) -> Record(id, matched, status, line, exit_code, duration, timed_out)
  merge(jobs, tail=50, stream="all"|"stdout"|"stderr") -> Lines ([j1] ... / [j2:err] ...)

## 4. Immutable Pipelines (|) & Failable Chaining (?)
Pipelines flow strictly left-to-right and never mutate the source handle:
  ooms = logs | where line contains "OOM" | tail 20
  big  = files | where size > 1024 | sort size desc | select name, size | head 10 | emit
  cfg  = local.read("/etc/app.toml") ? local.read("/etc/app.default.toml") ? fail("no config")

Pipeline verbs (both "| tail 20" and "| tail(20)" work):
  where <pred> | where x => <expr>   shorthand (line contains "OOM" && line not contains "debug") or lambda
                                     ops: &&, ||, !, +, -, *, /, contains, not contains, matches, not matches, ==, !=, <, <=, >, >=
  map x => <expr> | map <fn>         transform each item (lambda, decoder like "| map json", or 1-arg fn; homogeneous Records -> Table)
  each x => <expr> | each <fn>       run per-item actions/commands (propagates effects & roll-forward salvage)
  grep <regex> [numbered=true] [context=N] [before=N] [after=N]
                                     filter Lines by Go regexp with optional line numbers and context
  nl                                 prefix Lines with 1-based line numbers (preserves origin across slices/tail)
  head [N] / tail [N]                first/last N lines, rows, or list items (default 10)
  slice <start> [end]                0-based half-open slice of Lines, Table, or List (negative allowed)
  select col1, col2                  project Table columns
  sort [col] [desc]                  sort Lines, Table, or List
  count / count_by [col]             count items -> Int; frequency table sorted desc -> Table
  lines / unique / reverse           convert to Lines / deduplicate / reverse
  peek [N]                           project bounded preview (default N=5) to L1 AND pass full value through
                                     e.g. logs = @ro local.sh("...") | peek 5 keeps full logs in L2
  emit [max_bytes]                   project value to L1 (default 4096 B, hard cap 65536 B) and pass through

## 5. Preflight & Roll-Forward Salvage
- Every cell passes static preflight BEFORE any statement runs (syntax, handle
  resolution, immutability, honest @ro checks, method/verb names, emit cap).
- If statement k fails at runtime, statements 1..k-1 STAY BOUND in L2 and seki
  returns a FailureReceipt listing salvaged_handles and effects_committed.
  Inspect salvaged handles and roll forward—never re-fetch completed work.

## 6. Sub-Agents (Async Trunk -> Branch)
All sub-agents spawn asynchronously (even mid-cell, so spawn + wait works in one cell),
return an immutable Agent handle, and steer trunk on completion unless already awaited (no nesting):
  a1 = fork("goal", inputs={}, timeout=5m, max_tokens=0)          # warm L1 prefix + cloned L2
  a2 = creature("goal", model="", prompt="", inputs={}, timeout=5m, max_tokens=0)  # clean L1 + explicit L2
  a3 = recall(a1, "answers/follow-up", inputs={}, model="", timeout=5m)  # new ID with a1's L1+L2 continuity

Inspecting & waiting on Agent handles:
  a1.status()                        -> Record(id, kind, status, narrative, transcript, tokens, duration)
  a1.wait(timeout=5m)                -> Record(id, kind, status, narrative, export, salvage, effects, transcript, ...)
  wait_all([a1, a2], timeout=5m)     -> Table(id, kind, status, narrative, tokens, duration)
  wait_any([a1, a2], timeout=5m)     -> Record(...) (wakes as soon as any branch returns/bails/stops)
  a1.export / a1.salvage / a1.narrative / a1.rendered / a1.effects / a1.transcript

Inside a sub-agent (branch -> trunk):
  @ro preview(template, bind={...})  -> String (validates {placeholders} and 4096 B cap)
  return_parent("concise summary", export={ k: h }, status="completed"|"blocked"|"needs_input", template=null, bind={})
  bail("why blocked / questions", export={...})   # clean early exit; trunk can inspect salvage and recall

## 7. Cold History (L3) & Chapter Compaction
  l3.zoom(1, 5) | emit               -> Table(turn, source, receipts, emits, error)
  l3.search("OOM") | emit            -> Table(turn, source, receipts, emits, error)
  l3.summaries() | emit              -> Table(id, from_summary, from_turn, to_turn, handles, summary)
  compact("short chapter summary")                  # after last summary .. before current turn -> s1, s2, ...
  compact("merged summary", from="s2")              # roll up s2..sN + subsequent turns into new summary
  compact("full summary", from="all")               # roll up all prior non-user turns (user messages stay verbatim)
  (Surviving L2 handles and L3 access hints are attached deterministically to compacted banners.)
`
