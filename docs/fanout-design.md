# Fan-out: evaluating one build on several builders

2026-12-11. Design and analysis only. No cluster, build or Bazel was run. What was run: code reading, `go tool pprof` on existing profiles, and four single-core Python models on the recorded bb-storage graph (local scripts, not on this branch).

- Code references are to a local tree at 001bb7c0 (#92 plus the local lease fix). `rc.go` is short for `pkg/model/evaluation/recursive_computer.go`.
- Graph: `graphs/bbs2/edit2.full.txt`, bb-storage `//cmd/bb_storage`, 201,214 keys, 810,245 edges. Profiles: `readcost/prof-p92fix`.
- Each claim is marked **C** (confirmed: code reference or measurement with file), **P** (plausible: follows from what we read, not measured) or **E** (estimated, including every model result).
- The models use unit cost per key, single-threaded tasks, instant storage and no scheduling latency. They give direction, not predictions.
- Target scale: 10^7 to 10^8 keys per build, against 2 × 10^5 today.

## 1. Summary

**Recommendation.** Fan out, but not as "a child evaluates a subgraph". Make it flat:

1. **Units, not subgraphs.** A fixed set of key types ("unit types", a superset of the F6 frontier types) is never nested into another key's graphlet. A parent's stored entries then depend on a unit only through its key and value.
2. **One cache entry that needs no descent.** Each unit key also gets an F6 deep entry whose cut is the overridden keys ("whole-input entry"). Finding a unit that any builder finished under the same inputs costs one tag resolve. This is how a parent resumes.
3. **Evaluators never wait.** A task evaluates what it can and ends with "done" or "needs these unit keys". Its progress is in the cache, so running it again is lookups only.
4. **One coordinator per build waits.** It keeps the table of unit keys in flight, groups needed keys into batches by a hash of a route key, and submits them through the scheduler. There is one waiting party per build, so a finite pool cannot deadlock.
5. **Routing by key hash is soft.** It gives builder caches affinity and removes most duplicate work. Losing a builder or the coordinator costs speed only.
6. **Bound one builder first.** Depth-first admission and dropping evaluated keys to small stubs are needed inside every evaluator anyway, and take one builder to about 10^7 keys.

**The numbers that matter.**

| | number | status |
|---|---|---|
| Resident memory per key in a builder today | about 0.6–1.0 kB for a key that was a cache hit, plus 3 GB of fixed pools. 10^7 keys: 6–10 GB of key state. 10^8 keys: 60–100 GB | E, from the in-use heap profile (§2) |
| Why "a child per subgraph root" fails | The closure of one `TargetActionResult` is 46% of the graph on average. 120 sampled `ConfiguredTarget` closures overlap 10.3 times | C (`units_out.txt`) |
| Duplicate work, "evaluate inline until memory is short, then delegate" | 2.5 times at 4 slots, rising to 50 times at 256 slots | E (`dupsim_out.txt`) |
| Duplicate work, "always delegate unit keys" | F6 frontier types: 1.13 times at 4 slots, 4.9 times at 256. With `Target` and seven hub types added: 1.03 and 2.0 times | E (same) |
| A hit on a child's entry today saves the parent no memory | A lookup descends the hoisted closure, which is 92% of all keys | C (`read-cost.md` §1) |
| Cost of a cold build per key | 1.37 ms builder CPU and 2.96 ms storage CPU. 10^8 keys: 38 and 82 CPU-hours before duplication and re-runs | C per key (`prof-p92fix/summary.txt`), E extrapolated |

**Two things to decide before any code** (§13): whether whole-input entries are written for every unit key (recommended) or only for requested keys, and which types are units, because the unit set shapes stored graphlets and is shared with F6.

## 2. Memory today (question 1)

### 2.1 What a builder holds per key

| item | size | where | after the entry is stored |
|---|---|---|---|
| `KeyState` struct | 288 B (C: field sizes, `rc.go:1521-1574`). With its map entry: 56.6 MB in use for 185,613 keys, about 305 B per key (C, sampled profile) | `rc.go:480` | Only `keyReference` (40 B) is needed. Timestamps, `progress`, queue pointers, `blocking` and the prototype fields are not |
| entry in `rc.keys` | 40 B key and 8 B pointer plus map overhead; included in the row above | `rc.go:119` | needed while the key can be requested again |
| `keyTypeName` | a new string per key, 9.5 MB in use (C: profile, `strings.Builder`; `rc.go:521`, `:932`, `:1073`) | | can be interned |
| key message (`staticMessageFetcher`) | about 100 B plus the key bytes. On a hit it is a view into a decoded cache object and keeps that whole object alive after the pool evicts it (P) | `rc.go:919`, `:1066` | re-fetchable; the code has a TODO for it (`rc.go:918`) |
| value state after upload (`variableDependenciesUploadedValueState`) | 160 B: `DependenciesHashRecord` reference 40 B, lookup result reference 72 B, two slices (C: 31 MB in use for 186k keys) | `rc.go:2926-2933` | the 40 B reference is needed by parents; the rest can be looked up again |
| hoisted and settled lists | 8 B per entry; 10.0 hoisted dependencies per key on average (C: `read-cost.md` Q2) | `rc.go:1964-1965` | needed only if a parent may nest the key |
| value, before upload | record size mean 462 B, p99 6.1 kB, max 545 kB (C: `units_out.txt`) | `rc.go:2388-2390` | already dropped: the uploaded state reloads it from the lookup result (C: `rc.go:2429-2434`, `:2517-2524`) |
| graphlet, between build and upload | value plus nested evaluations | `rc.go:2021-2030` | already dropped |
| native object (`ks.object`) | type dependent (encoders, compiled `.bzl`); never dropped (C: `rc.go:1564`, `:1152`) | | re-computable from the value |
| parsed object pool | 1 GB, process-wide (C: `bonanza_builder.jsonnet:17-21`) | | a cache |
| buffered objects | up to 2 GB per action; evictable once written (C: `bonanza_builder.jsonnet:22-25`, `executor.go:127-134`) | | a cache |

Measured (C, `prof-p92fix`, bb-storage):

- After the cold build the builder's RSS is 4.23 GB and the Go heap in use 3.54 GB. Most of it is the two pools and garbage; this number says little about per-key state.
- The in-use heap profile was taken at a collection during the no-op, where all 185,613 keys are hits. 1.28 GB in use: about 0.87 GB decoded objects reached through the pool, and 116–186 MB of key state, depending on whether per-object bookkeeping (`buffered.objectReader.ReadObject`, `protorecord.NewRegion`) is counted. That is **0.6–1.0 kB per hit key** (E: a sampled profile at one moment, so a lower bound on the peak).
- For a key that is computed, add the value and the graphlet until upload, and the direct-dependency list. Estimate 1.5–2.5 kB (E, not measured; stage 0 measures it).

### 2.2 Extrapolation, one builder, today's code

| keys | key state (live heap) | with pools | fits |
|---|---|---|---|
| 2 × 10^5 (bb-storage) | 0.1–0.2 GB | 3–4 GB | yes (C) |
| 10^7 | 6–10 GB | 9–13 GB live; RSS up to twice that without a Go memory limit | a 32 GB node (E) |
| 10^8 | 60–100 GB | 65–105 GB live | no cheap node (E) |

Two more things make it worse than the table (P):

- **Breadth-first growth.** Every requested dependency gets a `KeyState` and is queued at once, first in, first out (`rc.go:476-490`, `:645-653`). The set of keys that exist but are blocked is not bounded by anything but the graph.
- **One lock.** All key state is behind one `sync.RWMutex` (`rc.go:116`). Whether it scales to 32 or 64 cores is not measured.

### 2.3 What can go once an entry is stored

- **Must stay** for a key that a later parent may still request: key reference and `DependenciesHashRecord` reference, 80 B, plus the map entry. Call this a stub, about 170 B (E).
- **Can go and be looked up again:** the key message, the lookup result reference, the native object, and for keys that are never nested the hoisted and settled lists.
- **Can go completely:** keys nested inside a stored graphlet whose owner is a stub. A later request for one is an ordinary lookup.

Looking up an evicted key again is only cheap if the lookup does not cascade. Today it does: the second resolve needs the values of the hoisted dependencies, each of which is validated the same way (`rc.go:2164-2205`), and the closure is 92% of the graph. With units and whole-input entries (§3) a re-lookup stops at the nearest unit keys.

| keys | stubs for every key | stubs for unit keys only (19% of keys in bb-storage) |
|---|---|---|
| 10^7 | 1.7 GB | 0.3 GB |
| 10^8 | 17 GB | 3.2 GB |

(E.)

**Does eviction alone go a long way?** For memory, yes: with depth-first admission, stubs and units, one 8–16 GB builder holds 10^7 keys, and 10^8 with stubs for unit keys only (E). For time, no. At 1.37 ms of builder CPU per key, 10^8 keys are 38 CPU-hours on one machine, behind one lock, and storage needs twice that. Eviction is stage 1 because every evaluator needs it. Fan-out is for wall time and for using small nodes.

## 3. Are stored entries identical? (question 2)

### 3.1 Today: yes for hits, with one caveat that is not new

A key's stored hit depends on its dependencies through four things: each dependency's `DependenciesHashRecord` reference, its hoisted list, its settled list, and its graphlet when nested.

| dependency was | reference | hoisted list | settled list | graphlet |
|---|---|---|---|---|
| computed here | from key and value (`rc.go:534-542`) | gatherer over direct dependencies (`:1422-1449`) | `computeSettledDependencies` (`:1433`) | built (`:1981-2019`) |
| graphlet hit | from key and the stored value (`:2231`) | the dependency list the hit was stored under (`:2238`), which is the writer's hoisted list (`:2505-2512`, `:2737`) | the same function over that list (`:2233`) | read from the stored hit (`:2962-2971`) |
| value hit | same | gatherer re-run over the stored direct dependencies (`:2256`) | same function | rebuilt |

- All four are functions of content, by induction over the nesting order, on the determinism assumption the cache already makes. (P: argument from the code, not a test.)
- The same builder already mixes these routes. A parent that builds its graphlet reads a nested dependency's graphlet from memory or from storage, depending on whether the upload has finished (`rc.go:692-709`). A warm build is almost all hits and its parents' lookups match entries written from computed dependencies (C: 185,612 graphlet hits and 0 computations in the no-op, `cluster.log`).
- A key evaluated by a child is, for the parent, a graphlet hit. So **hit entries are identical whether a dependency was evaluated locally, by a child, or found in the cache** (P).
- Every evaluated key is uploaded, not only the requested one (`rc.go:386-422`, `executor.go:470-482`), so a parent that needs a key nested inside a child's graphlet finds its own entry (C).
- **Caveat.** Initial and missing-dependency entries are not functions of content. They are merged with what is already stored and carry a clock value (`rc.go:2568-2655`). They can cause a miss, never a wrong hit (`read-cost.md` Q4). Fan-out adds concurrent writers, which two concurrent builds already are.
- The action's tag key covers the signature key, reference format, encoders, the hash of the overridden key references, chunking parameters and the hoisting limit (`executor.go:266-270`). A child action with the same overrides and chunking parameters reads and writes the same tags (C). Nothing else from the action enters a tag key, so a scheduling field added to `Action` cannot leak into one (C).

### 3.2 What must change

Identity holds today, but the hit path gives the parent no memory relief, because it must hold a `KeyState` for 92% of the keys below the child's key. Changes, all intrinsic to key type:

1. **Unit types are never nested and never settled through.** The parent's entries then depend on a unit only through key and value, like an overridden key.
   - The prototype switch covers one of three places. `hoistDependency` checks it (`rc.go:1352-1355`). `computeSettledDependencies` still replaces a unit that orders after the key by its settled dependencies (`:1228-1241`), and `nestDependency` nests a hoisted dependency of a nested key without the check (`:1372-1374`). (C.)
   - This is F6 §4.5 with a larger type set. It changes the layout of stored graphlets, so the set is global and belongs in `ActionTagKeyData`: builders or workspaces that used different sets would not find each other's entries.
2. **Whole-input entry for unit keys.** An F6 deep entry (scope `DEEP`) whose stop set is the overridden keys: tag key = action tag key, evaluation key, hash of the overridden keys' `DependenciesHashRecord` references. Value: a reference to the key's graphlet lookup result, plus F6's coverage references (§8).
   - Sound for any key: every path from a key to an input crosses the overridden keys (F6 §4.9 with the coarsest cut). (P.)
   - No initial entry is needed, so it is one resolve with no dependencies to evaluate first.
   - F6 has this entry for requested keys only. A child's requested key is a unit key, so the two rules meet. Whether to write it for every unit key is question 1 in §13.
3. **A value state for "a unit key someone else evaluates".** Dependents block on it. The cycle detector must not treat "nothing runnable, some keys blocked" as a cycle when keys wait for another builder (`rc.go:204-222` would, C).
4. **Outcomes stop at unit keys.** `GetEvaluations` walks hoisted lists from the requested keys (`rc.go:767-792`). After a whole-input hit the builder does not know the unit's hoisted list. Define outcomes as "requested keys and their hoisted closure up to and including unit keys", for every build, so that a `Result` does not depend on who evaluated what. F6 §4.8 needs the same change.
5. **Errors are not stored** (`rc.go:1877-1879`, C), so a failed child cannot be found as a hit. §9.

## 4. Mechanism (questions 2 and 4)

### 4.1 Roles

- **Evaluator.** `bonanza_builder` as today, one action at a time (`cmd/bonanza_builder/main.go:205`, C). New: it never waits for another builder.
- **Coordinator.** The same binary in a second role, on its own platform queue, with many worker threads and no evaluation. The client's action goes here. It is the only party that waits.
- **Scheduler and storage.** Unchanged in protocol. The scheduler already deduplicates identical actions in flight: the key is the SHA-256 of the marshalled action (`in_memory_build_queue.go:412-447`, C), and builders encrypt with an all-zero nonce, so identical plaintext from the same client key gives identical actions (`pkg/encryptedaction/action.go:49-54`, C).

### 4.2 One task run

An evaluator receives `Action{overrides_reference, requested_keys = a batch of unit keys, chunking_parameters, fan_out}`. `fan_out` holds scheduling data only: the routing rule and the keys to treat as failed (§9).

1. For each requested key: resolve its whole-input entry. A hit means it is done.
2. Otherwise evaluate as today. At a cache miss on a unit-type dependency:
   - if the routing rule assigns it to this task and memory allows, evaluate it here;
   - otherwise mark it as waiting and carry on with everything else.
3. When nothing is runnable any more, finish uploads and return. `Result` lists the requested keys that are done and the unit keys that are needed, each with a route hash.

Every key the run did evaluate is stored, so the run is never wasted.

### 4.3 The coordinator

- Table: unit key reference → `queued`, `running`, `done` or `failed`, plus which batches wait for it. Only keys in flight are kept. A key that finished and was dropped is re-submitted if asked for again; that run hits the whole-input entry and returns at once.
- It starts with the client's requested keys, submits batches, and for every "needs" answer adds the new keys and re-submits the batch when its needs are done.
- It merges the children's progress and forwards it on its own event stream (§9).
- Memory: about 150–200 B per unit key in flight (E). No evaluation state.

### 4.4 Why yield and re-run (question 4)

| option | verdict |
|---|---|
| Parents wait while holding a slot | Rejected. A builder runs one action (C), so every waiting parent removes a builder, and a tree deeper than the pool deadlocks. |
| A separate slot class for waiting parents | Rejected as the general mechanism. A waiting parent holds its key state, and memory is the scarce resource. When memory runs out the parent has to give up its state anyway, which is a yield. Kept for exactly one party, the coordinator, whose state is small. |
| Continuation-style actions | Same as yielding, with a continuation that is empty: the action itself, because progress is in the cache. |
| **Yield and re-run, one coordinator per build** | **Chosen.** No evaluator ever waits, so there is no wait tree and no deadlock. Liveness under a memory limit needs yielding in any case. |

Cost of a re-run: one resolve per unit dependency that is now done, and lookups for the run's own earlier keys. In the model every task ran 2.0 times (E, `dupsim_out.txt`). An evaluator may keep a suspended run's state as soft state and continue from it when the batch returns to it; if it is gone, the cache does the same job.

**Where the wait lives.** In a coordinator action, not in the scheduler, because the scheduler cannot see keys (actions are encrypted to the platform) and stays generic. Scheduler-native suspended tasks are the alternative (§13, question 3).

**Cycles.** Two batches that need each other's keys show up in the coordinator's table as a wait cycle with nothing running. It re-submits one batch with "evaluate these keys here", and the evaluator's existing detector breaks the cycle or reports it (`rc.go:209-303`). (P.)

### 4.5 Collapsed mode: no fan-out penalty for small builds (added after review)

Question: does the design collapse coordinator and evaluator when the graph is small? As written above, it does not: the client's action goes to a coordinator on its own queue, and the routing rule spreads unit keys over evaluators by hash, whatever the size. Two kinds of cost need separating.

**Scheduling costs can be collapsed.** These are the coordinator hop, yield and re-run (2.0 runs per task in the model), batching, and duplication between evaluators (1.03–1.13 times at 4 slots). Scheduling never changes a stored entry or a tag key (§5.3), so the builder may decide per build, at run time:

- **Start collapsed.** The builder that takes the client's action is coordinator and the only evaluator, in one process. Its routing rule is "everything here". There is no extra action, no yield and no second evaluator, so there is nothing to duplicate. A build that fits behaves as today, plus stage 1's memory bounds.
- **Escalate once, one way.** Switch to fan-out when either signal fires:
  - the live heap reaches the memory budget after stubs and eviction (stage 1);
  - parallelism is being left unused: unit keys are ready to run, every local thread is busy, and the build has run for longer than a threshold.
- **On the switch,** the routing rule becomes key-hash routing, and this process keeps its own hash share. Only unit keys this process has not started are delegated. Everything it has evaluated is stored, or is being uploaded, so a child that needs it gets a hit.
- **This is not the "evaluate inline until memory is short, then delegate" policy rejected in §5.3.** That policy is costly because many tasks compute shared lower parts inline at the same time. Before the switch there is only one task; after it, the "always delegate units that are not mine" rule applies. Whether the switch itself causes a burst of duplicate work is for stage 3 to measure.
- **Never switch back** during a build, so a build cannot oscillate.

**Stored-shape costs cannot be collapsed.** These are unit types never being nested, and whole-input entries (stage 2): about 8% more tag writes on a cold build of bb-storage (E). They decide what is stored and under which key, so they must not depend on the size of the build, or a small and a large build of the same workspace would not share entries. They therefore need to pay for themselves at every scale. The case is F6's: a no-op of one resolve, and re-validating a finished unit in one resolve. If the corpus shows they do not pay off on small graphs, the unit set should shrink for everyone, not per build.

**Consequence for §4.1:** the coordinator is a role that any builder takes for its own action, not a separate queue. A separate coordinator queue is only needed if coordinators should run on different machines from evaluators, which is a deployment choice.

**Staged plan:** stage 3 adds escalation, with one more number to check: on the bb-storage and self-build graphs with a generous budget, the collapsed run's CPU-seconds and resolves equal the single-builder baseline (ratio 1.00).

## 5. Where to cut (question 3)

### 5.1 What the graph says

| measurement (C: `units_out.txt`, `regions_out.txt`) | value |
|---|---|
| keys of F6 frontier types | 38,475 of 201,214 (19%) |
| other keys with exactly one nearest frontier ancestor | 114,104 of 162,739 (70%) |
| other keys shared by two or more | 48,609; 21,101 of them are `Target` |
| transitive closure of a `ConfiguredTarget` | median 1,225 keys, mean 14,057, maximum 158,926 (sample of 120) |
| transitive closure of a `TargetActionResult` | mean 92,611 keys (sample of 60) |
| keys one `ConfiguredTarget` owns alone | median 0, p99 23, maximum 17,793 (one target with about 5,900 dependencies) |
| longest chain: all keys / `ConfiguredTarget` / `TargetActionResult` / loading, analysis and execution frontier keys together | 252 / 59 / 47 / 101 |
| what a frontier key reaches without crossing another frontier key, summed over all frontier keys | 134 times the graph. Each `Target` is reached from 297 units on average, each `TargetProvider` from 981, each `HttpFileContents` from 2,268 |
| the same with `Target`, the per-edge target types, `CanonicalRepoName`, `Select` and output roots added as boundaries | 8.7 times |

Consequences:

- **A subgraph below a root is not a unit of work.** Closures are large and overlap heavily. Whoever takes "everything below K" takes a large share of the graph, and so does its neighbour.
- **Unit keys are small.** Most own a handful of keys. They are the right grain for deduplication and too fine for scheduling: 38k–67k tasks for 201k keys in the model. So units are **batched** for scheduling (§6.2).
- **The F6 frontier is not enough for deduplication.** Shared keys that are not frontier keys (`Target`, module resolution, repository contents) sit inside almost every unit's reach, and concurrent tasks compute them again.

### 5.2 Unit types

- Start from the F6 frontier: `ConfiguredTarget`, `TargetActionResult`, `Package`, `CompiledBzlFile`, the repo tier and the source tier.
- Add `TargetCompletion`. `BuildResult` depends on one per requested target; for `//...` with 10^6 targets the root task would otherwise hold all of their private keys.
- Candidates that the model says matter: `Target`, `TargetProvider`, `HttpFileContents`, `ModuleDotBazelContents`, `QueryExpansion`, `PackageTargets`, `CompiledBzlFileGlobal`, `CanonicalRepoName`. With them duplicate work at 64 slots falls from 4.65 to 1.94 times (E).
- A unit type costs one tag per key and input state, and it changes graphlet layout. F6 found that `Target` as a frontier helps `BUILD` edits and hurts source edits (f6-design §4.6). **The set must be chosen once, for the read path and fan-out together**, on the corpus: one global set that minimises the cost summed over the corpus, because workspaces that used different sets would share no entry, not even for common dependencies.
- Fetches and build actions already go through the scheduler and are deduplicated in flight (`pkg/remoteexecution/remote_client.go:58-74`, C). What duplicates is analysis CPU in builders, not actions.

### 5.3 What is dynamic, and on which signal

None of this changes a stored entry or a tag key.

| decision | signal | by |
|---|---|---|
| evaluate a unit dependency here or report it as needed | the routing rule; under pressure, also live heap against the budget | evaluator |
| admit a new root from the batch | live heap against the budget; prefer finishing started keys (depth first) | evaluator |
| drop evaluated keys to stubs | live heap | evaluator |
| number of buckets, splitting a bucket | keys in flight and age of the oldest queued batch per bucket; number of evaluators | coordinator |
| batch size | a cap in keys, lowered when an evaluator reports that it stopped admitting | coordinator |

**No estimate of subgraph size is used.** A size is not known before evaluation, and the policy that needs one ("evaluate inline while it fits, delegate when it does not") is the worst one in the model: every task computes the shared lower part of the graph itself, and work grows from 2.5 to 50 times as slots are added (E). A size hint stored in the initial entry would be possible, as advice. We do not recommend it.

## 6. Duplicate work, routing and loss (question 5)

### 6.1 Three layers of deduplication

1. **Inside an evaluator:** `rc.keys`. Keys routed to the same batch are evaluated once (C).
2. **Across evaluators, within a build:** the coordinator's table. A unit key is in flight at most once (P).
3. **Across coordinators with the same builder client key:** the scheduler's in-flight deduplication, for batches with identical content, in practice single-key actions (C for the mechanism).

Not covered: keys that are not units and are reached from several batches at the same time. That is the remaining 1.03–2.0 times in the model. If the corpus shows it stays high with an acceptable unit set, the next step is a key-level claim ("I am computing K") held by the coordinator. We would not start there: it is a call per computed key.

### 6.2 Routing

- `bucket = hash(route key) mod B`. A needed key's route hash is computed by the evaluator's computer, so the coordinator stays generic. Default: the key reference. Better: the repository and package of the key's label, so that keys of one package share a batch and edges inside a package stay local. (P; the recorded graph has no labels, so locality is not modelled. The corpus statistic "share of dependencies that stay within a directory subtree" decides it, `reference-graphs.md` §6.2.)
- A batch prefers the evaluator that last ran its bucket. The scheduler has worker stickiness per invocation key (`in_memory_build_queue.go:1483`, `:2811-2815`, C); it needs a key extractor that can see a plaintext bucket tag on the action (today's takes only the context, `pkg/scheduler/invocation/`). (P.)
- With affinity, each builder's parsed object pool and tag cache (F3) hold its buckets' keys. The pool as a whole is then a partitioned cache whose size grows with the number of builders (P).
- Routing is a preference. Any evaluator can run any batch and finds earlier work in storage.

### 6.3 Scale-down and loss

| lost | what is lost | status |
|---|---|---|
| an evaluator | keys of its running batch that were not uploaded yet, and its caches. The coordinator re-submits; stored keys are hits. Tags are written while the build runs and flushed at the end (`executor.go:470-482`, `:604`) | P |
| the coordinator | the table. The client's action fails, the client retries, and every finished unit is one whole-input resolve | P |
| the scheduler | every queued and running task, as today | C (in-memory queue) |
| a builder added | takes batches at once; no state to hand over | P |

Speed only in each case. No entry or tag key depends on which builder wrote it (§3).

## 7. Cost model (question 8, second half)

Constants (C: `prof-p92fix/summary.txt`, `cluster.log`, `read-prototypes.md`):

| | per key |
|---|---|
| builder CPU, cold | 1.37 ms (276 s for 201,214 keys, 329,682 function calls) |
| storage CPU, cold (shards and frontend) | 2.96 ms (596 s) |
| builder / storage CPU for a hit, today | 0.29 / 0.75 ms |
| the same with F1 + C3 + C4 | 0.13 / 0.16 ms |
| tags written, cold | 2.29 |

Model:

- **Work.** `W = keys × (1.37 ms × d + h × lookup cost)`, with `d` the duplication factor and `h` the lookups per key that re-runs add. In the model `h` is 3–5 (E).
- **Wall time.** `T(N) ≈ max(W / (N × cores × η), L)`. `L` is the critical path: the unit chain (about 100 in bb-storage, E 200–500 at scale) times one coordinator round trip per hop, plus the largest single unit.
- **Memory per evaluator.** Fixed pools, plus the batch in progress at 1.5–2.5 kB per key, plus stubs. An 8 GB node with 2 GB of pools and a 2 GB budget for work in progress holds about 10^6 keys in progress (E).
- **Number of builders.** Memory needs few: 10^8 keys in batches of 10^5 fit any pool. CPU sets the count.

| 10^8 keys, cold, `d` = 1.5, `h` = 4, today's read path | value (E) |
|---|---|
| builder work | about 90 CPU-hours |
| storage work | 82 CPU-hours for writes, plus lookups |
| 64 evaluators × 4 cores, η = 0.7 | about 30 minutes |
| 256 evaluators × 4 cores | about 8 minutes, close to `L` |
| storage | needs as many cores as the builders, or more |

In the model on bb-storage, 64 slots finish in 29,738 key units against 201,213 for one (6.8 times), limited by one unit of 17,794 keys that the model evaluates serially (E). A real evaluator runs a unit's keys in parallel.

## 8. Interaction with the read path (question 6)

| | effect of fan-out |
|---|---|
| **F6** | Prerequisite, in two parts: unit types are never nested, and the deep-entry scope exists. Fan-out uses its coarsest cut. F6's tiered cuts stay what makes edits cheap; fan-out does not need them. |
| **F6 at scale (risk)** | F6 chose cuts on a graph where 74% of configured targets have no configured-target dependency. A `ConfiguredTarget`'s cut at the loading tier is every package below it: mean 25.5 here, but about the whole package set for a target on top of a deep graph. The cut lists then grow with keys × depth. To be checked on the corpus before F6's stop sets are fixed. (P.) |
| **F1** | Unchanged. It halves lookups of ordinary entries; whole-input entries are already one resolve. |
| **F3** (builder tag cache) | Worth more: a re-run on the same evaluator finds its earlier resolves in the cache. This is the reason for bucket affinity. Without it re-runs cost `h` × 0.29 ms of builder CPU per key. |
| **C4** (tag streams) | Worth more: a run resolves its boundary in bursts, which batch well. |
| **Prefetch hint** | New use (speculative): a hint keyed by the request ("the unit keys this request probably needs") lets the coordinator submit batches before they are discovered. A wrong hint costs work on keys nobody needed. |
| **Lookup counts** | Cold: one extra tag written per unit key (38k on 461k tag writes for bb-storage, +8%, E) and `h` = 3–5 resolves per key against 2 today (E). No-op with identical inputs: one resolve at the root, as in F6. Edit: F6's numbers, plus one tag write per unit key visited. |
| **Lease renewal** | A whole-input hit skips the entries below it, so they are no longer renewed by being read. This is F6 §4.4, and fan-out makes it mandatory: a unit's whole-input entry references the whole-input entries of the units in its cut, so its lease covers the closure. The entry object is a function of the unit's subgraph, not of the inputs' hash, so unchanged units reuse their objects across input states (P). |
| **Renewal load** | Moves from one renewal per resolve to a walk inside storage per renewal period, as in F6. Several evaluators that resolve the same stale hub at once start the same walk; the frontend shares walks per process (`leaserenewing/resolver.go:58`), not across frontends (P). |

## 9. Failure, cancellation, progress (question 7)

- **A key fails in a child.** The child's `Result.failure` carries the stack of keys and the status (`evaluation.pr`, `Result.Failure`, C). The coordinator marks the key failed and re-submits the batches that need it with the key and a reference to the failure in `fan_out`. The evaluator gives the key a failed state whose error carries the child's stack, so the client's stack trace runs from the requested key through the unit into the child, as today (`executor.go:549-570`).
- **Failures are never stored**, as today. A key that fails is evaluated once per build, by the coordinator's table.
- **Infrastructure failure of a batch** (worker lost, timeout): the coordinator re-submits a bounded number of times, then fails the keys.
- **Cancellation.** The client's stream is the only waiter on the coordinator's operation; when it goes, the scheduler removes an operation without waiters after a timeout (`in_memory_build_queue.go:2421-2424`, C), the coordinator's context ends, and its child streams close the same way (`pkg/remoteexecution/remote_client.go:69-86`, C). (P for the whole chain.)
- **Progress.** The coordinator is the submitter of every batch, so it can read their `Progress` events. It sums the counters, merges `oldest_evaluating_keys`, adds "unit keys queued / running / done", and sends that on its own stream. The client needs no change beyond showing the new counters (P).
- **Fairness.** Batches should carry the root client's invocation keys, not the builder's, or one large build starves others. The scheduler derives invocation keys from the submitter's authentication (`pkg/scheduler/invocation/`, C), so this needs a way to pass them on (P).

## 10. What to measure (question 8, first half)

On bb-storage and the Bonanza self-build, on this machine, one heavy run at a time:

| experiment | how | number |
|---|---|---|
| Memory per key at the peak | heap profile during the cold build, not after it; log `len(rc.keys)` and blocked keys with it | bytes per computed key |
| Identity | Extend the graph dump (`prototype_graphlets.go:188-228`) with each key's lookup result reference. Build once with one builder, once with every unit delegated to two evaluators, on fresh clusters. Compare key → value fingerprint → lookup result reference | mismatches = 0 |
| Duplication | sum of `compute_calls` over evaluators against 329,682 for one builder | model: 1.03–1.13 times at 4 slots |
| Overhead | task runs, resolves and CPU-seconds per process against the single-builder run. Four cores cannot show speed-up; they show total work | CPU-seconds ratio |
| Memory limit | evaluators with a budget well below the single-builder peak complete the self-build | peak RSS ÷ budget ≤ 1 |
| Loss | kill an evaluator, then the coordinator, mid-build | build completes; recomputed keys |
| Replay | `recursive_computer_replay_test.go` replays a recorded graph through the real `RecursiveComputer` with a synthetic computer (C). Run it with forced fan-out in-process | same graphlets as the single-computer replay |

For 10^7–10^8, on a real cluster, with the synthetic computer in place of analysis:

- **The generator must be implicit:** a key's type, dependencies, value and cost are derived from a seed and the key, on demand. A 10^8-key graph is then never held anywhere (`reference-graphs.md` §6.2 item 6).
- **It must reproduce what drives this design:** unit types and their share; fan-in with a heavy tail (hub targets, toolchains); keys per unit, including a few very large units; chain depth; directory locality of edges, for routing; value sizes per type; dependencies discovered in several passes; and edits.
- **Validation as in the corpus plan:** generate at bb-storage's size from bb-storage's parameters and require the statistics of §5.1 and the duplication numbers of §1 to come out.
- **Runs:** 10^6, 10^7, 10^8 keys; evaluators 1, 4, 16, 64, 256; cold, no-op and edit.
- **Report:** wall time against evaluator count, efficiency, duplication factor, peak RSS per evaluator and for the coordinator, task runs per 1,000 keys, storage operations per second.
- **Storage to provision:** about 1.7 kB and 2.3 tags per key (E, from `read-cost.md` Q5), so about 170 GB for 10^8 keys.

## 11. Staged plan

Each stage is useful without the next.

| stage | what | one number to check |
|---|---|---|
| 0 | Instrument: peak heap per key, blocked-key count, per-type key counts | bytes per computed key (E today: 1.5–2.5 kB) |
| 1 | Bound one builder: depth-first admission, stubs after upload, key messages re-fetched, interned type names, `ks.object` dropped under pressure | live key state ≤ 250 B per key on the self-build |
| 2 | Unit types never nested or settled through; whole-input entry (F6 scope). `.pr` changes: unit set hash in `ActionTagKeyData`, scope `DEEP` in `LookupTagKeyData`, `hit_deep` in `LookupResult` | resolves to re-validate a finished unit: 1. Extra tag writes on cold: + number of unit keys |
| 3 | Yield: waiting state, `Result.needed_keys`, `Action.fan_out`, coordinator role taken by the first builder, collapsed by default with one-way escalation (§4.5). Single-key batches, routed by key reference | identity mismatches = 0; duplication factor; collapsed run against the single-builder baseline = 1.00 |
| 4 | Batches by bucket, package route key, scheduler affinity, F3 | task runs per 1,000 keys (single-key model: 380–670; target below 5) |
| 5 | Memory budget in evaluators; loss tests | peak RSS ÷ budget ≤ 1 |
| 6 | Synthetic 10^6 → 10^8 on a cluster | wall time against evaluator count at 10^7 |

Stage 2's `.pr` changes are the ones to review first: they decide what is stored. Stages 3–5 add two scheduling fields and no stored data.

## 12. Unlike Bazel

`bazel.build` was not reachable. The quotes are from the documentation sources in the Bazel repository at tag 9.3.3 (`site/en/…`, read from raw.githubusercontent.com).

- **Unlike Bazel, loading and analysis are spread over several machines.** Bazel evaluates Skyframe inside one server: "The Bazel system is implemented as a long-lived server process", which caches "BUILD files, dependency graphs, and other metadata from one build to the next" (`run/client-server.md`). Remote execution distributes actions: it "allows you to distribute build and test actions across multiple machines" (`remote/rbe.md`). The documentation we read describes no distributed analysis.
- **Unlike Bazel, a missing dependency can end the whole task.** In Skyframe, when a requested node is not available, "the dependent node is evaluated, and then the original node builder is invoked again" (`reference/skyframe.md`). Here that holds inside an evaluator; across evaluators the task ends and is run again later, possibly elsewhere. Results are the same. Timing and the progress display differ.
- **Unlike Bazel, memory is bounded by dropping state that the cache can give back.** Bazel's documented options trade incremental speed for memory: "You can make Bazel use less memory, at the cost of slower incremental builds", with `--discard_analysis_cache`, `--nokeep_state_after_build` and `--notrack_incremental_state`; Skyfocus keeps "only … state needed to correctly incrementally rebuild changes to" a declared working set (`advanced/performance/memory.md`). Here nothing is declared: an evicted key is a cache hit later.
- **Unlike Bazel, there is no graph of the build in one place.** After fan-out no process holds all keys, and outcomes stop at unit keys (§3.2 item 4). Tools that browse a build follow entries from unit to unit.

## 13. Risks and open questions

Risks:

| risk | note |
|---|---|
| The unit set is a compromise between read path and fan-out | It shapes stored graphlets. `Target` is the test case. One corpus-based decision, not two |
| Duplication stays high | The model's 2.0 times at 256 slots, with hubs as units, is analysis CPU spent twice. Package routing should lower it; not modelled. Fallback: key-level claims |
| Whole-input tags | One per unit key per input state, also in edit builds for every unit visited. At 10^8 keys that is 10^6–10^7 short-lived tags per edit build |
| Coverage references | A unit's entry references the entries of its cut. Hub units have cuts of 5,900. Lists are sorted B-trees and should share chunks; not measured |
| F6 cut sizes on deep graphs | §8. Independent of fan-out, but fan-out is how such graphs get built |
| Scheduler throughput | Batches keep it low. Single-key tasks at 10^8 keys would be about 10^7 tasks; the in-memory queue is behind one lock |
| Storage is the larger half | 2.96 ms against 1.37 ms per key, cold. A demonstration that scales builders alone will measure storage |
| The models | Unit costs, one graph, one language (Go). The orders of magnitude between policies are the result; the factors are not |
| Stale dependency lists | A lookup may ask for unit keys that the key no longer depends on (`rc.go:897-938`). Under fan-out these become batches for work nobody needs. Bounded by the staleness of initial entries |

Open questions for the maintainer:

1. **May the existence of an entry depend on scheduling?** Whole-input entries could be written only for the requested keys of an action (F6's rule as it stands), which under fan-out means "for keys that happened to be delegated". Content and tag key are intrinsic either way. We recommend writing them for every unit key, so that what is stored does not depend on scheduling at all, at one tag per unit key and input state.
2. **Which types are units?** One global set for never-nest, deep entries and fan-out, or a never-nest set that is larger than the deep-entry set?
3. **Where does the wait live?** A coordinator role of the builder (recommended: the scheduler stays generic), suspended tasks in the scheduler, or the client driving batches itself.
4. **Whose identity do batches carry?** The builder's execution client key exists (`bonanza_builder.jsonnet:36-50`) and makes batches of different users deduplicate against each other in flight. Is that wanted, and how are the root client's invocation keys passed on for fairness?
5. **Outcomes.** Is "outcomes stop at unit keys" acceptable for `Result` and for `bonanza_browser`?
6. **`Action.fan_out`.** Is a scheduling-only field in the action acceptable, given that it changes the action's digest and nothing else?
7. **Should one evaluator run several batches at once?** It would share one key table between them and remove most re-runs, at the price of a worker protocol with more than one task per thread.
