# Query fan-out: port, query units and step 9 (2026-12-15)

Measurement-only document on `sstriker/20261215-query-fanout-measure`. Claims are marked **C** (measured here, with the log or test named) or **E** (estimated or inferred).

## 1. Branches

| branch | base | content |
|---|---|---|
| `sstriker/20261215-query-fanout` | main `34b0c6cd` + #92 (`5e19062f..1f49d864`, rebased) + the four query-tables commits | fan-out, without first-value-wins (FVW) |
| `sstriker/20261215-query-fanout-measure` | the branch above | + the in-process step 9 harness |
| `sstriker/20261215-query-fanout-nopr92` | fvw-8 (`8dd33b02`) + the four query-tables commits | fan-out on FVW, with frontier (a) on main's gatherer |
| `sstriker/20261215-query-fanout-measure-nopr92` | the branch above | + the step 9 harness |

Commits of `sstriker/20261215-query-fanout`, refactoring first:

| commit | what |
|---|---|
| `669899ad`..`53ce8e75` | #92, rebased onto `34b0c6cd` (authors kept) |
| `44307271`..`c1209477` | query-tables |
| `60a56db1` | GetProgress reads its counters under the lock (race fix) |
| `1d90528a` | frontier (a): never nest or settle through keys of the global set, in #92's three places |
| `05c75b32` | deep entries for the tiers of the frontier (D1–D6) |
| `320aa254` | key counts and heap per key (stage 0) |
| `f5b28ff9` | depth-first admission, interned key type names (stage 1) |
| `ed7a2a39` | units wait for other builders; stall handling; outcomes stop at units (stage 2) |
| `76d38836` | coordinator, batches, in-process runner, identity and P-tests (stage 3) |
| `80e7264b` | executor creates RecursiveComputers through a function (refactoring) |
| `647cd0de` | builders fan out actions; remote batch runner; `fan_out`, `needed_keys` |
| `0ff10c69` | `PackageDependencies` is a unit of the loading tier |

Conflict while rebasing #92: `pkg/model/analysis/computer.json`, `ModuleWithLocalOverride`. Main changed its dependency to `ModulesWithLocalOverrides`, #92 removed `isLookup`. Resolved by keeping main's dependency without `isLookup`.

**Field numbers.** `Action.fan_out = 5`, `Result.needed_keys = 5` (both branches). `ActionTagKeyData.never_nested_key_types_hash = 5` (#92 uses 4). Cache schema: scopes `DEEP = 3`, `DEEP_CUT = 4`; `LookupTagKeyData.SubsequentLookup.stop_set_hash = 3`; `LookupResult.deep_cut_keys = 5`, `hit_deep = 6`. pquerna's `Action.omit_outcomes = 4` and `Result.requested_value = 3` collide with `keep_going` and FVW's `cache_conflicts`, not with fan-out.

## 2. Fan-out and first-value-wins

On the FVW branch (`-nopr92`), fan-out relies on FVW in these places:

1. **Tasks and the coordinator wait for settled keys**, not evaluated ones. A task reports a unit as done only once its tags are written and the cache confirmed it kept them. If two tasks evaluate the same unit, the one whose result tag loses invalidates the unit and its consumers, adopts the kept value, and only then reports done. All builders converge on the kept value.
2. **Deep entries are written only once their key is settled.** Deep entries are mutable tags that lead to a graphlet. Written with the key's other tags, an entry of a builder whose graphlet then lost led other builders to the losing value. They took that value as stored, so they never adopted the kept one. `TestFanOutConvergesOnKeptValues` found this: two concurrent force builds with units whose values differ per evaluation disagreed on 200 to 600 stored results per run. With entries deferred to settlement: 0 disagreements in 40 runs (C). This fix is in the deep-entries commit of `-nopr92`. It also applies without fan-out, between two builders.
3. **Waiting keys consume nothing.** A resumed key is looked up from scratch, so it adopts kept values like any other.

**Without FVW** (`sstriker/20261215-query-fanout`), tags are mutable, and the last writer wins. Builders evaluating a unit at the same time each store their own value. The scenario of `TestFanOutConvergesOnKeptValues`, run ad hoc without FVW, gave 2 to 230 disagreeing stored results among 111 keys over 10 runs (C, scratch test not committed). The root values happened to agree in all 10 runs. Only nondeterministic evaluation functions cause this. With deterministic values, step 9 below shows identical stored tags. The gate's "stored tags identical between off, collapsed and force" is the check for this, and it holds on the #92 branch for deterministic functions.

## 3. Query on fan-out

- `PackageDependencies` (the per-package table that `deps` and `rdeps` walk) is a unit of the loading tier (query-design §5.1). It has the loading tier's deep entries and is delegated like `Package`.
- **`QueryExpansion` is not a unit.** Running it as a unit was considered for this step. query-design §5.1 and QD8 say it is not: it merges the values of units, and is evaluated by whichever builder needs it. The design is followed. `QueryResult` is in the top tier and evaluated by the coordinator (D3).
- `QueryTargets` chunks: see §4.3.

## 4. Step 9

### 4.1 Method

No workspace generator exists yet (that is step 7, another session's area), so step 9 runs in-process on key graphs. The graph generator (`sstriker/20261213-graph-generator` at `16e16e8`, template `bbs`) writes a key graph. `tools/fanout_step9/graph_to_bin.py` gives every key the tier that its type has in `pkg/model/analysis/frontier.go`. `TestStep9FanOut` evaluates it with test keys of one type per tier and the tiers and stop sets of the real frontier (completion merged into execution, same stop sets). It runs three modes: off (one RecursiveComputer), collapsed (coordinator never escalates) and force (every unit delegated), sharing nothing but the graph. Force runs a coordinator and 2 concurrent task RecursiveComputers (3 builders, 2 evaluators) with batches of up to 64 units, all in one process. Values are a deterministic hash of the key and its dependencies' values.

Sizes: the `bbs` template is 201,214 keys at one stratum, the smallest it allows, so "10^5" is s = 1 (2.0×10^5 keys) and 10^6 is s = 6 (1,019,359 keys, 3.9 M edges).

### 4.2 Results on the #92 branch

| | off, 2×10^5 | collapsed, 2×10^5 | force, 2×10^5 | off, 10^6 | force, 10^6 |
|---|---|---|---|---|---|
| completes | yes | yes | yes | yes | yes |
| wall (s) | 27.4 | 28.5 | 216 | 145 | 1,089 |
| evaluations yielding a value | 201,213 | 201,213 | 214,581 | 1,019,358 | 1,028,821 |
| **duplication** | 1 | 1 | **1.066** | 1 | **1.009** |
| mismatches against off | – | 0 | 0 | – | 0 |
| stored tags (missing / extra / different) | 512,487 | 512,487 (0/0/0) | 512,487 (0/0/0) | 2,530,140 | 2,530,140 (0/0/0) |
| tag resolves | 431,271 | 431,271 | 27.3 M | 2.16 M | 137 M |
| tag writes | 512,487 | 512,487 | 528,846 | 2,530,140 | 2,542,435 |
| units / task runs / unit runs | – | 0 | 28,839 / 2,426 / 153,106 | – | 122,334 / 11,014 / 703,543 |
| key states of tasks | – | – | 15.0 M (75× keys) | – | 74.1 M (73× keys) |
| key states held by the coordinator | 201,215 | 201,215 | 3 | 1,019,360 | 3 |
| deep entries uncovered / largest height | 0 / 68 | 0 / 68 | 0 / 68 | 0 / 68 | 0 / 68 |
| process peak heap above start (GB) | 1.15 | 1.23 | 2.11 | 5.97 | 9.46 |
| no-op afterwards: resolves (found), evaluations | 3 (1), 0 | | | 3 (1), 0 | |

C: `TestStep9FanOut` logs, s1 and s6 runs of the measure branch at `ac54c214` (same code as its head but for a test-only change) (the collapsed column from the run before the coordinator's last change, which does not affect collapsed mode).

**Gate (query-design §9 step 9) at 10^6 under force:** completes ✔; 0 mismatches ✔; duplication 1.009 in the first run, 1.004–1.034 in three more ≤ 1.05 ✔; stored tags identical between off, collapsed and force ✔ (see the three runs below). At 2×10^5 duplication was 1.066, over the bound. Duplication depends on which tasks run concurrently (E), and the gate is stated for 10^6.

**Three runs at 10^6** (off, collapsed and force in each, same binary, nothing else running):

| run | off wall (s) | collapsed wall (s) | force wall (s) | force duplication | mismatches | stored tags, all modes | task runs | key states of tasks | resolves, force |
|---|---|---|---|---|---|---|---|---|---|
| 1 | 131 | 138 | 1,335 | 1.004 | 0 | 2,530,140, identical | 12,816 | 89.7 M | 165 M |
| 2 | 141 | 136 | 1,136 | 1.034 | 0 | 2,530,140, identical | 11,286 | 75.9 M | 141 M |
| 3 | 150 | 159 | 1,190 | 1.017 | 0 | 2,530,140, identical | 11,156 | 76.2 M | 141 M |
| median | 141 | 138 | 1,190 | 1.017 | 0 | | | | |

C: `step9_pr92_s6_run{1,2,3}`. Every run: coordinator 3 key states, 0 uncovered entries, largest height 68, peak heap above start 9.4–9.8 GB. **The gate holds in all three runs**, collapsed included. Duplication varies with scheduling (1.004 to 1.034).

### 4.3 §5.4: `QueryTargets` chunks

At 10^6 under force, the coordinator held 3 key states out of 74 M created by the build (4×10^-8, threshold 25%). Its heap cannot be separated from the tasks' in one process. Holding 3 key states, it is far under 2 GiB (E, at about 0.9 KB per key from stage 0). Neither condition holds, so variant B is not built.

The workload is a build graph, not S1/S2. The root is `BuildResult`, so the coordinator evaluates no `QueryExpansion` or `QueryTargets`, which is exactly the case §5.3 worries about. The decision therefore rests on a proxy. It needs S1/S2 on the workspace generator of step 7 before it is final.

### 4.4 What step 9 found and fixed

- **Coordinator, cycle check quadratic.** On every "needs these units" result, the coordinator walked all tasks transitively waiting on each unit. At 2×10^5 keys it spent its time there, single-threaded, and tasks stood idle (C: goroutine dumps). Now cycles are searched for only when nothing runs and nothing is ready. One depth-first search then removes all back edges.
- **Coordinator, memory.** Every unit of a batch waited on every unit the batch needed: 64 × hundreds of edges per result. The process was killed at 5.4 GB at 2×10^5 keys (C: heap profile, 1.2 GB in coordinator edges). A batch now waits as a group, so edges are the sum. Batches of 64 in `TestFanOutIdentity` now take 19–30 task runs instead of 38–53 (C).
- **Deep entries under FVW** (§2 item 2).

Both coordinator fixes are folded into the coordinator commit of both branches.

### 4.5 Cost under force

Tasks re-run from scratch whenever they need units. Each run creates its key states again and looks everything below up again: 73–75× the keys in key states and 63–64× the resolves of a single builder, for 7.5× the wall time of off at 10^6 (C). The coordinator is no longer the bottleneck. This is the price of tasks that never wait, and the main open cost of fan-out (E: a task could keep its RecursiveComputer across runs, or wait for units briefly).

### 4.6 Build gate

The §9 build gate is a cluster gate on `//cmd/bb_storage` (§5). In-process, off mode at the branch head against the commit before fan-out (`f13d6c84`; `f5b28ff9` after a later test-only change), on the 2×10^5 graph, three runs each:

| | `f13d6c84` | head |
|---|---|---|
| tag resolves | 431,271 ×3 | 431,271 ×3 |
| tag writes | 512,487 ×3 | 512,487 ×3 |
| no-op: resolves (found), evaluations | 3 (1), 0 | 3 (1), 0 |
| wall, median | 25.9 s | 26.2 s |

C: `TestStep9OffControl`. Keys, resolves and tag writes: 0% difference. No-op at 1 resolve found. Evaluation calls (including calls returning missing dependencies) vary with timing on both sides. **Hot paths:** the gatherer gains one field read per dependency, and frontier keys a deep lookup. Fan-out without a router adds one nil check per delegation decision. Measured by the control above, not by a profile.

### 4.7 FVW branch (`-nopr92`), labeled as without #92

At 2×10^5 keys (one run, with both coordinator fixes):

| | off | collapsed (earlier run) | force |
|---|---|---|---|
| wall (s) | 33.8 | 33.3 | 456 (a Bazel test run in parallel) |
| tag resolves | 431,271 | 431,271 | 29.8 M |
| stored tags | 544,443 | 544,443, identical | 544,443, identical (0/0/0) |
| mismatches | – | 0 | 0 |
| duplication | 1 | 1 | 1.051 |
| key states of tasks / coordinator | – | – | 16.4 M / 3 |
| deep entries uncovered / largest height | 0 / 68 | 0 / 68 | 0 / 68 |

C: `TestStep9FanOut` on `sstriker/20261215-query-fanout-measure-nopr92`. FVW stores 31,956 more tags than the #92 branch on the same graph (544,443 against 512,487). The #92 branch's gatherer nests by height and size, so the graphlets and lookup chains differ (E). 10^6 was not run on this branch.

## 5. Not covered

- **bb-storage query gate (Q1–Q4, QU) and the cluster build gate.** Not run. The demo cluster's fetcher would need bb-storage's external repositories over the network. `github.com` answers 403 through this environment's proxy (git works). No environment change was requested.
- **Workspace generator and S1/S2** (step 7, another session's area); §5.4 decided on a proxy (§4.3).
- **10^6 on `-nopr92`**.
- **Stubs and compact key messages** (stage 1): left out, as wip also carries FVW.
- **Demo deployment with several builders** and stored-results dumps on a cluster: the code is ported, but not run.
- **`TestDeepEntriesAdoptKeptValues` and `TestFanOutConvergesOnKeptValues`** exist on `-nopr92` only (they need FVW).
