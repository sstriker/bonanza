# Fan-out: reusing evaluation state across task runs (2026-12-15)

Design study on `sstriker/20261215-fanout-task-reuse-design`, based on `sstriker/20261215-query-fanout` (`0ff10c69`). Docs only. The measurements were made with a scratch prototype on `sstriker/20261215-fanout-task-reuse-measure` (`c6cbe83d`, on top of `sstriker/20261215-query-fanout-measure` `ba69530b`), which is not for merging.

Claims are marked **C** (measured here, or read in the code) or **E** (estimated or argued).

## 1. Verdict

**Clear win and clean architecture: build it.** A builder should keep the `RecursiveComputer` of a build between the task runs it executes for that build (an *evaluation session*), as soft state that nothing else refers to.

| in-process, 2 evaluators, batches ≤ 64 | off | today | with sessions (prototype) |
|---|---|---|---|
| `force`, 10^6 keys: wall | 186 s | about 8.4 × off (results doc: 1,190 s against 141 s) | **316 s, 1.7 × off** |
| `force`, 10^6: key states of tasks | 1.02 M | 74–90 M | **1.86 M** |
| `force`, 10^6: tag resolves | 2.16 M | 141–165 M | **14.5 M** |
| `force`, 10^6: duplication | 1 | 1.004–1.034 | 1.01 |
| escalated after 5 s, 10^6: wall | 174–185 s | 719 s | **187 s** |
| escalated after 5 s, 10^6: duplication | 1 | 1.05 | 1.06 |
| mismatches; stored tags against off | – | 0; identical | 0; identical |

C: `TestStep9FanOut` on the measure branch, runs `s6f_*` and `s6_esc`; "today" for `force` at 10^6 from `docs/query-fanout-results.md` §4.2, not repeated here. This machine is about 1.3 times slower than the one of that document, so compare ratios to off.

What it does not give for free:

- **Memory.** Without a bound, each of two builders ends up holding key state for 92% of the graph (0.87 GB at 10^6), which is what a single builder holds. A budget is required. It costs nothing at half the graph per builder and about 1.6 times the wall time at 30% (§5).
- **The executor.** The prototype covers the `RecursiveComputer` and the in-process runner. Keeping a session in `bonanza_builder` also needs the object pool and its upload stream to outlive an action. That part is designed here (§6.2) but not prototyped.

No change to the protocol, the scheduler, storage, or what is stored. The design's own §4.4 anticipated this: "An evaluator may keep a suspended run's state as soft state and continue from it when the batch returns to it; if it is gone, the cache does the same job."

## 2. Where the re-run cost goes

### 2.1 What a task run repeats

A task run creates a fresh `RecursiveComputer` (C: `InProcessFanOutBatchRunner.RunBatch`, and one per action in `executor.execute`). For each unit of its batch it then:

1. Looks the unit up and, on a miss, calls its function from the start.
2. For every dependency that is not a unit: looks it up. If an earlier run stored it, that is an initial resolve and a graphlet resolve after its own dependencies are looked up the same way. If not, it is computed again.
3. For every dependency that is a unit of a tier with deep entries: resolves its cut list, evaluates the keys in the cut (units of lower tiers, recursively down to the source tier), and resolves the deep entry. If nothing hits, the unit waits.
4. For source-tier keys, which have no deep entries and are never delegated (D5): an ordinary lookup each.
5. When nothing can make progress, returns the waiting units as needed. Everything that was computed is stored. Everything that was half done (functions that returned "missing dependency") is lost.

### 2.2 Measured breakdown

`force` at 2.0 × 10^5 keys (bb-storage template, one stratum), today's code with counters added:

| | off | force |
|---|---|---|
| wall | 35.8 s | 319 s (8.9 ×) |
| task runs: ended "done" / ended "needs units" | – | 456 / 2,245 |
| time in task runs: done / needs units | – | 115 s / 454 s |
| key states | 201,215 | 17.45 M (87 ×) |
| calls of evaluation functions / of which yielded a value | 402 k / 201 k | 3.42 M / 209 k |
| tag resolves / found | 431 k / 0 | 32.2 M / 26.4 M |

C: run `s1_force`. 83% of task runs end with "needs units", and 80% of task time is spent in them.

The 17.45 M key states that task runs created, by tier and by how their value was obtained when the run ended:

| key states of task runs | count | share | what it is |
|---|---|---|---|
| source tier, looked up | 6.95 M | 40% | step 4: the walk of the lower tiers, once per run |
| not a unit, looked up | 4.56 M | 26% | step 2: keys stored by an earlier run or by another task |
| not a unit, unfinished at the stall | 2.73 M | 16% | step 5: work in progress that is thrown away |
| units found through deep entries | 1.66 M | 9.5% | step 3 |
| units waiting | 1.00 M | 5.7% | step 3, miss |
| other unfinished (units, source) | 0.34 M | 1.9% | |
| **computed** | **0.21 M** | **1.2%** | the work itself (201 k keys × 1.04) |

C: run `s1_force`, `GetKeyStateBreakdown` summed over all task runs.

Answers to question 1:

- **Recreating key states for results that are already stored: 75%** of key states (source 40%, other keys 26%, units 9.5%). Each costs resolves and the parsing of lookup results: in the CPU profile, the lookup paths (`initialValueState.evaluate`, `deepLookingUpValueState.evaluate`, `lookingUpValueState.evaluate`) are at least 40% of all CPU of the force run, off included (C: `s1_force.prof`: 445 of 1,105 CPU-s under `initialValueState.evaluate` alone), against 9% for calling functions.
- **Re-evaluation of keys whose results were not stored yet: 16–18%** of key states, and 8.5 times the function calls of off (3.42 M against 402 k). In this harness functions are trivial, so this is the 9% above. With real Starlark functions it is the larger term (E).
- **Repeated resolves** are 75 times off. In-process a resolve is a map lookup, so the 8.9 × wall is builder CPU, not storage. On a cluster the same resolves cost storage CPU and round trips as well. With the constants of fanout-design §7 (0.29 ms builder and 0.75 ms storage CPU per hit), 141 M resolves at 10^6 keys are about 41 CPU-hours, against 1.2 CPU-hours for the cold build itself (E). **The in-process factor of 8 understates the cost on a cluster.**
- **The fixed cost per run dominates.** A run creates 6,460 key states on average and 904 at the median, whatever it has to do. The unit memo of the design review (D8) predicted this: the walk of the lower tiers "is paid once per RecursiveComputer", and there is one per run.

**Upper bound on the saving.** A build cannot do less than compute every key once and look up, per builder, the units it did not compute. The prototype reaches 1.86 M key states at 10^6 (1.82 × keys, both builders together) against 74–90 M, and 1.7 × the wall time of off against about 8.4 ×. What remains above off is two builders each looking up what the other computed (0.75 M key states), not-found resolves for units that are not done yet, and one action per task run.

### 2.3 Escalation, the realistic mode

`force` is a test mode. In production a build starts collapsed and escalates once. Two things were found by running the escalating router in the step 9 harness:

- **Escalating after discovery delegates nothing.** A unit is delegated only if its lookup has not started. On the 2 × 10^5 graph every key state exists within seconds, so escalating at 10 s or 20 s of a 35 s build created 0 tasks (C: `s1b_esc10`, `s1b_esc20`). Real functions discover dependencies more slowly, but the effect is the same in kind: the later the escalation, the less there is to delegate (E).
- **Escalating early costs what force costs.** At 10^6 keys, escalating after 5 s: 3,741 task runs, 31 M task key states, 62 M resolves, wall 719 s against 185 s for off, and the coordinator itself holds 433 k key states (C: `s6_esc`). At 2 × 10^5, escalating after 1 s or 3 s: wall 201–213 s, 9.3–9.5 M task key states, 17–18 M resolves (C: `s1d_esc1`, `s1d_esc3`). Fewer units are delegated than under force, but every task run still pays the fixed cost of §2.2.

So the re-run cost is not an artefact of force. Any build that escalates while much of the graph is still undiscovered pays it.

**Duplication under escalation** is a property of the kept share, not of task runs. At 2 × 10^5 it was 1.55 (escalated at 1 s) and 2.00 (at 3 s) without reuse: the coordinator had already started most of what it then also delegated, and both sides computed it (C). At 10^6, escalated at 5 s, it was 1.05. Sessions neither cause nor cure this (§4).

## 3. Options

### 3.1 (a) Keep a task's RecursiveComputer on the builder: evaluation sessions

**Mechanism.** The builder keeps the `RecursiveComputer` of a build after a task run ends. The next task run of the same build on that builder continues in it. The session is per build, not per batch: any batch of the build benefits, because the largest term (the walk of the lower tiers, and the lookups of keys other tasks stored) is the same for every batch.

Five rules make it correct and cheap. The prototype has all five, and each was added because a measurement required it.

| # | rule | without it |
|---|---|---|
| S1 | **Locality is per run.** The keys a run evaluates itself are its requested keys and `fan_out.local_keys`. A unit that an earlier run evaluated locally and did not finish is delegated again. | Units computed twice: duplication 1.48 without affinity (C: `s1_reuse-any`). |
| S2 | **State of earlier runs is passive until the current run needs it.** A key that was suspended in an earlier run and becomes unblocked is parked. It is queued when a key of the current run blocks on it. | Leftover work of other batches resumes on this builder while its batch runs elsewhere: duplication 1.07 at 2 × 10^5, 1.12 at 10^6, 1.23 escalated (C: `s1d_reuse`, `s6_reuse`, `s6_escreuse`). |
| S3 | **Resuming goes through the cache.** A unit that waited in an earlier run is looked up again when the current run needs it. A key whose function was suspended in an earlier run is looked up before its function is called again. | Suspended keys continue computing what another builder stored in the meantime: duplication 1.28 even with affinity (C: `s1_reuse-affine`). |
| S4 | **Needed units are those the run's own keys are blocked on.** They are found by following "blocked on" edges from the requested keys, not by listing every waiting key of the session. Stall detection must not scan all blocked keys either. | The session accumulates suspended keys, and today's detector and `GetWaitingKeys` scan all of them at every stall: 176–247 s instead of 64–86 s at 2 × 10^5 (C: `s1b_reuse`, profile `s1c_reuse-any.prof`: 56% of CPU in those scans). |
| S5 | **A run ends quiescent.** Before the result is returned, nothing is queued or running and all evaluated keys are uploaded (settled, under first-value-wins) and tags are flushed. A session is kept only after such an end. After a failure, a cancellation or any error it is dropped. | A cancelled function would leave a failed key in a session. A failed unit of one build would be replayed to the next. |

**Identity.** A session belongs to everything in the task's action except `requested_keys` and `fan_out`: namespace, encoders, overrides, chunking parameters, and with them the action tag key. This is content, so no field is added. Two coordinators running the same build may share a session, which is sound: the session only holds facts about stored results under those inputs.

**Gain** (C, prototype; same harness and graphs as step 9):

| | off | today | sessions | sessions, with affinity |
|---|---|---|---|---|
| 2 × 10^5 force: wall | 36 s | 319 s | 70 s | 77 s |
| key states of tasks | 201 k | 17.45 M | 374 k | 339 k |
| resolves | 431 k | 32.2 M | 3.44 M | 3.65 M |
| function calls | 402 k | 3.42 M | 500 k | 474 k |
| task runs | – | 2,703 | 2,269 | 2,150 |
| duplication | 1 | 1.04 | 1.02 | 1.00 |
| 10^6 force: wall | 186 s | ≈ 8.4 × off | 316 s | not run |
| key states of tasks | 1.02 M | 74–90 M | 1.86 M | |
| resolves | 2.16 M | 141–165 M | 14.5 M | |
| task runs | – | 11.0–12.8 k | 8,260 | |
| duplication | 1 | 1.004–1.034 | 1.01 | |
| 10^6 escalated at 5 s: wall | 174–185 s | 719 s | 187 s | not run |
| key states of tasks / coordinator | | 31.1 M / 433 k | 1.39 M / 432 k | |
| resolves | | 62.1 M | 9.15 M | |
| task runs | | 3,741 | 4,179 | |
| duplication | | 1.05 | 1.06 | |

Runs `s1f_reuse`, `s6f_reuse`, `s6f_escreuse`, `s6_esc`; 0 mismatches and stored tags identical to off (0 missing, 0 extra, 0 different) in every run. One run each; duplication and task runs vary with scheduling as in the results document.

Of the resolves that remain, most are not-found: 12.9 M of 14.5 M at 10^6. They come from S3, which looks a waiting unit up again whenever a run needs it, done or not. An earlier variant of the prototype that only retried the units a batch had itself reported made 6.3 M resolves at 10^6 but lacked S2 (C: `s6_reuse`). Combining both is a tuning step (E).

**Memory.** §5.

**Correctness risks.** §4. In short: a session lives at most as long as the build it serves, so it is exposed to staleness exactly as the single `RecursiveComputer` of an off-mode build is.

**Architecture fit.** Good. It is the "soft state" of fanout-design §4.4 and the "next step" of the review's §2.4. It keeps "tasks never wait": the scheduler sees the same actions with the same results. It is not a second representation of what is known (as a memo would be) but the existing one, kept longer.

### 3.2 (b) Let a task wait briefly for needed units

**Why the design chose "never wait"** (C: fanout-design §4.4): a builder runs one action at a time (C: `cmd/bonanza_builder/main.go`, one worker thread), so a waiting task removes a builder. A chain of units deeper than the pool deadlocks, and the longest chain on bb-storage is 101 units. A waiting task also holds its key state, and memory is the reason to fan out.

Two more problems appear when it is worked out against the code:

- **The coordinator learns what a task needs from its result.** `needed_keys` is a field of `Result` (C: `evaluation.pr`). A task that waits has not returned, so the units it waits for are scheduled only if another task happened to need them. Waiting would need a second channel from the running task to the coordinator, for example through execution events.
- **There is no signal back.** The task would poll storage for the deep entries of the units it waits on: two not-found resolves per unit and interval.

With bounded waits there is no deadlock, but utilisation falls instead: with two evaluators, one waiting task halves the capacity, and two waiting tasks stop the build until a timeout. 83% of today's task runs end with "needs units" (§2.2), so most runs would begin by waiting.

**Gain:** at best the re-runs whose units finish within the timeout. **Verdict: no.** A session gives the same benefit (the suspended state is still there when the units are done) without holding the slot.

### 3.3 (c) A builder-wide cache of settled key states, bounded by LRU

A session is this cache, scoped to one build. Two things separate it from the option as stated:

- **Across builds** it would be a second tag cache with values attached. Entries are only valid under the inputs they were derived from, so it would have to be keyed by build identity anyway, and an edit changes the identity.
- **LRU over individual key states** does not free memory today. Key states refer to each other through their dependency lists, so an evicted state stays reachable from its parents. Evicting single keys needs the stubs of stage 1 (a small record that keeps only the fingerprint), which were left out of this branch (C: results document §5).

**Verdict:** the session, bounded by dropping it whole (§5), now. Eviction of single key states is the refinement once stubs exist.

### 3.4 (d) Rely on storage plus F3 and F1

- **F3** (builder tag cache) answers a repeated resolve of a found tag from memory and re-resolves it in the background (C: perf-int §5). It would remove most of the 26.4 M found resolves of §2.2 from the critical path. It does not remove the 17 M key states, the parsing of lookup results (objects are parsed again per `RecursiveComputer` in the harness; the builder's parsed object pool helps there), or the 8.5 times function calls. It also still sends the deferred resolves to storage.
- **F1** halves the resolves of ordinary lookups. Same limits.
- Neither is needed for the session to work, and both still help the first lookups of a session and warm builds.

**Gain:** the storage term of §2.2, not the builder term. In-process, where resolves are free, today's 8.9 × is entirely the builder term. **Verdict:** complementary, not a substitute.

### 3.5 (e) The unit memo of the design review (D8)

A process-wide map from build identity and unit key to the unit's result. It removes the resolves of units found through deep entries (9.5% of key states in §2.2) and, if extended to source keys, the walk of the source tier (40%). It leaves the keys that are not units (26% looked up again, 16% recomputed), and every run still creates all key states. It needs its own identity, bound and tests (the review's P7).

**Verdict:** superseded. The session covers everything the memo covers, with the state that already exists.

### 3.6 Considered and dropped

- **Passing the results of needed units in the re-run's action.** Stateless, but a unit's deep entries are keyed by the values of its cut, so the task needs the key states of the cut anyway. It becomes the memo, shipped per action.
- **Fewer runs per unit** (5.8 unit runs per unit at 10^6 today, 4.3 with sessions). A re-run in a session costs little, so the number of runs matters much less. What remains is one action per run through the scheduler.

## 4. Interactions

| topic | effect |
|---|---|
| **Builder dies or is preempted** | The session is gone. The next run of any batch starts a new `RecursiveComputer`, as today. Nothing refers to a session, so nothing has to notice. A builder that joins has no session and builds one from storage. |
| **Affinity** | Not required. Without it, a batch whose suspended state is on builder A runs on builder B, finds B's session (which has the lower tiers and whatever B stored) and leaves passive state on A (S2). Measured at 2 × 10^5: 70 s without, 77 s with strict affinity (which makes batches wait for their builder), duplication 1.02 against 1.00. The hint of `sstriker/20261214-affinity-hint` ("prefer the worker that last ran this key, never wait") is what the "sessions" column measures: prefer the bucket's session, else any idle one. |
| **Affinity key and storage exposure (D11)** | A key per bucket would show the scheduler which batches share a route hash modulo the number of buckets, which the review's P12 forbids. A key per build attempt (random, chosen by the coordinator, equal for all tasks of the build) passes P12 and is enough to keep a build's tasks on builders that hold its sessions when several builds share a pool. Recommended: per build attempt only. |
| **First-value-wins** | A session only helps. Settlement and adoption happen inside the `RecursiveComputer`. Keeping it keeps the settled set, where today every run starts unsettled and adopts again. S5 requires the keys of a run to be settled before it reports, as the FVW branch already does. A value in a session is either settled (immutable while stored) or tracked as unsettled by the same machinery that invalidates it. Without FVW, a session holds the value it read or computed for the rest of the build, like off mode does. |
| **Superseded values** | Bounded by the lifetime of the session. Within a build it is as stale as the one `RecursiveComputer` of an off-mode build. Across builds with identical inputs it is reused only within the idle timeout (§6.3). Any failure to read an object the session believed stored drops the session, and the run starts again without one. |
| **Deep entries and coverage** | Unchanged. A session accumulates the deep entries it wrote or hit, and parents refer to them as in off mode. Uncovered references: 0, largest height 68, in every run (C). |
| **Content-only principle** | Held. Stored tags were identical to off in every prototype run, including runs where sessions were dropped mid-build (C: `s1e_cap*`, `s6_cap`, `s6f_cap`). A session decides which builder evaluates and how often lookups repeat, never what is written. The existing `TestFanOutStoredTags` and `TestFanOutIdentity` pass with sessions (C: run with `BONANZA_SCRATCH_REUSE`). |
| **Scheduler** | No change needed. Optional: honour the affinity key (the existing TODO). |
| **Remote batch runner** | No change to actions or results. Optionally sets the affinity key. Sessions live in the builder that executes the task. |
| **Collapsed mode** | No tasks, so no sessions: zero cost, and the review's P6 (collapsed equals off) is untouched. After escalation the in-process runner uses sessions like a remote builder would. |
| **Duplication from the kept share** | Unaffected: 1.55 → 1.63 and 2.00 → 2.05 at 2 × 10^5, 1.05 → 1.06 at 10^6 (C: `s1d_esc*`, `s1f_esc1`, `s6_esc`, `s6f_escreuse`). It comes from the coordinator delegating units it has itself started on (§2.3), which is a question for the escalation rule, not for task runs. |
| **Failures** | A run that reports a failure, or is given failed units, ends its session (S5). Failing builds therefore cost what they cost today, and a flaky failure is never replayed from memory. |
| **Stage 1's bound** | Depth-first admission bounds one run. A session is bounded by its budget (§5). |

## 5. Memory

Per builder, the session grows towards the keys that builder computed plus everything it looked up from others.

| 10^6 keys, 2 evaluators | key states per builder | heap retained per builder |
|---|---|---|
| today, largest single run | 64–98 k | about 0.06–0.09 GB (E, at 0.94 KB per key) |
| sessions, no budget | 922 k and 936 k (92% of the keys each) | 0.87 GB (C: 1.75 GB freed when both sessions are dropped) |
| off, for comparison | 1.02 M | about 0.96 GB (E, same bytes per key) |

C: `s6f_reuse`, `s6_cap`. Why so many: 81% of keys are not units, and most are shared between units (a `Target` is reached from 297 units on average, fanout-design §5.1), so each of two builders needs most of them. More builders reduce the share each computes, not the share each looks up (E).

**Bound: a budget in key states (or heap), enforced between runs by dropping the session whole.** This is always safe (it is the builder-loss case) and needs no eviction logic.

| budget per builder | wall | key states of tasks | resolves | duplication | sessions dropped |
|---|---|---|---|---|---|
| 10^6: none | 316 s (1.7 × off) | 1.86 M | 14.5 M | 1.01 | 0 |
| 10^6: 500 k (49% of keys) | 315 s (1.8 ×) | 5.37 M | 21.3 M | 1.03 | 9 |
| 10^6: 300 k (29%) | 516 s (2.8 ×) | 13.7 M | 24.9 M | 1.04 | 43 |
| 2 × 10^5: 100 k (50%) | 67 s (1.7 ×) | 0.84 M | 1.76 M | 1.06 | 7 |
| 2 × 10^5: 50 k (25%) | 151 s (4.1 ×) | 5.98 M | 10.6 M | 1.03 | 98 |
| today (no session) | ≈ 8.4–8.9 × | 73–87 × keys | 64–75 × off | 1.00–1.07 | – |

C: `s6f_cap`, `s6_cap` (earlier prototype variant, without S2), `s1e_cap100k`, `s1e_cap50k` (same). The cost rises smoothly towards today's as the budget shrinks, and is never above it.

Consequences:

- With two evaluators, sessions buy speed and no memory relief beyond the budget. With a budget of half the graph the speed is kept.
- The budget should come from the builder's heap budget, not from the graph: a session is dropped when the heap passes the budget at the end of a run.
- A finer bound (evict single settled key states, keep stubs) is option (c) and waits for stubs.

## 6. Recommendation

Build evaluation sessions, option (a) with rules S1–S5, bounded by a heap budget and an idle timeout. Keep F3 and F1 as planned (stage 4). Drop the unit memo (D8). Do not let tasks wait.

### 6.1 Expected at 10^6, force, 2 evaluators, in-process

| | expected | basis |
|---|---|---|
| wall | 1.7–2 × off; about 240–280 s on the machine of the results document, against 1,190 s | C for the ratio (316 s against 186 s), E for the other machine |
| key states of tasks | about 1.9 M | C |
| resolves | 6–15 M, against 141–165 M | C for 14.5 M; E for 6 M after the tuning of §3.1 |
| task runs | about 8 k | C |
| duplication | ≤ 1.05 | C: 1.01, one run |
| heap per builder | 0.9 GB without a budget; the budget otherwise, at the cost of §5 | C |
| realistic mode (escalated at 5 s) | wall 1.07 × off against 3.9 × today | C |

On a cluster the gain should be larger, because every resolve that is no longer made also saves storage CPU and a round trip (E, §2.2).

### 6.2 Step plan

Refactoring first, each step one commit, `bazel test //...` and `reformat` after each.

1. **RecursiveComputer: stalls without scans** (refactoring, no change in behaviour). Record on each blocked key the keys it is blocked on. Report the waiting keys reachable from given keys. Run the cycle detector only when the given keys are blocked and no waiting key is reachable.
2. **RecursiveComputer: runs.** A run counter, with `BeginRun`. Locality per run (S1), parking and demand (S2), lookup again on resume (S3). All inert while no second run begins, so off, collapsed and today's tasks are unchanged.
3. **RecursiveComputer: quiescence.** Wait until nothing is queued, running or uploading, by condition variable (the prototype polls). Uploading must be able to drain repeatedly: today `GracefullyStopUploading` is final.
4. **Session runner, in-process.** `InProcessFanOutBatchRunner` keeps sessions: at most one run per session at a time, one session per evaluator, rules S4 and S5, the budget and the drop. Tests of §6.4. Then the gate of §6.3.
5. **Executor: split session from run** (refactoring). Everything `execute()` derives from the action except its requested keys and `fan_out` moves into a session object: object pool with its upload stream, readers, computer, `RecursiveComputer`, queues. For actions that are not tasks the session lives for one action, as today.
6. **Executor: keep sessions of tasks.** A cache of capacity one or two, keyed by the identity of §3.1, with idle timeout and heap budget. The object pool's `SendQueuedObjects` runs for the life of the session, not of the action ("may only be called once", C: `object_pool.go`), and `FlushTags` ends every run. A cancelled action drops its session.
7. **Affinity** (optional, after the scheduler honours the key): the remote runner sets a random key per build attempt.
8. **Cluster run**: the force run of the review's §6 with sessions on and off.

Steps 1–4 are what the prototype covers (about 550 lines of non-test code, most of it the runner). Steps 5 and 6 are the larger and unmeasured part. **Open point for Ed (@EdSchouten):** step 6 keeps an upload stream and buffered objects alive between actions on a builder, which the executor does not do today. If that is unwanted, the pool would need a way to detach at a quiescent point and attach again.

### 6.3 Gate

In-process, `TestStep9FanOut` at 10^6 keys (bbs template, s = 6), 2 evaluators, batches ≤ 64, three runs, medians for times, counts in every run. All of the step 9 gate, unchanged:

- completes; 0 mismatches; duplication ≤ 1.05 under force; stored tags identical between off, collapsed and force; uncovered deep entries 0; largest height ≤ 192; coordinator key states as today.

Added for sessions under force:

| metric | threshold | prototype |
|---|---|---|
| wall | ≤ 2.5 × off | 1.7 × |
| key states of tasks | ≤ 2.5 × keys | 1.82 × |
| tag resolves | ≤ 10 × off | 6.7 × |
| function calls | ≤ 2 × off | 1.2 × (2.40 M against 2.03 M) |
| key states per session | ≤ budget + the largest run (100 k) | – |
| with a budget of 50% of the keys | wall ≤ 2.5 × off, duplication ≤ 1.05 | 1.8 ×, 1.03 |
| heap retained per session | ≤ 1.1 KB × its key states | 0.94 KB |

Added for the other modes:

| metric | threshold |
|---|---|
| off and collapsed | resolves, tag writes and key states equal to the commit before; wall within 5% + 1 s |
| escalated at 5 s, sessions on against off | wall not higher; duplication at most + 0.05; stored tags identical |
| sessions disabled by flag | today's numbers within noise (the fallback is real) |
| sessions dropped at random (every tenth run) | the step 9 gate still holds |
| `evaluation_test` | 10 runs in a row, 3 under the race detector |

A failed threshold blocks the merge, as in the review.

### 6.4 Tests

- `TestFanOutStoredTags` and `TestFanOutIdentity` with sessions on, with affinity and without, and with sessions dropped at random.
- One test per rule: a unit local to run 1 and foreign in run 2 is not computed twice (S1); leftover work does not advance unless needed (S2); a suspended key that another builder stored is not computed (S3); a run reports only units its own keys need (S4); a cancelled or failed run leaves no session (S5).
- A cycle between keys inside a session is still reported, and a cycle between tasks is still broken through `local_keys`.
- Under FVW (`-nopr92` branch): `TestFanOutConvergesOnKeptValues` with sessions.

## 7. Not covered

- **The executor part** (steps 5 and 6) and any cluster run. The demo cluster could not be used in this environment (results document §5).
- **Force at 10^6 without sessions** was not repeated on this machine. The ratio to off is taken from the results document.
- **One run per configuration.** Duplication and task runs vary with scheduling.
- **More than two evaluators.** The share of the graph each session holds should fall with more builders, but more slowly than 1/N (E, §5).
- **Real functions.** The harness's functions are trivial, so the saved function calls (8.5 × off today, 1.2 × with sessions) count for little here and for more in a real build (E).
- **Escalation policy.** §2.3 shows that late escalation delegates nothing and early escalation duplicates the kept share. That is outside this study.
- **The first-value-wins branch.** The prototype is on the #92 branch only.
