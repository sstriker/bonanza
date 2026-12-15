# Query closure nodes: results of step 8 (2026-12-15)

MEASUREMENT ONLY. Step 8 of `docs/query-design.md` §9 (branch
`sstriker/20261212-query-design`): closure nodes (QD1 to QD3) as ordinary
keys, built because the condition of step 7 holds
(`docs/query-scale-results.md`, branch
`sstriker/20261215-query-scale-measure-pr92`).

## Result

- **Built:** `sstriker/20261215-query-8-closure`, five commits on
  `511c369f` (upstream `main` `34b0c6cd` + step 1):
  1. `d92fc12b` Let evaluation functions handle dependencies that fail due
     to a cycle;
  2. `e3b24639` Move the lookup of a target's direct dependencies in a
     table into a function;
  3. `289bfabf` Follow dependencies in `deps()` and `rdeps()` through
     closure nodes (`TargetClosure`, the node objects, the height guard of
     64, the walk with its fallback for cycles);
  4. `bd517516` Start walks over closure nodes from sets of targets
     (`TargetSetClosure`);
  5. `7db0c398` Don't request closures of targets without dependencies
     after a cycle.
- **The step 8 gate passes on everything it could measure.** The
  conditions of step 7 no longer hold at N = 10^6. bb-storage is within
  its key, resolve and tag-write thresholds, and every output is
  identical. Several parts of the gate could not be run on this base
  (listed below).
- **The tier (QD4) is not added: its condition does not hold.** Closure
  keys are 24.9% (`bbs`) and 27.4% (`bon`) of the keys a new query
  reaches at 10^6, and 15.4% for Q1 on bb-storage. The threshold is 30%.
  §5.4's coordinator-memory condition can't be measured without `force`
  mode.
- **Closure nodes do what the condition asks, but whole queries get
  slower at scale.** At 10^6:
  - The `deps` key falls from 30 to 33% of builder CPU to 2.1 to 2.5%.
    The once-per-level restart and re-decode are gone: 1 restart instead
    of 15 or 16.
  - The query as a whole is slower: 5 to 9% as a new query, 15 to 35%
    repeated, 33 to 37% after the edit, and 36 to 43% cold. Every warm
    query now also validates the 43,000 to 60,000 closure keys.

  The design expected this cost without the tier ("keys reached … at most
  step 1's + N'"), but the gate does not bound wall time at scale. See
  "What the numbers say".
- **Cycles are common, not rare.** With implicit dependencies, the
  closures of 996 of the 5,055 targets of `deps(//cmd/bb_storage)` fail
  because of a cycle. §4.8 expected this path to be rare. The walk's
  fallback handles it, and commit 5 keeps its cost within the gate. Q1
  still restarts 3 times, and reads only 316 nodes.

## Trees and runs

| tree | contents |
|---|---|
| control | `34b0c6cd` + bonanzabuild/bonanza#92 (`eab862ef..1f49d864`) + step 1 + the measurement-only commits (`sstriker/20261215-query-scale-measure-pr92`) |
| candidate | the same + the five commits above + one more measurement-only commit (`sstriker/20261215-query-8-closure-measure`) |

Both trees carry #92 below the measured code, as the measurement trees
of this plan do. The upstreamable branch is on `511c369f` without #92:
closure nodes don't need it. The five commits apply to the #92 tree
without conflicts.

The extra measurement-only commit logs, per walk: labels reached,
closures and sets requested, closures that failed on a cycle, nodes read,
and levels. A walk that restarts is logged as such, so "deps restarts"
counts restarts of the walk.

Runs, one per cell, on the machine and cluster of the step 7 results
(4 vCPU, the demo cluster):

- bb-storage (`e96be66`), control and candidate, each on a fresh cluster:
  - Q1 cold, again, as a new query (`- //doc/...`);
  - Q2 and QU as new queries (with `--noimplicit_deps`, universe
    `- //doc/...`);
  - Q1 after the M5 edit (`tags` on `//pkg/util:util`), and again.
  - "cand" is the candidate without commit 5, and "cand2" with it.
- A workspace of 9 targets (written by `tools/query-measurements/make_cycle_workspace.sh`)
  whose dependencies form cycles within and
  across packages, with a self-dependency, and a source file on a cycle.
  9 queries (`deps`, `rdeps`, depth-limited, set operands), control and
  candidate.
- Generated workspaces at 10^6 (`bbs` ×63, `bon` ×68), phase A of
  `scale.sh`, candidate. The control is the #92 series of
  `docs/query-scale-results.md`.
- The build gate: `//cmd/bb_storage` cold, no-op and after the edit,
  control and candidate.

## Gate of step 8

| condition (§9 step 8) | value | threshold | result |
|---|---|---|---|
| At 10^6, the step 7 condition: `deps` key share of builder CPU, new query | `bbs` 2.1%, `bon` 2.5% (profile) | ≤ 30% | pass |
| … its time in its function | `bbs` 1.97 s, `bon` 1.57 s | ≤ 60 s | pass |
| … builder heap for the query, above its start | `bbs` 0.97 GB, `bon` 0.49 GB | ≤ 4 GiB | pass |
| bb-storage, Q1 as a new query: keys (no tier) | 8,506 (control 7,194; N' = 1,312) | ≤ 7,194 + 1,312 + 50 = 8,556 | pass |
| bb-storage, Q1 after the M5 edit: resolves | 15,094 (control 14,510) | ≤ 14,510 + 4 × 1,312 = 19,758 | pass |
| … tag writes | 69 (control 69) | ≤ 69 + 2 × 1,312 = 2,693 | pass |
| T1: a chain of 300 | unit test `DepsClosureChain`: correct result; the walk requests the closures of between 4 and 6 targets of the chain | | pass |
| T2: cycles, single builder | unit tests `DepsCycle`, `CycleTolerated` (evaluator); on the cluster, 9 queries over cyclic targets give the control's output | | pass |
| T2 under `force` | not run: no fan-out on this base | | not covered |
| T5: `QueryResult` hits without the walk | concerns the tier | | not covered |
| P1, P2, P8, P13 of the fan-out review | need the fan-out base | | not covered |
| Uncovered counter 0; deep entry height ≤ 192 | no deep entries on this base | | not covered |
| Guard fixed from a deeper repository (QD20) | the deepest template target graphs have 42 levels (Bazel, ic, Selenium); none exceeds the guard of 64 | | not covered |
| Correctness: identical output | 16 queries on bb-storage and the cycle workspace; the 12 runs at 10^6 | identical | pass |
| Build gate | counts identical; wall and CPU within × 1.05 + 1, except shard CPU after the edit at the threshold (147.8 s against 147.79 s, one run) | | pass on counts; at the threshold on one time |

Without commit 5, bb-storage fails the gate: Q1 reached 12,046 keys
(4,852 `TargetClosure`), and resolves after the edit were 22,246. The
fallback requested a closure for every dependency it reached through a
table, leaves included.

## bb-storage

Control / candidate without commit 5 / candidate. Restarts are those of
the `deps` search or walk.

| run | wall s | builder CPU s | keys | `TargetClosure` keys | resolves | tag writes | restarts |
|---|---|---|---|---|---|---|---|
| Q1 cold | 181.80 / 184.70 / 193.41 | 52.4 / 55.9 / 56.2 | 9,323 / 14,175 / 10,635 | 0 / 4,852 / 1,312 | 19,581 / 28,289 / 21,209 | 24,327 / 33,750 / 24,960 | 16 / 4 / 3 |
| Q1 again | 5.33 / 7.23 / 5.55 | 3.5 / 4.4 / 3.8 | 7,190 / 11,046 / 7,482 | 0 / 3,856 / 292 | 14,380 / 22,092 / 14,964 | 0 / 0 / 0 | 0 / 0 / 0 |
| Q1 new query | 4.75 / 7.01 / 4.80 | 3.4 / 5.2 / 3.6 | 7,194 / 12,046 / 8,506 | 0 / 4,852 / 1,312 | 14,388 / 23,096 / 16,016 | 12 / 12 / 13 | 16 / 4 / 3 |
| Q2 new query | 47.98 / 48.82 / 49.91 | 8.2 / 10.3 / 10.7 | 8,706 / 10,280 / 10,280 | 0 / 1,573 / 1,573 | 17,490 / 20,638 / 20,638 | 5,859 / 9,012 / 9,012 | 10 / 1 / 1 |
| QU new query | 5.16 / 6.05 / 6.36 | 3.3 / 3.8 / 3.9 | 8,163 / 9,737 / 9,737 | 0 / 1,573 / 1,573 | 16,326 / 19,474 / 19,474 | 114 / 115 / 115 | 10 / 1 / 1 |
| Q1 after the edit | 4.05 / 6.51 / 4.95 | 2.5 / 4.0 / 2.9 | 7,197 / 11,053 / 7,489 | 0 / 3,856 / 292 | 14,510 / 22,246 / 15,094 | 69 / 81 / 69 | 0 / 0 / 0 |
| Q1 after the edit, again | 3.95 / 6.51 / 4.13 | 2.5 / 4.1 / 2.5 | 7,190 / 11,046 / 7,482 | 0 / 3,856 / 292 | 14,380 / 22,092 / 14,964 | 0 / 0 / 0 | 0 / 0 / 0 |

Q2 is the first query without implicit dependencies, so it loads the 229
packages that Q1 did not reach. That is its 48 s in both trees.

The walks the candidate logged:

| query | labels | closures requested | sets requested | failed on a cycle | nodes read | levels |
|---|---|---|---|---|---|---|
| Q1 (implicit dependencies) | 5,055 | 1,080 | 0 | 996 | 316 | 17 |
| QU, Q2 (no implicit dependencies) | 7,998 | 90 | 1 | 0 | 1,574 | 12 |

## Generated workspaces at 10^6

Step 1 + #92 (the #92 series of `docs/query-scale-results.md`) /
closure nodes + #92. One run per cell.

`bbs` (999,790 targets; `deps(T)` reaches 285,548 labels, N' = 59,364):

| run | wall s | builder CPU s | QE s | deps restarts | keys | `TargetClosure` keys | resolves | tag writes | heap above start GB |
|---|---|---|---|---|---|---|---|---|---|
| deps cold | 398.8 / 542.2 | 307.7 / 400.8 | 66.17 / 7.94 | 16 / 1 | 204,720 / 264,273 | 59,553 | 409,598 / 528,704 | 460,475 / 579,581 | 1.8 / 2.89 |
| deps again | 130.6 / 150.3 | 82.2 / 98.4 | 0 / 0 | 0 / 0 | 179,424 / 238,977 | 59,553 | 358,848 / 477,954 | 0 / 0 | 1.15 / 1.65 |
| deps new query | 123.3 / 129.5 | 92.8 / 85.7 | 27.88 / 1.97 | 16 / 1 | 179,430 / 238,983 | 59,553 | 358,860 / 477,966 | 15 / 15 | 0.82 / 0.97 |
| rdeps new query | 133.4 / 134.9 | 104.4 / 90.6 | 31.79 / 1.50 | 16 / 1 | 178,702 / 238,255 | 59,553 | 357,404 / 476,510 | 8 / 8 | 0.38 / 0.37 |
| deps after edit | 104.4 / 139.1 | 64.9 / 94.0 | 0 / 0 | 0 / 0 | 179,425 / 238,978 | 59,553 | 360,634 / 479,740 | 893 / 893 | 0.26 / 0.85 |
| rdeps after edit | 98.1 / 138.6 | 60.0 / 89.6 | 0 / 0 | 0 / 0 | 178,702 / 238,255 | 59,553 | 357,406 / 476,512 | 1 / 1 | 0.68 / 1.19 |

`bon` (1,003,099 targets; 221,516 labels, N' = 43,087):

| run | wall s | builder CPU s | QE s | deps restarts | keys | `TargetClosure` keys | resolves | tag writes | heap above start GB |
|---|---|---|---|---|---|---|---|---|---|
| deps cold | 257.9 / 368.5 | 187.8 / 260.9 | 46.20 / 5.29 | 15 / 1 | 130,876 / 174,167 | 43,291 | 261,910 / 348,492 | 294,361 / 380,943 | 1.16 / 1.99 |
| deps again | 75.6 / 102.0 | 46.7 / 67.5 | 0 / 0 | 0 / 0 | 114,567 / 157,858 | 43,291 | 229,134 / 315,716 | 0 / 0 | 0.42 / 1.11 |
| deps new query | 83.7 / 91.5 | 61.4 / 60.2 | 20.43 / 1.57 | 15 / 1 | 114,573 / 157,864 | 43,291 | 229,146 / 315,728 | 15 / 15 | 0.06 / 0.49 |
| rdeps new query | 87.2 / 92.5 | 65.4 / 60.8 | 22.44 / 0.99 | 15 / 1 | 114,009 / 157,300 | 43,291 | 228,018 / 314,600 | 6 / 6 | 0.13 / 0.78 |
| deps after edit | 68.0 / 93.3 | 40.5 / 62.8 | 0 / 0 | 0 / 0 | 114,569 / 157,860 | 43,291 | 230,364 / 316,946 | 614 / 614 | 0.17 / 0.26 |
| rdeps after edit | 69.6 / 91.7 | 40.5 / 56.9 | 0 / 0 | 0 / 0 | 114,009 / 157,300 | 43,291 | 228,020 / 314,602 | 1 / 1 | 0.2 / 0.5 |

The runs at 10^6 used the candidate without commit 5, which only
changes the walk after a cycle; these graphs have none.

Each walk of `deps(T)` requested the closures of the 252 (`bbs`) or 272
(`bon`) top-level targets, read 59,364 or 43,087 nodes over 17 or 16
levels, and cut nothing. The graphs are acyclic: the templates hold
configured graphs, which can't have cycles.

Profile of the new `deps` query: `ComputeQueryExpansionValue` takes 1.71 s
of 80.26 s of builder CPU samples (`bbs`) and 1.39 s of 56.51 s (`bon`).

## Build gate

`//cmd/bb_storage` on bb-storage, one run each, control / candidate. The
build path does not use closure keys. The candidate changes the
evaluator: a check per dependency in `getValueState()`, and the breaking
of cycles.

| run | wall s | builder CPU s | frontend CPU s | shards CPU s | worker + runner CPU s | keys | resolves | tag writes |
|---|---|---|---|---|---|---|---|---|
| cold | 715.87 / 710.38 | 347.0 / 336.4 | 535.4 / 517.7 | 854.8 / 832.8 | 676.9 / 692.3 | 200,760 / 200,760 | 403,546 / 403,546 | 464,979 / 464,979 |
| no-op | 112.16 / 109.37 | 78.5 / 80.2 | 144.8 / 145.5 | 174.9 / 174.5 | 0.1 / 0.0 | 184,617 / 184,617 | 369,234 / 369,234 | 0 / 0 |
| after the edit | 88.58 / 92.51 | 63.8 / 66.5 | 117.8 / 124.0 | 139.8 / 147.8 | 0.4 / 0.4 | 184,624 / 184,624 | 369,488 / 369,488 | 129 / 129 |

- Keys, resolves and tag writes are identical: pass.
- Wall and CPU of each process are at most control × 1.05 + 1 (cold
  × 1.10), with one exception. Shard CPU after the edit is 147.8 s
  against a threshold of 147.79 s, in a single run. That is at the
  threshold, within the noise of one run. It is not confirmed by
  repetition.
- The no-op build takes 369,234 resolves, not 1, in both trees. That is
  a property of this base (upstream `main` + #92, without the fan-out
  prototype's top-level entries), not of either change.

## What the numbers say

- **The mechanism works.** One walk reads each node once, with no key
  requests per level, so the restarts of the `deps` search and its
  re-decoding of tables are gone. The `deps` key's CPU share falls by a
  factor of 13 to 15.
- **The saving is smaller than the cost it adds.** At 10^6 the `deps` key
  saved 26 s (`bbs`) and 19 s (`bon`) of function time in a new query. To
  find the closure of the roots in the cache, the evaluator validates
  every `TargetClosure` key below them: 59,553 or 43,291 more keys, about
  2 resolves each. A new query's builder CPU still falls (−8% and −2%),
  but its wall time rises (+5% and +9%). Repeats and first queries after
  an edit pay for the validation without saving anything, because their
  `QueryExpansion` value is found in the cache either way: +15 to +37%.
- **Cold runs compute and store a node per target with dependencies**:
  +36% (`bbs`) and +43% (`bon`) at 10^6, mostly storage CPU (frontend and
  shards) on this 4-vCPU machine. On bb-storage, where cold time is
  external repositories, Q1 cold is +6%.
- **This is the cost the design gives the tier to remove.** With the
  tier, a closure unit's deep entry would let a lookup skip the closure
  keys below it (§4.3). By the condition of step 7, the tier is not
  added: closure keys are under 30% of the keys reached.
- **Cycles.** The query graph with implicit dependencies has cycles that
  a configured graph can't have, for example tools built by rules whose
  implicit dependencies lead back to the same tools. The generated
  workspaces don't show them, because their templates are configured
  graphs. On bb-storage, 996 of 5,055 labels are on or above a cycle, so
  Q1 is walked mostly through the fallback: 3 restarts and 316 nodes. A
  real monorepo would be closer to bb-storage than to the generated
  graphs here.

## Not covered

- The tier (QD4), T5, and the build of QD18. The condition for the tier
  does not hold, and the base has no fan-out frontier.
- T2 under `force`; P1, P2, P8, P13; the uncovered counter and deep entry
  heights. These need the fan-out base.
- QD20: the guard of 64 is not fixed from a deeper repository. The
  deepest target graph among the generator's templates has 42 levels. The
  translated templates also don't assign every target to a package, so
  `wsgen.py` can't turn them into workspaces as it is.
- Repetitions: one run per cell.
- `deps(x, n)` with a maximum depth still searches the tables. A node
  needs the tables of the packages of its dependencies, which a
  depth-limited search may never request, so walking nodes could fail
  where the search does not.
