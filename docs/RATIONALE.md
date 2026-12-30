# Rationale — Lineage, Philosophy & How It Fits Together

## 1. Where We Came From: Why `bash` and IPython Are Both Stepping Stones

Traditional coding harnesses bleed money and reliability for a single architectural reason: **they treat the LLM's context window like RAM.** Every `cat`, `grep`, `docker logs`, and failed command spills raw text into the conversation history and gets re-billed across subsequent turns.

The first generation of fixes broke that bottleneck in two different ways:
* **Minimalist shells (`pi`, `bili`):** Stripped away 20+ bloated JSON tool schemas down to a tiny surface area (`bash` + deliberate compaction), slashing static prompt overhead.
* **Recursive Language Models (`Prime Agent`, `nano-rlm`):** Inverted the memory model—treating Python memory and disk as RAM, the context window as CPU registers, and turn-collapsing 6 sequential tool calls into a single Python cell. On identical model weights, that architectural shift alone cut episode costs roughly 3× while *raising* pass rates.

Yet both hit a ceiling:
* **`bash` was never simple.** It is a 50-year-old stack of quoting hazards, untyped text streams, and stateless subshells. Chaining `ssh host "pct exec 104 -- docker exec app sh -c '...'"` wastes turns fighting four layers of escaping, and every `python3 -c` call loses its RAM the instant it exits.
* **IPython is a local optimum, not the endgame.** Models are good at Python purely because of pretraining volume, not because a mutable data-science notebook is a good orchestration language. Python has no concept of side-effect boundaries, mutates global state mid-cell on failure, turns simple shell commands into `subprocess` quoting puzzles, and bolts structured concurrency onto the side with `asyncio`.

Then **Blood** and **Bend 2** broke the core excuse for sticking with Python. They demonstrated that frontier models don't need trillions of pretraining tokens to use a new language fluently—they need a **crisp spec that fits in one `guide` call, sub-second verification, and agent-gated DX**. When feedback loops are tight and error messages are designed for models instead of legacy compilers, models learn clean semantics in-context almost immediately.

That unlocks the real question: *if we don't have to settle for 1970s POSIX shells or mutable Python notebooks, what does an agent-native orchestration REPL actually look like?*

---

## 2. The Synthesis: What We Pulled In, What We Kicked Out

Every primitive in [`SPEC.md`](SPEC.md) earned its seat by stealing a proven idea from an existing system—and aggressively cutting the parts that break under real LLM economics or real infrastructure.

| Source | What We Pulled In | What We Kicked Out (and Why) |
|---|---|---|
| **RLM / `Prime Agent` / `nano-rlm`** | L1/L2/L3 memory split; turn-collapsing; remote/split execution; append-only event logs. | Mutable Python cell state; `subprocess` quoting pain; heavy daemon/autonomous machinery baked into the core loop. |
| **`pi` + `bili`** | Minimalism as a clean canvas; deliberate user- or model-triggered range compaction without losing history. | Stateless `bash` execution where working memory dies between turns; raw stdout leaking into context. |
| **Blood & Bend 2** | **The methodology:** agent-gated DX, explicit effect boundaries, compact `guide` spec, sub-second preflight checks, single-fix diagnostics. | Trying to make the REPL a general-purpose systems programming language. You still write your real code in Rust, C++, Python, or Blood. |
| **Nushell** | Immutable typed data pipelines (`Table`, `Record`, `Lines`) so agents query structure instead of `awk`-ing strings. | Turning the agent REPL into a human daily-driver interactive shell. |
| **Rex** | Persistent execution daemon decoupled from the agent loop; remote hosts as first-class targets; structured job state instead of PTY screen-scraping. | Coupling terminal UI / rendering concerns to the orchestration runtime. |
| **Verse** | Failable expression chaining (`?`) for clean fallback logic; structured concurrency scopes. | Logic variables, unification, and implicit backtracking—too much cognitive overhead for sequential ops, and real infra can't backtrack. |
| **Victor Taelin (`OptMem`)** | Binary-tree hierarchical history (`zoom` / `search`) for **L3** cold memory. | Putting binary-tree merges in **L1**. Mutating earlier nodes on power-of-2 boundaries invalidates the KV-cache prefix for every downstream token. |
| **Kohaku Terrarium (`KT`)** | Cache-aware sub-agents: `fork` (warm shared prefix) vs. `creature` (clean slate, own model/prompt), extended with `recall` (L2 survives) and creation-time `on_timeout`. | Shared mutable L2 memory across siblings, and peer-to-peer swarm chatter as a default primitive. |
| **Java `@Transactional` & Kimi Time-Travel** | Explicit reversibility annotations; the desire to retry failures smarter instead of blind. | Fake rollback and rewinding L1 while reality stays mutated. Replaced with **honest effect logs + Roll-Forward Salvage**. |

---

## 3. Why "Roll-Forward" Beats Rollback (The Rolling-Distro Principle)

Two tempting ideas in agent design—transactional rollback (Verse / Java `@Transactional`) and prompt time-travel (Kimi's "message from the future")—fail for the exact same reason: **reality does not have a `git reset --hard`.**

If an agent restarts a container, writes to a remote socket, or triggers a webhook on step 3 and crashes on step 4, rewinding L1 gives the model amnesia about side effects it actually caused. And pretending a general-purpose shell is transactional encourages reckless execution under an imaginary safety net.

Our architecture flips this cleanly:
1. **L2 is immutable (Nushell):** Pure data transforms can never corrupt prior handles, so there is nothing to roll back in memory.
2. **Effects are honest (Blood):** Every mutating call is tagged `@compensable` or `@irreversible` and written to an append-only `effect_log`.
3. **Failures salvage and roll forward:** When a cell or sub-agent fails, you keep every valid L2 handle it already gathered *plus* the exact receipt of what went wrong and what effects were committed. You get the actual upside of Kimi's "message from the future" (retrying smarter with lessons learned) without lying to the model about the state of the world.

Like a rolling-release distro, the system never pretends yesterday didn't happen—it inspects the exact delta, keeps what works, compensates what needs cleanup, and moves forward cleanly.

---

## 4. How the Economics Lock Together

Designing a clever harness is pointless if its cognitive complexity burns more thinking tokens than it saves. Every piece of [`SPEC.md`](SPEC.md) is tuned around how modern frontier models (like Opus 5.6) and smaller worker models actually bill tokens:

* **KV-Cache Discipline:** L1 is strictly append-only during active work, `OptMem` stays out of L1 in L3, and `bili`-style range compaction closes finished chapters at the trailing edge rather than rewriting the middle of the prompt.
* **Cache-Aware Delegation (`fork` vs. `creature`):**
  * Use `fork` when the root model already holds a 40k-token mental model and needs to branch two hypotheses—the child inherits the warm prefix at ~10% input cost.
  * Use `creature` when you want a cheap, fast model (Sonnet/Haiku or a local model) to chew through noisy logs without dragging the root's 40k prefix along.
* **Subturn-Aware Verification:** Because modern reasoning models can chain tool calls inside a single subturn without paying a fresh full thinking block each time, verification doesn't need to be a rigid mandatory gate. The happy path commits `return_parent` in zero extra turns; when the child genuinely wants to check a tricky format, it calls `@readonly preview(...)` mid-subturn and immediately commits.
* **Zero-Hallucination Pass-by-Reference:** By splitting returns into `{ narrative (L1), export (L2) }`, a child never wastes output tokens re-typing 200 lines of stack traces or IDs—and the parent never burns $20/M output tokens re-parsing them. If the parent realizes 5 turns later it needs one more detail, `recall(child_id, ...)` wakes the child with its L2 handles still warm for pennies.

---

## 5. End-to-End Walkthrough: Salvaging a Messy Infra Failure

Imagine debugging a crash-looping container inside a Proxmox CT on host `pve`.

**Turn 1 (Root — Frontier Model): Bind capabilities and dispatch a cheap `creature`**
```text
app = ssh("pve").ct(104).docker("app")

c1 = creature(
  goal="Find why `app` restarted overnight and pull the relevant error window.",
  model="fast-cheap",
  inputs={ target: app },
  timeout="45s",
  on_timeout="detach"
)
```
*Zero nested SSH quoting. Root paid 1 turn; `c1` gets a clean slate and a typed `target` handle.*

**Inside `c1` (Worker): Gathers logs, hits an unexpected timeout while running a heavy `journalctl` query**
```text
dlogs = @ro target.sh("docker logs --since 12h app")        # succeeds -> h1: Lines(18,400)
ooms  = dlogs | where line contains "OutOfMemory" | tail 50 # succeeds -> h2: Lines(12)
jlogs = @ro target.sh("journalctl -u docker --no-pager")    # hangs past 45s -> detaches
```
*`c1` times out and terminates cleanly, emitting an automatic `PartialReturn`:*
* **L1 to Root:** `"c1 timed out on step 3 (journalctl). Salvaged 2 handles; 0 mutating effects committed. RunningHandle j1 detached."`
* **L2 bound on Root:** `c1.salvage = { dlogs: Lines(18400), ooms: Lines(12), j1: RunningHandle(running) }`

**Turn 2 (Root): Inspect salvage, kill the hung job, and `recall` `c1` smarter**
```text
c1.salvage.j1.kill()
c1.salvage.ooms | tail 5 | emit
```
*Root immediately sees the OOM lines in 1 call—`c1`'s work wasn't lost, and `dlogs` was never re-fetched over SSH. Root wants the exact memory cgroup limit from that container, so it wakes `c1` instead of spawning a new agent:*
```text
res = recall(c1.id, "Ignore journalctl. Check container memory limits and compare against heap flags in dlogs.")
```
*`c1` wakes with `dlogs` and `ooms` **already bound in its L2**, runs one 80ms `docker inspect`, and calls:*
```text
return_parent(
  narrative="Container memory limit is 2G, but JVM -Xmx is set to 3G in entrypoint.",
  export={ inspect: h3, ooms: ooms }
)
```
**Turn 3 (Root): Chapter done.**
Root verifies the fix, applies the config change (`@compensable`), runs a health check, and closes the chapter with `compact("Diagnosed and fixed CT104/app OOM: lowered -Xmx from 3G to 1.5G under 2G cgroup limit.")`. L1 stays tiny (user messages stay verbatim, surviving L2 handles are attached deterministically), L2 keeps the handles if needed, and L3 archives the full cell trace (source, receipts, emits, and errors).

---

## 6. How to Build v0.1 Without Over-Engineering It

Resist the urge to write a custom compiler, a custom terminal emulator, or a swarm framework on day one. Follow the Blood team's discipline: **build the smallest runnable core and let real agent failures shape the language.**

1. **Start with the Daemon + L2 Store (Go):** A small standalone process holding an immutable handle table (`id → typed value`), multiplexed SSH/Docker capability wrappers, and `RunningHandle` process supervision with native goroutines and `context.Context`.
2. **Ship a Tiny Expression Runtime First:** You don't need a full programming language—just immutable bindings, typed `|` pipelines (`where`, `select`, `tail`, `head`, `slice`, `count`, `grep`, `json`, `jsonl`), `?` fallback, `emit`, and capability calls in a small, zero-dependency evaluator with sub-second static preflight.
3. **Wire It as a Single Tool into `pi`:** Expose one `seki` tool + `seki guide` (~2,000 tokens, with trimming tracked in `PLAN.md`). Keep your existing `pi` canvas while replacing `bash` + stateless `python3 -c` underneath.
4. **Run the Agent-Gated DX Loop:** Run 20 real infra and coding tasks through it. Every single time Opus or Sonnet makes a syntax mistake, guesses a method name wrong, or blows a projection cap, **do not patch the system prompt**—fix the error message, add the alias, or tighten the preflight check until the model stops tripping.

### Explicit Non-Goals for v0.1
* No peer-to-peer agent swarms or autonomous heartbeat loops.
* No interactive human shell / prompt customization layer.
* No filesystem/container snapshot magic pretending external effects are transactional.
* No custom distributed scheduler—one local daemon talking to remote targets over multiplexed SSH/Tailscale covers 95% of real work.
