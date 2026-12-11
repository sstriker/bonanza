# Performance integration tree on sstriker/bonanza (2026-12-11)

Branches on the fork `sstriker/bonanza` (origin), none on `bonanzabuild/bonanza`, no PRs. Every commit of mine is authored and committed by Sander Striker with the two trailers; PR commits are merged at their heads, unchanged. No MODULE.bazel `# LOCAL SANDBOX EDIT` lines, no generated mocks. Built and tested only with `/root/.local/bin/bazel --distdir=…/scratchpad/distdir`.

Workload for every benchmark: bb-storage `//cmd/bb_storage` on a fresh demo cluster (4 cores, one storage replica, four shards), one run per variant, nothing else running.

## 1. Branches

| branch | head | what it contains |
|---|---|---|
| `sstriker/20261211-perf-base` | `c43992be` | upstream main `f026edf7` + merges of #92 `c6639cec` (`fe4a2665`), #77 `47d11c8a` (`496edec9`), #95 `691f9e62` (`6554a6e6`), #87 `4566d146` (`180423b8`), #86 `7963c0cf` (`a3b63ffc`); then my fix-ups: `58805371` drop the four `isLookup` entries #87 adds (#92 removes the field), `4d51f158` + `6999f7bf` demo worker as execution platform (re-authored from 6d21a99a, 180c648d), `fbe98218` single storage replica (re-authored from 66ceb2a1), `c43992be` adapt main's `TestStoreLeaseRenewal` to #95's `getLeaseRenewalCutoff` (main's test and #95 conflicted semantically; it did not compile). The only textual conflict (#92 vs main in the gatherer) is resolved by taking #92's version. |
| `sstriker/20261211-proto-f1` | `2f7baa2f` | base + F1 (index of graphlet hits in the initial lookup result), ported from f1b1ab36; the harness statistic is replaced by `bonanza_evaluation_graphlet_hit_index_lookups_total{outcome}` |
| `sstriker/20261211-proto-c3` | `d0809691` | base + C3, ported from c6c00e78 unchanged. Selectable with `BONANZA_PROTO_C3`; unset = verification as today |
| `sstriker/20261211-proto-f3` | `408666ea` | base + F3 (builder tag cache, dirty-set renewal), ported from 3ea80a68. New: the demo only configures `tagResolutionCache` when started with `BONANZA_PROTO_F3=1` (`demo.sh` defaults it to 0) |
| `sstriker/20261211-proto-c4` | `3b316338` | base + C4 (tag streams), ported from 8584aa9f. #77's current head 47d11c8a has the same tree as 1c561a20, the revision C4 was written against (#77 was only re-authored), so the stream design it copies is unchanged; sharing #77's stream code is still open (read-prototypes.md §C4) |
| `sstriker/20261211-proto-actioncache` | `50492323` | base + 7693f066 (action cache keyed by what is sent to the worker), cherry-picked cleanly |
| `sstriker/20261211-proto-frontier` | `d467bc6f` | base + `e62379fd` (a) never nest / settle through G + `d467bc6f` (b) deep entries; §2 |
| `sstriker/20261211_perf_int` | `bc06c45c` | base + merges of f1 (`6aff7d40`), c3 (`76118708`), f3 (`0bf8b0ef`), c4 (`4fe59489`), actioncache (`da609e09`), frontier (`2ff1527a`) + `bc06c45c` regenerated `.pb.go` |

Integration conflicts and how they were resolved:

- F1 × F3 (`lookingUpValueState`, cache test storage): keep both; identical to the earlier combined tree 8378de53 apart from the harness lines.
- C3 × F3 × C4 (builder main, tag API, resolver/updater servers): those files are unchanged between p92's base and this base, so they were taken from 8378de53, which already had the three adaptations (`NewStreamingResolver` takes C3's `verifySignatures`, streamed `UpdateTags` honours C3's mode, F3's cache wraps the streaming resolver).
- F3 × frontier (`initialValueState.evaluate`): deep entries first, then F3's `evaluateInitialLookup(…, bypassTagCache=false)`.

## 2. The frontier prototype

### (a) `e62379fd`: G is never nested or settled through

- G is a global constant, `pkg/model/analysis/frontier.go` (`frontierTiers`): source tier (SourceTree and the 19 former `isLookup` extractors), repo (`ModuleExtensionRepos`, `PackagesAtAndBelow`, `FilesInPackage`), loading (`Package`, `CompiledBzlFile`), analysis (`ConfiguredTarget`, `TargetProvider`, `ResolvedToolchains`), execution (`TargetActionResult`, `FilesRoot`). A test checks every name against the analysis registry.
- The evaluation executor gets it from the computer factory (`FrontierProvider`), so no constructor changed. `ActionTagKeyData.never_nested_key_types_hash` (field 5) holds the SHA-256 of the sorted type names; empty without a frontier, so tag keys are then identical to the base's.
- All three places of fanout-design.md §3.2: `hoistDependency` never queues a frontier key for nesting; `computeSettledDependencies` treats a frontier key that orders after the key like an overridden key (returns nil: the key cannot be settled); `nestDependency` hoists instead of nesting a frontier key (defensive; unreachable after the second rule).
- Tests: `FrontierKeyNeverNested`, `FrontierKeyNeverSettledThrough` (each first checks that without the frontier the key is nested), `TestFrontierKeyTypes`.

### (b) `d467bc6f`: deep entries

- Tag key of a deep entry: `LookupTagKeyData{action tag key, evaluation key, subsequent_lookup{scope DEEP, stop_set_hash, dependencies_hash = hash of the cut keys' DependenciesHashRecord references}}`. `stop_set_hash` is the SHA-256 of the stop set's key types; stop sets are not in `ActionTagKeyData`. The value is `LookupResult.hit_deep{graphlet_lookup_result_reference}`: a DecodableReference (outgoing reference) to the key's ordinary graphlet lookup result.
- Stop sets as in frontier-set.md §1: repo → source; loading → source + repo; analysis → source + repo + loading; execution → all tiers. Requested key, coarse to fine: overridden keys only (the whole-build entry), source, source + repo, source + repo + loading, all tiers. Deviation: the source tier has no deep entries of its own, because SourceTree narrowing is still looked up (§4.6 not built), which would make them cost as much as the graphlet lookup they replace.
- The keys of a cut are stored as advice under a second tag (scope `DEEP_CUT`, `LookupResult.deep_cut_keys`), not in `LookupResult.Initial` as F6 §4.7 proposes; the whole-build entry needs no list (cut = all overridden keys). This keeps the Initial merge logic untouched, at one extra resolve per deep lookup.
- Lookup (`deepLookingUpValueState`): for each stop set, resolve the cut list, evaluate its keys (which may hit their own deep entries), hash, resolve the deep tag. Hit: the value comes from the referenced graphlet, the cut becomes the key's hoisted dependencies, nothing between is visited. Miss: next stop set, finally today's initial/graphlet/value lookups. Cycles from stale lists go through the existing cycle breaker (`disableCacheLookup`).
- Write (`uploadDeepEntries`, after each upload): the cut is computed by walking hoisted dependencies of evaluated keys, stopping at overridden keys and stop-set tiers. That is valid because frontier keys are never nested (commit a): every path from the key into its cut passes through hoisted dependencies. Cuts of frontier keys are memoised for their parents. Entries are written for every stop set except the one that hit and finer ones; the cut list only when it differs from the one read.
- Tests (`TestRecursiveComputerCacheDeepEntries`): identical inputs resolve exactly one tag; an override change that leaves a low-tier value unchanged hits the requested key's finer entry without evaluating the keys between; a frontier key in the middle hits its own entry when its parent is recomputed; returning to earlier inputs hits the earlier whole-build entry; a real change recomputes exactly the affected keys.
- Metrics: `bonanza_evaluation_frontier_deep_lookups_total{key,stop_set,outcome}`, `bonanza_evaluation_frontier_deep_entries_written_total{key,stop_set,written}`.

**What is missing from (b)** (all of it known and deliberate for the prototype):

1. **Coverage references (F6 §4.4).** A deep entry's lease covers only the key's graphlet, not the lookup results and initial entries of the keys it skips. On a long-lived cluster those can expire while deep hits keep succeeding, so a later edit recomputes clean keys. Not visible in a 20-minute benchmark. F6 calls this "not an option"; it is the first thing to add.
2. **Narrowing evaluated locally (F6 §4.6).** About 28k resolves per warm build are SourceTree narrowings (14k keys × 2). This is why the measured edit is 40k resolves, not G's 12k.
3. **Cut lists in `LookupResult.Initial`** instead of a separate DEEP_CUT tag (one resolve per deep lookup).
4. **Outcomes (F6 §4.8).** Outcomes list the keys visited; keys below a deep hit are absent and are not marked. `bonanza_browser` was not checked.
5. **Whole-input entries for unit keys (frontier-set.md §3) and `TargetCompletion` / hub types in the never-nest list** (free per §3, not added).
6. With F3 enabled, a cut list served stale from the builder's tag cache can only cause a miss; it is not confirmed against storage the way F3 confirms initial entries.

## 3. Tests per branch

`bazel test //...` (57 test targets; 58 where F3 adds `//pkg/storage/tag/caching`), and `bazel run @com_github_buildbarn_bb_storage//tools:reformat` followed by `git status` with no diff, on every branch. Where reformat changed files (generated `.pb.go`, one gofmt fix) the change was folded into that branch's prototype commit before pushing; on the integration tree it is the separate commit `bc06c45c`.

| branch | head | tests |
|---|---|---|
| perf-base | c43992be | 57/57 pass (after the `TestStoreLeaseRenewal` fix-up; before it, `//pkg/storage/tag/local:local_test` failed to build) |
| proto-f1 | 2f7baa2f | 57/57 |
| proto-c3 | d0809691 | 57/57 |
| proto-f3 | 408666ea | 58/58 |
| proto-c4 | 3b316338 | 57/57 |
| proto-actioncache | 50492323 | 57/57 |
| proto-frontier | e62379fd (a) and d467bc6f (b) | 57/57 each |
| 20261211_perf_int | bc06c45c | 58/58 |

## 4. How to enable each prototype

All switches are environment variables of the demo processes (start the demo, or `run_cluster.sh`, with them set) or builder configuration.

| prototype | default on the integration tree | enable / disable |
|---|---|---|
| F1 graphlet-hit index | on (cache schema only; same values) | always on in the binary |
| C3 fewer signature checks | **off** (verification as today; the record checksum is written in every mode, so tag stores created by the base read as empty once) | `BONANZA_PROTO_C3=boundary` for shards and frontends (`client-only` exists only as a measurement) |
| F3 builder tag cache | **off** | `BONANZA_PROTO_F3=1` for the demo; elsewhere `tagResolutionCache { refreshInterval, refreshConcurrency, maximumAge, maximumEntries }` in the builder configuration |
| C4 tag streams | on (transport only) | always on in builder and frontend |
| action cache | on (results identical; actions are not re-run when only evaluation-cache parameters change) | always on |
| frontier (a)+(b) | on | builder environment `BONANZA_PROTO_FRONTIER=0` disables both (tag keys then equal the base's), `=nodeep` keeps (a) only |

## 5. Benchmarks

Scripts: `readcost/profile_noop.sh` (base, frontier) and `readcost/profile_settle.sh` (integration, because F3 defers lookups; each step is followed by 80 s without background re-resolves, and its counters and CPU include that deferred work). Results: `/home/user/bench92/readcost/prof-{perfbase,perffrontier,perfint-all}/`; binaries `/home/user/bench92/bin/{perfbase,perffrontier,perfint}`. "Integration, all enabled" = `perf_int` with `BONANZA_PROTO_C3=boundary BONANZA_PROTO_F3=1` (F1, C4, action cache and frontier are on by default). New helper scripts: `readcost/execcount.sh` (actions), `readcost/deepcount.py` (deep-entry and F1 counters), `readcost/accheck.sh` (§5.3).

- **Resolves** = tag resolutions sent by the builder to the frontend (unary `ResolveTag`; for the integration tree, operations on the `ResolveTags` stream).
- **Actions** = `Execute` RPCs of the builder (commands and fetches sent to the scheduler).
- **CPU-s** = `process_cpu_seconds_total` deltas, builder / frontend / four shards.

### 5.1 Table

| step | variant | wall s | CPU-s builder / frontend / shards | resolves | actions | model (frontier-set.md, f6-design.md) |
|---|---|---|---|---|---|---|
| cold | base | 397 | 225 / 217 / 262 | 402,550 | 2,016 | |
| cold | frontier | 398 | 225 / 217 / 253 | 431,392 | 2,016 | +24.5k tags (F6 §4.3): +28,838 DEEP_CUT misses measured; tag writes +6.8k |
| cold | integration, all enabled | 401 | 231 / 203 / 229 | 432,879 | 2,016 | |
| edit 1 | base | 56 | 54 / 68 / 67 | 371,780 | 2 | today 371,531 (F6 §9) |
| edit 1 | frontier | **9** | 8 / 10 / 10 | **39,865** | 2 | G, source edit: 12,060 with narrowing local; **+28,078 for SourceTree narrowing still looked up = 40,138**; F6 stage 4: 38,027 |
| edit 1 | integration, all enabled | **5** | 6 / 6 / 5 | 23,995 (all on the critical path: F3's cache is empty after a cold build) | 2 | F1 halves the non-deep lookups: ≈ 7.4k deep + 32.5k / 2 ≈ 23.7k (my arithmetic) |
| edit 2 | base | 43 | 44 / 51 / 51 | 371,774 | 2 | 371,531 |
| edit 2 | frontier | **6** | 6 / 6 / 6 | 39,859 | 2 | 40,138 (as edit 1) |
| edit 2 | integration, all enabled | **2** | 5 / 2 / 2 (incl. background) | 23,992: **582 on the critical path**, 23,215 from F3's cache, re-resolved in the background | 2 | F6 §7: "hundreds" with F3 on the same builder |
| no-op | base | 41 | 43 / 51 / 51 | 371,360 | 0 | 371,374 |
| no-op | frontier | **0** (< 1) | 0 / 0 / 0 | **1** | 0 | 2 (whole-build entry) |
| no-op | integration, all enabled | **0** (< 1) | 1 / 0 / 0 | 1 | 0 | 2 |

Deep entries in the frontier run (identical in the integration run):

| | edit 1 and edit 2 | no-op |
|---|---|---|
| requested key | whole-build miss; source, source + repo, source + repo + loading miss; **all tiers hit** | whole-build hit |
| frontier keys, deep hits | repo 132, loading 1,209, analysis 975, execution 1,351 | – |
| frontier keys, deep misses | repo 6 (presumably the root-tree readers, recomputed with unchanged values), execution 1 (presumably the action reading the edited file) | – |
| F1 index (integration only) | 15,872 hits, 188 misses | – |

- Cold builds write 28,838 deep entries and cut lists (repo 138, loading 2,070, analysis 25,277, execution 1,352, requested key 5); these counts are exactly the frontier-set.md key counts of G for bb-storage (138; 2,070; 20,842 + 4,415 + 20; 973 + 379). No cut was uncomputable.
- The requested key hits at "all tiers" after the edit, so all action results in its cut kept their values: the two actions that ran (presumably the compile of the edited package and the link) produced an unchanged result (inferred from the counters, not checked).

### 5.2 Comparison

- **Model against measurement.** The frontier prototype's edit costs 39,865 resolves against 40,138 predicted (G's 12,060 plus the 28,078 SourceTree narrowings that this prototype still looks up, F6 §4.6); −0.7%. The no-op costs 1 resolve against the model's 2. F6 §4.11's scaling (0.15 ms per resolve) predicts 6 s for 40k resolves; measured 6–9 s. Today's count is reproduced as in f6-design.md (371,360–371,780 against 371,374–371,531).
- **Against read-prototypes.md** (all on the same machine and workload, one run each):

  | no-op | wall s | CPU-s builder / frontend / shards | resolves on the critical path |
  |---|---|---|---|
  | read-prototypes baseline (001bb7c0, #92 + C1) | 55 | 54 / 65 / 75 | 371,224 |
  | this base (adds #95, #86, current #87 and main's changes) | 41 | 43 / 51 / 51 | 371,360 |
  | F1 + C3 + C4, no cache (8378de53) | 17 | 25 / 12 / 18 | 185,612 |
  | all four, cache on (8378de53) | 9 | 33 / 21 / 29 (incl. background) | 126 |
  | **frontier alone** | **< 1** | 0 / 0 / 0 | **1** |
  | **integration, all enabled** | **< 1** | 1 / 0 / 0 | **1** |

  | edit 2 | wall s | CPU-s builder / frontend / shards | resolves on the critical path |
  |---|---|---|---|
  | read-prototypes baseline | 69 | 56 / 76 / 107 | 371,520 |
  | this base | 43 | 44 / 51 / 51 | 371,774 |
  | F1 + C3 + C4, no cache | 19 | 26 / 12 / 21 | 186,018 |
  | all four, cache on | 9 | 35 / 26 / 36 (incl. background) | 516 |
  | **frontier alone** | **6** | 6 / 6 / 6 | 39,859 |
  | **integration, all enabled** | **2** | 5 / 2 / 2 (incl. background) | **582** |

  - The base is faster than the old baseline mainly through #95: lease renewals of tags in the no-op fell from 41,359 `UpdateTag`s to 0, and edit 1 from 315,486 to 214.
  - The frontier set does what F1, C3, C4 and F3 together could not: it removes the work instead of making it cheaper. Alone it takes edit 2 from 43 to 6 s and total CPU from 146 to 18 CPU-s, and the no-op to one resolve, without builder state.
  - On top of it, F1 still halves the ordinary lookups that remain (39.9k → 24.0k), and F3 takes edit 2 to 582 lookups on the critical path. Total work is no longer the issue: 9 CPU-s for edit 2 including the background flush, against 146 for the base.
  - Cold builds cost the same in all three variants (397–401 s), as in cold-profile.md: the read-path work is not what a cold build pays for. The frontier adds 29k NotFound resolves (cut lists) and about 1% to the builder's cold CPU.
- **Caveats.** One run per variant. The edit is one appended declaration in one Go file (a "source" edit whose binary does not change); `BUILD`, `.bzl` and dependency edits, where frontier-set.md predicts 18k–114k lookups, were not run. No-op profiles of the frontier and integration runs are empty, because those builds take under a second. With F3 the first warm build on a builder (edit 1) pays full price, as before. Coverage references are missing (§2), which a 20-minute run cannot expose.

### 5.3 Action cache

Script `readcost/accheck.sh perfint perfint-all` (results `readcost/accheck-perfint-all/`), integration tree with everything enabled: cold build with `maximumHoistedDependenciesCount: 64`; stop the cluster with storage kept (the shards did not reinitialise on restart); set it to 16 in the builder configuration, which changes `ActionTagKeyData` and therefore every evaluation tag key; restart and build again. Commands and fetches are the scheduler's new (non-deduplicated) operations per platform key.

| build | wall s | `Execute` RPCs of the builder | commands (worker) | fetches (fetcher) |
|---|---|---|---|---|
| 1: cold, hoist 64 | 426 | 2,016 (1,973 OK, 43 cancelled) | 1,348 | 668 |
| 2: hoist 16, storage kept | **170** | 529 (516 OK, 13 cancelled) | **0** | 529 |

- Every command result came from the action cache; the whole evaluation graph was re-analysed (every tag key changed) without re-running an action. Build 2 ran 139 fewer fetches than build 1; the prototype caches only fetches that carry an integrity, so presumably those, while the other 529 always run, as intended (not broken down further).
- The cloud measurement of 7693f066 on #92 alone (standing-rules.md, same target and change): baseline build 2 re-ran all 1,347 actions in 631 s; prototype 0 actions, 679 fetches, 482 s. Here build 2 takes 170 s, because the re-analysis itself is cheaper on this tree (F1, C3, C4, #95) and fewer fetches run. That supports frontier-set.md §6: with the action cache, changing the never-nest list costs a re-analysis, not a rebuild.

## 6. What is missing

- Frontier (b): coverage references, local narrowing, cut lists inside `Initial`, outcomes marking, whole-input entries for unit keys, stale-cut confirmation under F3 (§2). (a) is complete.
- Benchmarks of `BUILD`, `.bzl` and dependency edits (the classes where frontier-set.md's predictions are least certain), more than one run per variant, an integration run with F3 off (the stateless numbers of the integration tree), and two storage replicas.
- C4 does not yet share #77's stream code; C3 has no record-format migration (see read-prototypes.md for both).
- The "today" baselines of frontier-set.md may change with the parallel review; the set itself does not, and the comparison above uses only bb-storage's G figures (12,060 for a source edit, 2 for a no-op).
- Not pushed anywhere but origin; no PRs. Bazel output base of `/home/user/perfint` expunged; the worktrees `/home/user/perfint` and `/home/user/perfint-port` remain (checked out at `sstriker/20261211_perf_int` and detached).
