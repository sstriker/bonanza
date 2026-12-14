# Fan-out prototype, stages 0-3 (2026-12-12)

Branch `sstriker/20261211-proto-fanout` on the fork `sstriker/bonanza`, based on `sstriker/20261211-proto-frontier` (`d467bc6f`). Design: `fanout-design.md` (§3.2, §4, §4.5, §10, §11), `f6-design.md` §4.4, `frontier-set-recommendation.md`, `perf-int.md` (branch `claude/refgraph-tools`).

| commit | stage |
|---|---|
| `daa3029` | 0: key counts and heap per key, exported as metrics |
| `78579f5` | 1: bound one builder |
| `2696337` | 2: units, whole-input entries, waiting keys, outcomes, lease coverage for deep hits |
| `ee42724` | 3: coordinator, tasks that never wait, collapsed mode, `BONANZA_PROTO_FANOUT` |
| `dde1c93` | test fix: the depth-first admission bound no longer depends on timing |

This is the first version of this document. The current version, with the follow-up and the later removal of whole-input entries and cut summaries, is `docs/proto-fanout.md` on `sstriker/20261211-proto-fanout`.

Checks: `bazel test //...` (Bazel 9.3.3, `--distdir` with the hash-verified archives of `claude/refgraph-tools`) passes 57 of 57 targets at the head. For each stage, the full suite was run on that stage's tree and passed. For stages 2 and 3, the evaluation package changed once more after that run: a fallback for delegated keys without variable dependencies, and a timing-dependent comparison in a test. Only `//pkg/model/evaluation:evaluation_test` was run again before those commits. `//pkg/model/evaluation:evaluation_test` also passes 10 runs in a row, and 3 runs under the race detector with no race reported. `bazel run @com_github_buildbarn_bb_storage//tools:reformat` leaves no diff; it also generated the `.pb.go` changes of stages 2 and 3.

**What was not run.** No demo cluster and no bb-storage build. The demo cluster runs one builder. A coordinator can only reach other builders with a batch runner that submits evaluation actions to the builder platform, and that runner does not exist yet (§5). The setup that `readcost/profile_noop.sh` assumes (bb-storage checkout, mitmproxy distdir proxy, FUSE worker mount) was not available either. Identity was therefore tested with an in-process multi-evaluator harness. Numbers from that harness are marked **(harness)**. The bb-storage checks (bytes per key at the peak, collapsed CPU-seconds) are **not measured**.

## 1. Results against the checks

| stage | check (fanout-design.md §11 or the task) | result |
|---|---|---|
| 0 | bytes per key at the peak | metrics exported, so they can be read on a cluster. Bytes retained per key after a build, measured in the harness before stage 1 (20,011 keys): 831 cold and 1,926 warm, as committed, or 756 and 1,880-1,883 with the test's own data excluded (stage-0 code with the corrected test of stage 1, two runs) **(harness)** |
| 1 | live key state per key drops; target about 250 B on bb-storage | 460 B cold and 452 B warm at the stage-1 commit; 521 and 484 at the head, where stage 2 adds 32 B per key **(harness)**. Target not reached; breakdown in §3 |
| 1 | (extra) peak of blocked keys, 1,000 keys with 10 private dependencies each | first in, first out 898-1,002; depth first 28-41 **(harness)** |
| 2 | resolves to re-validate a finished unit | 1 (test `OneResolvePerFinishedUnit`) |
| 2 | extra tag writes on a cold build | + number of unit keys: 3 for 3 units (test `OneTagPerUnit`) |
| 2 | leases: a deep hit keeps alive what it skips | after a no-op build and the removal of every object not reachable from a tag it resolved or updated, an edit rebuilds only the 3 changed keys. With coverage disabled, the 2 clean keys are recomputed as well (negative control, run by hand, not committed) |
| 3 | identity with `force` and 2 or more evaluators: mismatches | **0** mismatches and 0 missing keys, with 2 and with 4 tasks at a time, and with escalation keeping half the units (key → value fingerprint → LookupResult reference, 110 keys) **(harness)** |
| 3 | collapsed mode, generous budget, against a single builder | evaluations that yield a value, tag resolves and tag writes are equal: ratio **1.00** (e.g. 290 / 290 resolves) **(harness)**. CPU-seconds on bb-storage: not measured |
| 3 | duplication factor under `force` | **1.00-1.01** for evaluations that yield a value (109-110 / 109). Counting calls that returned "missing dependency" too: 2.5 (513-519 / 202) **(harness)** |
| 3 | task runs per 1,000 keys under `force` | **788-822** (93-97 runs for 50 units; key count 118) **(harness)**. Design model for single-key tasks: 380-670 |
| 3 | (extra) escalation that keeps half the units | duplication 1.60 for evaluations that yield a value **(harness)**. See §5 |
| 3 | (extra) tags stored under `force` against a single builder | 297 against 333 **(harness)**: the 36 missing are the tiered deep entries and cut lists of 18 units. Cause in §5, item 1 |

Harness (`recursive_computer_fanout_identity_test.go`): an in-memory object and tag store shared by every RecursiveComputer. 8 overridden keys, 30 units of a "low" tier, 60 keys that are not units, 20 units of a "high" tier whose deep entries stop at "low", and a root. Single builder: one RecursiveComputer. Fan-out: a `FanOutCoordinator` over the root's RecursiveComputer, with `InProcessFanOutBatchRunner` running each task in a new RecursiveComputer. What each RecursiveComputer stored is read with `GetStoredResults()`. The graph is small and the unit costs are artificial. Like the design's models, it gives direction, not predictions.

## 2. Stage 0: instrumentation (`daa3029`)

Built:

- `RecursiveComputer.GetStatistics()`: key states, blocked (with exact peak), queued, evaluating, evaluated/uploading, completed and (from stage 2) waiting keys.
- The executor samples these values and the heap occupied by objects once per second during an action. It reads the heap from `runtime/metrics`, which does not stop the world.
- Metrics: `bonanza_evaluation_keys_created_total{type}`, `bonanza_evaluation_key_states{state}`, `bonanza_evaluation_heap_objects_bytes`, `bonanza_evaluation_action_peak{value}` (blocked_keys, key_states, heap_objects_bytes above the start of the action, key_states_at_peak_heap, heap_bytes_per_key), histogram `bonanza_evaluation_action_peak_heap_bytes_per_key`.
- `TestRecursiveComputerKeyStateMemory`: heap retained per key by a RecursiveComputer after evaluating and uploading 20,000 frontier keys (cold), and after obtaining all of them from the cache (warm).

Enable: always on.

Caveat: heap per key from the sampler includes pools and garbage. It is the design's "bytes per computed key", not live key state. Live key state is what the test measures.

## 3. Stage 1: bound one builder (`78579f5`)

Built:

- **Depth-first admission.** Queues are last in, first out. `BONANZA_PROTO_BOUND=0` restores first in, first out. All tests pass in both orders.
- **Stubs after upload.** Fields needed only while a key is evaluated or uploaded move to `keyStateEvaluation`, which is dropped once the upload is done. The completed list becomes a counter. `KeyState` goes from 288 to 128 bytes.
- **Interned key type names**, indexed by the marshaled type, so no string is allocated per key.
- **Key messages:** stored as a copy of their marshaled bytes and outgoing references, and parsed on demand. Before, a key from a cache entry was a view that kept the whole decoded entry alive after the parsed object pool evicted it.

Deviation: the task says "re-fetched instead of retained". They are not re-fetched from storage. No stored object holds a key at a location that is cheaper to refer to than the key itself: a decodable reference plus an index is 72-80 B, against about 50-100 B for a key. The retention problem is solved by the copy.

Where the remaining bytes go (warm, profile at the stage-1 commit): KeyState 128, its map entry about 76, key message about 96 (copy and slice), value state after upload 160 (192 from stage 2, which adds the lease references), hoisted list about 24. Reaching about 250 B needs the design's stub: drop the value state of unit keys to their 40 B `DependenciesHashRecord` reference, and look them up again through their whole-input entry when a parent asks. That is one resolve per re-read, so it needs a cache (F3) and was not built.

Not done: dropping `ks.object` under pressure (design stage 1, not in the task's list), a memory budget.

## 4. Stage 2: what must change before fan-out (`2696337`)

Built:

- **Unit types** = G plus `TargetCompletion` (new tier `completion`, whole-input entry only). Never nested or settled through (all three places, from the frontier prototype). The never-nested hash in `ActionTagKeyData` changes accordingly.
- **Whole-input entry for every unit key** (`Frontier.WithWholeInputEntries()`), written whoever evaluates the key, as decided for this prototype. It reuses the deep-entry machinery with the empty stop set: the cut is all overridden keys. `BONANZA_PROTO_FRONTIER=nowholeinput` turns it off.
- **Outcomes stop at unit keys** (with whole-input entries on): requested keys and their hoisted closure up to and including units, except below units that failed, because errors are not stored.
- **Waiting value state.** A `FanOutRouter` decides which units are delegated. A delegated unit is looked up only through its whole-input entry (or, for keys without variable dependencies, the value in its initial entry). On a miss it waits and is not queued. **Cycle-detector fix:** blocked keys that wait only on waiting keys are not a cycle. The computer is then stalled, and `WaitForEvaluation` returns `ErrStalled`. `ResumeWaitingKey` (lookup again; evaluate locally on a miss) and `FailWaitingKey` are the ways out.
- **Lease coverage for deep hits** (f6-design §4.4): new field `LookupResult.HitDeep.covered_lookup_results`, a sorted B-tree of references. For each key strictly between K and its cut it holds either:
  - the lookup results that a lookup of that key needs: the initial entry, any missing-dependency entries on the graphlet chain, and the graphlet; or
  - if the key has a deep entry whose stop set contains this one, that entry and its cut list, after which the walk continues from that entry's cut.

  K's own lookup results and finer entries are referenced too, so entries are now written fine to coarse. Value states record the references of their lookup chain. Writing a deep entry waits until the keys between K and its cut are uploaded; this is free of deadlock because keys are uploaded in evaluation order and dependencies are evaluated first. Metric: `bonanza_evaluation_frontier_deep_entry_covered_lookup_results`.

Enable: on by default with the frontier. `BONANZA_PROTO_FRONTIER=0` turns all of it off, `=nodeep` keeps only never-nest, `=nowholeinput` keeps the deep entries of G without whole-input entries or the outcome change.

Costs, not measured on bb-storage:

- One tag per unit key per input state, and one extra resolve per visited unit in edit builds, where the whole-input entry misses.
- The lease references: 32 B per key for the slice header, plus about 72 B per reference with deep entries on (usually one: the initial entry).
- The size of the covered lists for the requested key on a large graph. The walk stops at units that have whole-input entries, so the list is bounded by the keys between the root and the nearest units, not by the graph.

Missing: deep entry objects are not functions of content. They refer to initial entries, which are merged over time. Their tag keys and the hits they return are functions of content.

## 5. Stage 3: fan-out mechanism (`ee42724`)

Built:

- `Action.fan_out` (`FanOut`: `failed_keys` with the other task's `Result.Failure`, `local_keys` to break cycles). `ActionTagKeyData` is built by `NewActionTagKeyData()`, which only reads the chunking parameters. `TestFanOutNotInTagKey` checks that `fan_out` does not change it.
- `Result.needed_keys` (key, route hash = first 8 bytes of the key reference's hash).
- `FanOutCoordinator`: the builder that received the client's action. It keeps a table of units in flight. When its own RecursiveComputer stalls, it creates a single-key task per waiting unit, and resumes or fails the unit when the task ends. A task that needs units waits in the table until they are done and then runs again; its earlier work is in the cache. Cycles between tasks are run locally in one task. Concurrency is bounded by a slot count.
- `InProcessFanOutBatchRunner`: one new RecursiveComputer per task run, with tags flushed after each run so that others can resolve them. A builder that receives an action with `fan_out` runs it as a task (`runFanOutBatch`) and returns `needed_keys`, so a remote coordinator could drive it.
- `EscalatingFanOutRouter`: starts collapsed (nothing delegated). It escalates once, never back, when either the object heap reaches `BONANZA_PROTO_FANOUT_HEAP_BUDGET`, or the build has run for `BONANZA_PROTO_FANOUT_ESCALATE_AFTER` while more keys are queued than are being evaluated. After that, units whose lookups have not started are delegated, except one share in `BONANZA_PROTO_FANOUT_EVALUATORS` (default 2), selected by route hash, which the coordinator keeps. Metrics: `bonanza_evaluation_fanout_task_runs_total{outcome}`, `bonanza_evaluation_fanout_escalations_total{reason}`.

How to enable, in the builder's environment:

| `BONANZA_PROTO_FANOUT` | behaviour |
|---|---|
| unset or anything else | off: evaluation as before; `fan_out` in an action is ignored |
| `collapsed` | coordinator in-process; escalation enabled by the two variables above (neither set: never escalates) |
| `force` | every unit is delegated to in-process tasks from the start (testing) |

What is missing:

1. **Tiered deep entries through a delegated unit (affects "what is stored").** Take a key whose cut for a tiered stop set passes through a unit that it obtained from that unit's whole-input entry. The key cannot compute that cut, because the keys below the unit were never visited, so it does not write that tiered entry or its cut list. This accounts for the 36 of 333 tags missing under `force`. The same happens without fan-out, in a single builder: whenever a unit hits its whole-input entry while its parent misses (e.g. a new requested target over unchanged inputs). Graphlets, values and whole-input entries are identical; these tiered entries and cut lists are not. Options are in §6, question 1.
2. **No remote runner.** Tasks run in the coordinator's process, which demonstrates the protocol and identity, not speed-up or memory relief. Submitting them needs a runner that:
   - uploads the action (overrides reference, requested keys, chunking parameters, `fan_out`);
   - executes it on the builder platform through the builder's execution client (`bonanza_builder.jsonnet` has one, but not the builder platform's public key);
   - reads `needed_keys` and failures.

   The task side of the executor is in place.
3. Not done from stage 3: merged progress of tasks, the root client's invocation keys for tasks, retries of tasks lost to infrastructure, batches by bucket (stage 4), keeping a task's state between runs.
4. Escalation that keeps a share inline duplicated 1.60 times in the harness, against 1.00 for `force`. The coordinator and the tasks evaluate the keys under the units the coordinator kept and the units it delegated. This is the burst that §4.5 asks stage 3 to measure.

## 6. Questions for the maintainer

1. **Tiered entries through whole-input hits** (§5, item 1). Options:
   - accept that a few tiered entries depend on scheduling;
   - have the parent read the child's cut list and look up its cut keys (more lookups);
   - store a unit's finer cut lists inside its whole-input entry, so the walk can continue without them.

   Which?
2. **Lease references** cost a slice per key (32 B) and one reference per lookup chain. Is that acceptable? The alternative is F6 §4.7: put cut lists into `Initial`, and cover only frontier entries.
3. **Key messages**: compact copies instead of re-fetching (§3). Acceptable?
4. **`Action.fan_out`** changes the action digest and nothing else (design question 6). The prototype assumes this is acceptable.
5. **Outcomes stop at unit keys**, except below failed units. `bonanza_browser` was not checked.
6. **Depth-first admission by default?** It changes no stored data. It is on, with `BONANZA_PROTO_BOUND=0` to turn it off.
7. Where should tasks run: a builder platform queue reached with the builder's own client key, or a separate one? And whose invocation keys should tasks carry (design questions 3 and 4)?
