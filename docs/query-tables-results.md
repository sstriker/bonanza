# Query tables: results of steps 0 to 6 (2026-12-14, 2026-12-15)

MEASUREMENT ONLY. Results of steps 0 and 1 of `docs/query-design.md` §9
(branch `sstriker/20261212-query-design`), measured as in
`docs/query-measurements.md`: the demo cluster on one machine with 4 vCPU,
bb-storage `eschouten/bonanza` (`e96be66`), Bazel 9.3.3. Scripts:
`tools/query-measurements/`. Queries Q1 to Q4 and QU, "new query" and
"edit" are defined in §2.3 of the design.

## Trees

- **Control** (the tree before step 1): `sstriker/wip` (`f08678b`) plus
  the measurement-only commit.
- **Candidate:** `sstriker/20261214-query-tables` (step 1 on
  `sstriker/wip`) plus the same commit.
- The measurement-only commit adds counters of `ComputeValue()` calls per
  key type, log lines for the size of `deps()` searches and for when
  `QueryResult` has its expansion, a diagnostics server on every storage
  shard, and the scripts. It also restores `git.bzl` and
  `git_worker.bzl` of the embedded `bazel_tools` to their state before
  `f8376e1d`: that commit removed functions of `git_worker.bzl`
  (`add_origin` and others) that `aspect_rules_js` loads, so bb-storage
  does not load on `sstriker/wip` as it is.
- The demo deployment of this base mirrors storage over two replicas.
  Tag writes are counted once; shard CPU covers both replicas.
- Resolves are the operations the builder sends on `ResolveTags`
  streams, and tag writes the operations on `UpdateTags` streams
  (halved for the two replicas).
- A first attempt on upstream `main` was abandoned: that base lacks the
  frontier and performance work, so the thresholds of the gate, taken from
  M1 to M9, do not apply to it (a repeated query looked up 1,910 keys, a
  cold build took 2,024 s and an edit build 1,368 s).

Control and candidate ran alternately in one session, 3 runs each, all
phases of `variant.sh`. Control run 1 also ran phase D (cold QU) for
step 0. Times are medians; counts are the largest of the 3 runs.

## Step 0: the missing cells of §2.3

From control run 1, unless stated otherwise.

| cell | query | value |
|---|---|---|
| M1 peak heap | Q1 cold | builder heap +987 MB above its start (sampled every 0.25 s from `go_memstats_heap_alloc_bytes`); median of 3 runs: +987 MB |
| M6 peak heap | QU cold (the universe of Q2, and the work of a cold Q2 before its inversion) | +1,074 MB (phase D); +1,061 MB as the warm-up of phase B |
| M2 N' | Q1 | 1,312 of the 5,055 labels have at least one direct dependency |
| M2 E | Q1 | 20,302 edges (with implicit dependencies), 17 levels |
| M2 for QU | QU without implicit deps | N = 7,998, N' = 1,573, E = 13,268, 11 levels |
| M7 `label` | Q1, new query | 3.23 s, of which 0.26 s (8%) after the expansion |
| M7 `label_kind` | Q1, new query | 3.54 s, of which 0.40 s (11%) |
| M7 `build` | Q1, new query | 3.59 s, of which 0.63 s (17%) |
| M7 `label` | QU, new query | 3.84 s, of which 0.40 s (10%) |
| M7 `label_kind` | QU, new query | 4.13 s, of which 0.52 s (13%) |
| M7 `build` | QU, new query | 4.48 s, of which 0.82 s (18%) |

"After the expansion": from the first call of `ComputeQueryResultValue()`
that found its `QueryExpansion` value, to the end of the client. Step 5's
condition (more than 30% of warm wall time after the expansion, for
`build` or `label_kind` on QU) does not hold on this base.

Keys created per type and query (`bonanza_evaluation_keys_created_total`):

| run | keys | `Target` | `TargetDirectDependencies` | `SourceTree` | `Package` | `CanonicalRepoName` | `CompiledBzlFile` | `HttpFileContents` | other |
|---|---|---|---|---|---|---|---|---|---|
| Q1 cold | 18,474 | 5,055 | 5,055 | 3,182 | 948 | 1,199 | 666 | 641 | 1,728 |
| Q1 again | 1 | 0 | 0 | 0 | 0 | 0 | 0 | 0 | 1 |
| Q1 after the edit | 15,847 | 5,055 | 5,055 | 3,182 | 948 | 76 | 93 | 641 | 797 |
| Q1 new query | 15,601 | 5,055 | 5,055 | 3,183 | 948 | 4 | 72 | 640 | 644 |
| Q2 new query | 22,488 | 7,998 | 7,998 | 3,774 | 1,177 | 4 | 62 | 637 | 838 |
| Q3 new query | 15,570 | 5,055 | 5,055 | 3,183 | 948 | 4 | 72 | 640 | 613 |
| Q4 new query | 1,062 | 16 | 16 | 359 | 11 | 0 | 18 | 526 | 116 |
| QU new query | 22,547 | 7,998 | 7,998 | 3,774 | 1,177 | 4 | 62 | 637 | 897 |
| QU cold | 25,582 | 7,998 | 7,998 | 3,774 | 1,177 | 1,130 | 647 | 638 | 2,220 |
| Q1 after a build | 15,910 | 5,055 | 5,055 | 3,182 | 948 | 205 | 75 | 640 | 750 |

The other cells of §2.3 on this base agree with M1 to M9 (medians below):
Q1 cold 149.6 s against 131.1 s, with 41.5 s of builder CPU against 41.3 s
and 18,474 keys against 18,468; repeat 1 resolve; Q1 after the edit 15,847
keys against 15,841.

Decision for step 0's counter of keys created per type: it stays
measurement-only. This base already exports
`bonanza_evaluation_keys_created_total` as part of the fan-out prototype's
instrumentation; whether evaluator metrics go upstream is a decision of
their own, and step 1 does not need them.

## Step 1: gate (§9, as written)

| condition | candidate | control | threshold | result |
|---|---|---|---|---|
| Q1 new query: keys | 6530 (6530, 6530, 6530) | 15601 | 7000 | PASS |
| Q1 new query: resolves | 7686 (7686, 7686, 7686) | 16717 | 14000 | PASS |
| Q1 new query: wall s (median) | 2.17 (2.17, 2.45, 2.09) | 4.04 | 2.5 | PASS |
| Q1 after the edit: keys | 6775 (6775, 6775, 6775) | 15847 | 7200 | PASS |
| Q1 after the edit: resolves | 8443 (8443, 8443, 8443) | 17528 | 14500 | PASS |
| Q1 after the edit: wall s (median) | 2.83 (2.83, 2.98, 2.58) | 4.86 | 2.8 | FAIL |
| Q1 after the edit: tag writes | 267 (267, 267, 267) | 293 | 210 | FAIL |
| QU new query: keys | 7805 (7805, 7805, 7805) | 22547 | 8300 | PASS |
| QU new query: wall s (median) | 2.15 (2.04, 2.32, 2.15) | 4.17 | 3.5 | PASS |
| Q3 new query: keys | 6499 (6499, 6499, 6499) | 15570 | 7000 | PASS |
| Q2 new query: wall s (median) | 2.41 (2.22, 2.7, 2.41) | 5.09 | 3.5 | PASS |
| Q4 new query: keys | 1079 (1079, 1079, 1079) | 1062 | 1060 | FAIL |
| Q1 after a build: ComputeValue calls | 3135 (3134, 3133, 3135) | 11750 | 2000 | FAIL |
| Q1 after a build: tag writes | 3326 (3326, 3326, 3326) | 11924 | 4500 | PASS |
| Q1 after a build: wall s (median) | 5.01 (5.01, 5.96, 4.71) | 9.19 | 5 | FAIL |
| Q1 cold: wall s (median) | 141.32 (135.48, 146.98, 141.32) | 149.55 | 144 | PASS |
| Q1 cold: builder CPU s (median) | 38.69 (37.92, 40.31, 38.69) | 41.51 | 45.5 | PASS |
| Q1 cold: tag writes | 24099 (24099, 24099, 24099) | 42321 | 41904 | PASS |
| Repeat: resolves | 1 (1, 1, 1) | 1 | 1 | PASS |
| No Target/TargetDirectDependencies key from any query | none |  | 0 | PASS |
| Q1 (implicit) after QU (not): tables computed, run 1 | 121 |  | = 121 | PASS |
| Q1 (implicit) after QU (not): tables computed, run 2 | 121 |  | = 121 | PASS |
| Q1 (implicit) after QU (not): tables computed, run 3 | 121 |  | = 121 | PASS |
| Identical output and exit code (147 query runs, cycles included) | all equal |  |  | PASS |
| Cycle queries succeed | all rc 0 |  |  | PASS |
| C.build.cold wall (median) | 443.79 | 454.42 | <= 499.86 | PASS |
| C.build.cold builder CPU (median) | 226.31 | 234.98 | <= 258.48 | PASS |
| C.build.cold frontend CPU (median) | 230.03 | 235.07 | <= 258.58 | PASS |
| C.build.cold shards CPU (median) | 355.71 | 365.36 | <= 401.9 | PASS |
| C.build.cold worker+runner CPU (median) | 523.57 | 526.49 | <= 579.14 | PASS |
| C.build.cold keys (median) | 200868 | 201642 | within 0.5% | PASS |
| C.build.cold resolves (median) | 434180 | 435728 | within 0.5% | PASS |
| C.build.cold tag writes (median) | 470571 | 472119 | within 0.5% | PASS |
| C.build.edit wall (median) | 7.25 | 7.78 | <= 9.17 | PASS |
| C.build.edit builder CPU (median) | 6.19 | 6.28 | <= 7.59 | PASS |
| C.build.edit frontend CPU (median) | 8.05 | 8.69 | <= 10.12 | PASS |
| C.build.edit shards CPU (median) | 10.04 | 10.37 | <= 11.89 | PASS |
| C.build.edit worker+runner CPU (median) | 0.16 | 0.13 | <= 1.14 | PASS |
| C.build.edit keys (median) | 22782 | 22782 | within 0.5% | PASS |
| C.build.edit resolves (median) | 27783 | 27783 | within 0.5% | PASS |
| C.build.edit tag writes (median) | 548 | 548 | within 0.5% | PASS |
| C.build.noop wall (median) | 0.33 | 0.36 | <= 1.38 | PASS |
| C.build.noop builder CPU (median) | 0.01 | 0.01 | <= 1.01 | PASS |
| C.build.noop frontend CPU (median) | 0.06 | 0.01 | <= 1.01 | PASS |
| C.build.noop shards CPU (median) | 0.07 | 0.01 | <= 1.01 | PASS |
| C.build.noop worker+runner CPU (median) | 0.0 | 0.0 | <= 1.0 | PASS |
| C.build.noop keys (median) | 1 | 1 | within 0.5% | PASS |
| C.build.noop resolves (median) | 1 | 1 | within 0.5% | PASS |
| C.build.noop tag writes (median) | 0 | 0 | within 0.5% | PASS |
| build no-op: resolves | 1 | 1 | 1 | PASS |

Result: **the gate fails** on five conditions. Per §9 the thresholds stand.

### Diagnosis of the failed conditions

- **Q1 after a build: 3,135 `ComputeValue` calls against 2,000** (control
  11,750). 948 tables computed, 996 restarts of tables, 102 packages of
  other `select()` branches with 405 restarts, plus source trees and repo
  names as in the control. The design's estimate (about 1,300: 948 tables,
  102 packages, their targets) counts computed keys; the metric counts
  every call, restarts included. A table restarts about once: the first
  call finds the values of `Package`, and then needs the rule
  definitions of its targets. Tables also need the rule definitions of
  targets that the query does not reach: 48 `CompiledBzlFileGlobal`
  computed against 3 in the control.
- **Q1 after a build: wall 5.01 s against 5 s** (runs 5.01, 5.96, 4.71;
  control 9.19 s). Follows from the calls above.
- **Q4: 1,079 keys against 1,060** (control 1,062). The tables of the 11
  packages Q4 reaches need the rule definitions of every target in those
  packages: 44 `CompiledBzlFileGlobal` and 28 `CompiledBzlFile` keys,
  against 16 and 18 in the control, while 32 `Target` and
  `TargetDirectDependencies` keys go. This is the granularity cost the
  design accepts in §4.0; for a query that reaches few targets of each
  package it can exceed what the per-target keys cost.
- **Q1 after the edit: 267 tag writes against 210** (control 293; the
  reference M5 was 159). The edit changes the value of `Package` of
  `//pkg/util` and the keys above it are written again; the threshold
  assumed the reference's 159 plus margin, and the control is above it
  already.
- **Q1 after the edit: wall 2.83 s against 2.8 s** (runs 2.83, 2.98, 2.58;
  control 4.86 s). Keys and resolves pass with margin (6,775 and 8,443);
  the search still waits once per level (17 levels).

### Medians of every run (control / candidate)

| run | wall s | builder CPU s | keys | resolves | tag writes | ComputeValue calls | peak heap MB | after the expansion s |
|---|---|---|---|---|---|---|---|---|
| Q1 cold | 149.55 / 141.32 | 41.5 / 38.7 | 18,474 / 9,363 | 39,992 / 21,770 | 42,321 / 24,099 | 31,576 / 17,252 | 987 / 950 | 0.43 / 0.29 |
| Q1 again | 0.36 / 0.35 | 0.0 / 0.0 | 1 / 1 | 1 / 1 | 0 / 0 | 0 / 0 | 0 / 0 | |
| Q1 after the edit | 4.86 / 2.83 | 3.7 / 2.2 | 15,847 / 6,775 | 17,528 / 8,443 | 293 / 267 | 138 / 125 | 322 / 327 | |
| QU cold (warm-up) | 177.41 / 171.29 | 45.9 / 39.4 | 25,582 / 10,806 | 54,659 / 25,107 | 57,449 / 27,897 | 43,292 / 20,360 | 1061 / 1014 | 0.70 / 0.37 |
| Q1 after QU without implicit deps | 8.30 / 4.74 | 6.2 / 3.8 | 16,199 / 7,118 | 23,485 / 9,153 | 12,595 / 2,033 | 12,270 / 1,719 | 443 / 64 | 0.78 / 0.28 |
| Q1 new query | 4.04 / 2.17 | 3.2 / 1.8 | 15,601 / 6,530 | 16,717 / 7,686 | 23 / 23 | 33 / 32 | 55 / 100 | 0.28 / 0.17 |
| Q2 new query | 5.09 / 2.41 | 4.2 / 2.0 | 22,488 / 7,746 | 23,912 / 9,204 | 22 / 22 | 25 / 24 | 187 / 171 | 0.35 / 0.14 |
| Q3 new query | 2.73 / 1.55 | 2.1 / 1.2 | 15,570 / 6,499 | 16,688 / 7,657 | 25 / 25 | 13 / 13 | 152 / 108 | 0.22 / 0.13 |
| Q4 new query | 0.48 / 0.54 | 0.1 / 0.2 | 1,062 / 1,079 | 1,106 / 1,133 | 14 / 14 | 8 / 8 | 0 / 11 | 0.02 / 0.03 |
| QU new query | 4.17 / 2.15 | 3.4 / 1.7 | 22,547 / 7,805 | 23,967 / 9,259 | 13 / 13 | 18 / 17 | 209 / 158 | 0.34 / 0.22 |
| Q1 new, `label_kind` | 3.54 / 2.39 | 3.0 / 2.0 | 15,600 / 6,529 | 16,753 / 7,722 | 98 / 98 | 70 / 69 | 173 / 189 | 0.38 / 0.36 |
| Q1 new, `build` | 3.59 / 2.54 | 2.9 / 1.9 | 15,600 / 6,529 | 16,753 / 7,722 | 97 / 97 | 70 / 69 | 160 / 228 | 0.63 / 0.51 |
| QU new, `label_kind` | 4.21 / 2.38 | 3.5 / 2.1 | 22,548 / 7,806 | 24,026 / 9,318 | 132 / 132 | 80 / 79 | 38 / 16 | 0.54 / 0.42 |
| QU new, `build` | 4.48 / 2.54 | 3.6 / 2.1 | 22,548 / 7,806 | 24,026 / 9,318 | 130 / 130 | 80 / 79 | 160 / 21 | 0.88 / 0.65 |
| Q1 after a build | 9.19 / 5.01 | 6.1 / 3.7 | 15,910 / 6,838 | 22,876 / 9,544 | 11,924 / 3,326 | 11,750 / 3,134 | 682 / 91 | 0.86 / 0.35 |
| build cold | 454.42 / 443.79 | 235.0 / 226.3 | 201,642 / 200,868 | 435,728 / 434,180 | 472,119 / 470,571 | 321,277 / 325,371 | 3299 / 3301 | |
| build no-op | 0.36 / 0.33 | 0.0 / 0.0 | 1 / 1 | 1 / 1 | 0 / 0 | 0 / 0 | 0 / 1 | |
| build after the edit | 7.78 / 7.25 | 6.3 / 6.2 | 22,782 / 22,782 | 27,783 / 27,783 | 548 / 548 | 240 / 240 | 467 / 131 | |

Peak heap is sampled and noisy at this size; it is not a gate condition.
Keys of the candidate by type, Q1 as a new query (run 1): `SourceTree`
3,183, `Package` 948, `PackageDependencies` 948, `HttpFileContents`
640, `ModuleExtensionRepo` 206, `CompiledBzlFileGlobal` 119,
`CompiledBzlFile` 112, other 374. No `Target`, no
`TargetDirectDependencies`.

### Correctness

- 147 query runs compared byte for byte with the control of the same run:
  Q1 to Q4 and QU (cold, repeated, after the edit, as new queries, with
  each output format, after a build), 25 queries of the operators of the
  unit tests, and 6 queries over `qmcycle/`, a package added to the
  bb-storage tree whose targets form cycles within and across packages.
  All identical, with equal exit codes.
- After QU without implicit dependencies, Q1 with them computed 121 tables
  in each run: exactly the packages of Q1's result that are not in QU's.

### Build paths touched by step 1

`getTargetVisibility()` (called by `VisibleTarget`: 44,232 computations
in a cold build) now receives a function to look up the owner of an output
file, and `ComputeTargetValue()` (21,174 computations) calls the lookup it
used to contain. Both are hot in builds. The build gate above shows no
change beyond noise: wall and CPU within limits, and keys, resolves and tag
writes within 0.5%.


# Steps 1 (re-run), 2, 3, 4 and 6 on main + #92 (2026-12-15)

MEASUREMENT ONLY. Same machine, cluster, bb-storage tree, Bazel 9.3.3 and
scripts as above (`tools/query-measurements/`; the schedule is
`gate6.sh`, the build gate `buildgate.py`, the comparison with Bazel
`compare.py` and the proto check `protocheck.py`).

## Trees

All trees are upstream `main` (`34b0c6cd`) plus the four commits of
#92 (`5e19062f`..`1f49d864`, the head of the reopened PR) plus the
measurement-only commits, then:

| tree | contents | upstreamable branch |
|---|---|---|
| c0 | nothing more (control of step 1) | |
| c1 | step 1 (4 commits) | `sstriker/20261214-query-tables` (`511c369f`) |
| s2 | c1 + step 2 | `sstriker/20261215-query-2-paths` (`22662a4`) |
| s3 | s2 + step 3 | `sstriker/20261215-query-3-files` (`cc8dda3`) |
| s4 | s3 + step 4 | `sstriker/20261215-query-4-reverse-index` (`d4f24be`) |
| s6 | s4 + step 6 | `sstriker/20261215-query-6-order` (`1922e81`) |

- One conflict applying #92 on `34b0c6cd`: `computer.json`, where
  `main` renamed `ModuleWithLocalOverrideRootDirectory` to
  `ModuleWithLocalOverride` (with `isLookup`), and #92 removes
  `isLookup`. Resolved by keeping `main`'s key and dropping `isLookup`.
- The measurement-only metrics (keys created, `ComputeValue()` calls and
  time per key type) are in `measurement_metrics.go`, as `main` has no
  evaluator statistics. The `bazel_tools` revert of the first section is
  not needed on this base.
- s3, s4 and s6 were measured with step 3 as first written. The gate
  found that `buildfiles()` failed on bb-storage (see step 3); the fix
  only changes `buildfiles()`, and `buildfiles()` was measured again
  with the fixed tree (s3fix).

**Why not `sstriker/wip`.** A first run used `sstriker/wip`
(`5a5ea8e7`). That tree no longer carries #92 (later commits restore
`isLookup` and the cache schema), and the control's cold build took
2,911 s, the no-op build 65 s and the edit build 1,363 s (old `wip`
`f08678b`: 452 s, 0.3 s, 7.5 s). Its data is kept in
`/home/user/qm/gate6-wip-without-pr92` and not used below.

**What this base lacks.** `main` has no frontier whole-build entries
and none of the other performance work. A repeated query and a no-op
build therefore look up every key (Q1 repeat: 14,380 resolves; no-op
build: 369,234 resolves, 108 s), and the absolute thresholds of §9,
taken from M1 to M9, do not apply to it. Relative conditions are what
these gates can check.

Runs: step 1's pair once with every phase (A, B, C); the other trees
once with phases B (every query) and C (build); phase C three times for
every tree (c0 and c1 included); Q2 as a new query three times on c1, s3
and s4. Times are medians, counts are the largest of the runs.

## Step 1, re-run once

Query rows: one run each (`gate.py`, thresholds unchanged).

| condition | candidate | control | threshold | result |
|---|---|---|---|---|
| Q1 new query: keys | 7194 (7194) | 16281 | 7000 | FAIL |
| Q1 new query: resolves | 14388 (14388) | 32562 | 14000 | FAIL |
| Q1 new query: wall s (median) | 4.89 (4.89) | 9.1 | 2.5 | FAIL |
| Q1 after the edit: keys | 7197 (7197) | 16284 | 7200 | PASS |
| Q1 after the edit: resolves | 14510 (14510) | 32710 | 14500 | FAIL |
| Q1 after the edit: wall s (median) | 4.5 (4.5) | 7.76 | 2.8 | FAIL |
| Q1 after the edit: tag writes | 67 (67) | 80 | 210 | PASS |
| QU new query: keys | 8163 (8163) | 22915 | 8300 | PASS |
| QU new query: wall s (median) | 5.33 (5.33) | 11.37 | 3.5 | FAIL |
| Q3 new query: keys | 7173 (7173) | 16252 | 7000 | FAIL |
| Q2 new query: wall s (median) | 5.34 (5.34) | 12.39 | 3.5 | FAIL |
| Q4 new query: keys | 1292 (1292) | 1285 | 1060 | FAIL |
| Q1 after a build: ComputeValue calls | 3088 (3088) | 11741 | 2000 | FAIL |
| Q1 after a build: tag writes | 3333 (3333) | 11918 | 4500 | PASS |
| Q1 after a build: wall s (median) | 8.78 (8.78) | 16.38 | 5 | FAIL |
| Q1 cold: wall s (median) | 168.98 (168.98) | 164.36 | 144 | FAIL |
| Q1 cold: builder CPU s (median) | 52.39 (52.39) | 51.7 | 45.5 | FAIL |
| Q1 cold: tag writes | 24328 (24328) | 43115 | 41904 | PASS |
| Repeat: resolves | 14380 (14380) | 32554 | 1 | FAIL |
| No Target/TargetDirectDependencies key from any query | none |  | 0 | PASS |
| Q1 (implicit) after QU (not): tables computed, run 1 | 121 |  | = 121 | PASS |

The query rows that fail on an absolute threshold improve on the
control by about the same factor as on `wip` (keys and resolves of Q1,
QU, Q3 and Q2 as new queries: 44% of the control's; wall 47% to 54%).
"Repeat: 1 resolve" and "no-op build at 1 resolve" need the frontier
work, which this base does not have; the control misses them by more.
Q1 cold does not improve, as on `wip`: it is dominated by fetching and
loading.

Build gate, three runs each:

| c1 vs c0 | candidate | control | limit | result |
|---|---|---|---|---|
| C.build.cold wall (n=3/3) | 653.11 | 637.16 | <= 701.88 | PASS |
| C.build.cold builder CPU (n=3/3) | 315.77 | 312.84 | <= 345.12 | PASS |
| C.build.cold frontend CPU (n=3/3) | 472.38 | 464.50 | <= 511.95 | PASS |
| C.build.cold shards CPU (n=3/3) | 743.04 | 735.94 | <= 810.53 | PASS |
| C.build.cold worker+runner CPU (n=3/3) | 633.63 | 612.69 | <= 674.96 | PASS |
| C.build.cold keys (n=3/3) | 200760.00 | 201534.00 | 200526..202542 | PASS |
| C.build.cold resolves (n=3/3) | 403546.00 | 405094.00 | 403069..407119 | PASS |
| C.build.cold tag writes (n=3/3) | 464980.00 | 467190.00 | 464854..469526 | PASS |
| C.build.noop wall (n=3/3) | 110.49 | 106.94 | <= 113.29 | PASS |
| C.build.noop builder CPU (n=3/3) | 74.74 | 73.65 | <= 78.33 | PASS |
| C.build.noop frontend CPU (n=3/3) | 144.29 | 140.78 | <= 148.82 | PASS |
| C.build.noop shards CPU (n=3/3) | 168.39 | 163.25 | <= 172.41 | PASS |
| C.build.noop worker+runner CPU (n=3/3) | 0.07 | 0.07 | <= 1.07 | PASS |
| C.build.noop keys (n=3/3) | 184617.00 | 185390.00 | 184463..186317 | PASS |
| C.build.noop resolves (n=3/3) | 369234.00 | 370780.00 | 368926..372634 | PASS |
| C.build.noop tag writes (n=3/3) | 0.00 | 0.00 | 0..0 | PASS |
| C.build.edit wall (n=3/3) | 89.38 | 86.70 | <= 92.04 | PASS |
| C.build.edit builder CPU (n=3/3) | 58.21 | 59.34 | <= 63.31 | PASS |
| C.build.edit frontend CPU (n=3/3) | 117.00 | 116.45 | <= 123.27 | PASS |
| C.build.edit shards CPU (n=3/3) | 138.09 | 136.77 | <= 144.61 | PASS |
| C.build.edit worker+runner CPU (n=3/3) | 0.19 | 0.20 | <= 1.21 | PASS |
| C.build.edit keys (n=3/3) | 184624.00 | 185397.00 | 184470..186324 | PASS |
| C.build.edit resolves (n=3/3) | 369488.00 | 371034.00 | 369179..372889 | PASS |
| C.build.edit tag writes (n=3/3) | 129.00 | 129.00 | 128..130 | PASS |

0 failed

## Step 2: allpaths, somepath, same_pkg_direct_rdeps

| condition | result | |
|---|---|---|
| `allpaths(//cmd/bb_storage, //pkg/blobstore:blobstore)` = `rdeps(deps(a), b)` | equal (16 targets) | PASS |
| `allpaths(//cmd/bb_storage, //pkg/util:util)` = `rdeps(deps(a), b)` | equal (39 targets) | PASS |
| `allpaths` = Bazel 9.3.3 (first pair) | equal | |
| `somepath` equal over 10 runs (each a new query) | 10 identical outputs | PASS |
| `allpaths` as a new query: keys at most `deps(a)` + 50 | 7,160 vs 7,439 + 50 | PASS |
| `somepath` as a new query: keys at most `deps(a)` + 50 | 1,308 vs 7,439 + 50 | PASS |
| `same_pkg_direct_rdeps(//pkg/util:util)` as a new query: keys at most `deps(x)` + 50 | 1,188 vs 2,573 + 50 | PASS |
| Output of every query of phase B identical to c1's (44 runs) | identical | PASS |

Build gate:

| s2 vs c1 | candidate | control | limit | result |
|---|---|---|---|---|
| C.build.cold wall (n=3/3) | 693.34 | 653.11 | <= 719.42 | PASS |
| C.build.cold builder CPU (n=3/3) | 308.88 | 315.77 | <= 348.35 | PASS |
| C.build.cold frontend CPU (n=3/3) | 467.53 | 472.38 | <= 520.62 | PASS |
| C.build.cold shards CPU (n=3/3) | 741.07 | 743.04 | <= 818.34 | PASS |
| C.build.cold worker+runner CPU (n=3/3) | 669.26 | 633.63 | <= 697.99 | PASS |
| C.build.cold keys (n=3/3) | 200760.00 | 200760.00 | 199756..201764 | PASS |
| C.build.cold resolves (n=3/3) | 403546.00 | 403546.00 | 401528..405564 | PASS |
| C.build.cold tag writes (n=3/3) | 464980.00 | 464980.00 | 462655..467305 | PASS |
| C.build.noop wall (n=3/3) | 121.89 | 110.49 | <= 117.01 | FAIL |
| C.build.noop builder CPU (n=3/3) | 77.08 | 74.74 | <= 79.48 | PASS |
| C.build.noop frontend CPU (n=3/3) | 148.77 | 144.29 | <= 152.50 | PASS |
| C.build.noop shards CPU (n=3/3) | 173.59 | 168.39 | <= 177.81 | PASS |
| C.build.noop worker+runner CPU (n=3/3) | 0.18 | 0.07 | <= 1.07 | PASS |
| C.build.noop keys (n=3/3) | 184617.00 | 184617.00 | 183694..185540 | PASS |
| C.build.noop resolves (n=3/3) | 369234.00 | 369234.00 | 367388..371080 | PASS |
| C.build.noop tag writes (n=3/3) | 0.00 | 0.00 | 0..0 | PASS |
| C.build.edit wall (n=3/3) | 87.54 | 89.38 | <= 94.85 | PASS |
| C.build.edit builder CPU (n=3/3) | 57.79 | 58.21 | <= 62.12 | PASS |
| C.build.edit frontend CPU (n=3/3) | 115.39 | 117.00 | <= 123.85 | PASS |
| C.build.edit shards CPU (n=3/3) | 136.34 | 138.09 | <= 145.99 | PASS |
| C.build.edit worker+runner CPU (n=3/3) | 0.25 | 0.19 | <= 1.20 | PASS |
| C.build.edit keys (n=3/3) | 184624.00 | 184624.00 | 183701..185547 | PASS |
| C.build.edit resolves (n=3/3) | 369488.00 | 369488.00 | 367641..371335 | PASS |
| C.build.edit tag writes (n=3/3) | 129.00 | 129.00 | 128..130 | PASS |

1 failed

## Step 3: loadfiles, buildfiles

| target | `loadfiles` vs Bazel 9.3.3 | `buildfiles` vs Bazel 9.3.3 |
|---|---|---|
| `//cmd/bb_storage` | equal (201) | 248 vs 249 |
| `//pkg/blobstore:blobstore` | equal (93) | 117 vs 118 |
| `//pkg/util:util` | equal (93) | 117 vs 118 |

- **First run: FAIL (correctness).** `buildfiles()` failed on all three
  targets: "package `@@bazel_tools+//tools/build_defs/repo` does not
  have a BUILD file". The `.bzl` files that bb-storage loads from that
  directory exist in Bonanza's embedded `bazel_tools`, but the directory
  has no BUILD file. Fixed in the step-3 commit: the BUILD files of the
  packages of loaded `.bzl` files skip directories without one (unlike
  Bazel, which requires the package to exist). Unit test extended.
- **With the fix:** the only difference is
  `@@bazel_tools+//tools/build_defs/repo:BUILD`, which Bazel's
  `bazel_tools` has and Bonanza's embedded `bazel_tools` does not. This
  is a difference between the two `bazel_tools`, not in the query.
- New unit types: none (`FileTransitiveLoads` is an ordinary key).
- Output of every query of phase B identical to s2's (44 runs): PASS.

Build gate:

| s3 vs s2 | candidate | control | limit | result |
|---|---|---|---|---|
| C.build.cold wall (n=3/3) | 647.56 | 693.34 | <= 763.67 | PASS |
| C.build.cold builder CPU (n=3/3) | 299.78 | 308.88 | <= 340.77 | PASS |
| C.build.cold frontend CPU (n=3/3) | 449.25 | 467.53 | <= 515.28 | PASS |
| C.build.cold shards CPU (n=3/3) | 714.05 | 741.07 | <= 816.18 | PASS |
| C.build.cold worker+runner CPU (n=3/3) | 609.89 | 669.26 | <= 737.19 | PASS |
| C.build.cold keys (n=3/3) | 200760.00 | 200760.00 | 199756..201764 | PASS |
| C.build.cold resolves (n=3/3) | 403546.00 | 403546.00 | 401528..405564 | PASS |
| C.build.cold tag writes (n=3/3) | 464980.00 | 464980.00 | 462655..467305 | PASS |
| C.build.noop wall (n=3/3) | 121.44 | 121.89 | <= 128.98 | PASS |
| C.build.noop builder CPU (n=3/3) | 76.91 | 77.08 | <= 81.93 | PASS |
| C.build.noop frontend CPU (n=3/3) | 147.75 | 148.77 | <= 157.21 | PASS |
| C.build.noop shards CPU (n=3/3) | 176.33 | 173.59 | <= 183.27 | PASS |
| C.build.noop worker+runner CPU (n=3/3) | 0.09 | 0.18 | <= 1.19 | PASS |
| C.build.noop keys (n=3/3) | 184617.00 | 184617.00 | 183694..185540 | PASS |
| C.build.noop resolves (n=3/3) | 369234.00 | 369234.00 | 367388..371080 | PASS |
| C.build.noop tag writes (n=3/3) | 0.00 | 0.00 | 0..0 | PASS |
| C.build.edit wall (n=3/3) | 95.77 | 87.54 | <= 92.92 | FAIL |
| C.build.edit builder CPU (n=3/3) | 64.95 | 57.79 | <= 61.68 | FAIL |
| C.build.edit frontend CPU (n=3/3) | 129.38 | 115.39 | <= 122.16 | FAIL |
| C.build.edit shards CPU (n=3/3) | 152.92 | 136.34 | <= 144.16 | FAIL |
| C.build.edit worker+runner CPU (n=3/3) | 0.37 | 0.25 | <= 1.26 | PASS |
| C.build.edit keys (n=3/3) | 184624.00 | 184624.00 | 183701..185547 | PASS |
| C.build.edit resolves (n=3/3) | 369488.00 | 369488.00 | 367641..371335 | PASS |
| C.build.edit tag writes (n=3/3) | 129.00 | 129.00 | 128..130 | PASS |

4 failed

## Step 4: reverse index

Condition for building it, Q2 as a new query: `QueryExpansion` function
time as a share of builder CPU. On `wip` (`f08678b`, step 1's
candidate runs of the first section) it was 22%, 26% and 21%, so step 4
was built. **On main + #92 it is 15.7%** (0.62 s of 3.95 s, median of 3
runs), below the 20% of the condition.

| Q2 as a new query (3 runs) | c1 (step 1) | s3 | s4 (step 4) | limit | result |
|---|---|---|---|---|---|
| `QueryExpansion` function time s (median) | 0.62 | 0.62 | 0.008 | 0.155 | PASS |
| `QueryReverseDependencies` function time s | — | — | 0.70 | | |
| keys | 8,104 | 8,104 | 8,105 | 8,114 | PASS |
| resolves | 16,208 | 16,208 | 16,210 | 16,218 | PASS |
| wall s (median) | 6.10 | 5.91 | 6.88 | | |
| builder CPU s (median) | 3.95 | 3.94 | 4.61 | | |

The gate passes as written, but the work moves rather than shrinks: in
a new query the index of the universe is built first (0.70 s), and the
query is 0.8 s slower in wall time and 17% higher in builder CPU. The
index only pays off when queries share a universe. Output of every
query of phase B identical to s3's (44 runs): PASS.

Build gate:

| s4 vs s3 | candidate | control | limit | result |
|---|---|---|---|---|
| C.build.cold wall (n=3/3) | 667.93 | 647.56 | <= 713.32 | PASS |
| C.build.cold builder CPU (n=3/3) | 319.67 | 299.78 | <= 330.76 | PASS |
| C.build.cold frontend CPU (n=3/3) | 484.54 | 449.25 | <= 495.18 | PASS |
| C.build.cold shards CPU (n=3/3) | 765.98 | 714.05 | <= 786.46 | PASS |
| C.build.cold worker+runner CPU (n=3/3) | 649.41 | 609.89 | <= 671.88 | PASS |
| C.build.cold keys (n=3/3) | 200760.00 | 200760.00 | 199756..201764 | PASS |
| C.build.cold resolves (n=3/3) | 403546.00 | 403546.00 | 401528..405564 | PASS |
| C.build.cold tag writes (n=3/3) | 464980.00 | 464980.00 | 462655..467305 | PASS |
| C.build.noop wall (n=3/3) | 107.26 | 121.44 | <= 128.51 | PASS |
| C.build.noop builder CPU (n=3/3) | 72.24 | 76.91 | <= 81.76 | PASS |
| C.build.noop frontend CPU (n=3/3) | 139.84 | 147.75 | <= 156.14 | PASS |
| C.build.noop shards CPU (n=3/3) | 163.37 | 176.33 | <= 186.15 | PASS |
| C.build.noop worker+runner CPU (n=3/3) | 0.11 | 0.09 | <= 1.09 | PASS |
| C.build.noop keys (n=3/3) | 184617.00 | 184617.00 | 183694..185540 | PASS |
| C.build.noop resolves (n=3/3) | 369234.00 | 369234.00 | 367388..371080 | PASS |
| C.build.noop tag writes (n=3/3) | 0.00 | 0.00 | 0..0 | PASS |
| C.build.edit wall (n=3/3) | 93.09 | 95.77 | <= 101.56 | PASS |
| C.build.edit builder CPU (n=3/3) | 62.02 | 64.95 | <= 69.20 | PASS |
| C.build.edit frontend CPU (n=3/3) | 123.94 | 129.38 | <= 136.85 | PASS |
| C.build.edit shards CPU (n=3/3) | 147.27 | 152.92 | <= 161.57 | PASS |
| C.build.edit worker+runner CPU (n=3/3) | 0.20 | 0.37 | <= 1.39 | PASS |
| C.build.edit keys (n=3/3) | 184624.00 | 184624.00 | 183701..185547 | PASS |
| C.build.edit resolves (n=3/3) | 369488.00 | 369488.00 | 367641..371335 | PASS |
| C.build.edit tag writes (n=3/3) | 129.00 | 129.00 | 128..130 | PASS |

0 failed

## Step 5: not built

Step 0 found at most 18% of warm wall time after the expansion is done,
below the 30% of the condition.

## Step 6: --order_output, proto output

| condition | result | |
|---|---|---|
| `--order_output=full` of Q1 equal over 10 runs (each a new query) | 10 identical outputs, same 5,055 labels as `--output=label` | PASS |
| Equal to Bazel 9.3.3 `--order_output=full`, Q1 with `--noimplicit_deps` | 4,700 lines equal in order, after removing `@@bazel_tools+//command_line_option:enable_runfiles` (Bonanza only, see below) | PASS |
| Equal to Bazel 9.3.3 `--order_output=full`, Q1 with implicit deps | the label sets differ (7 only in Bonanza, 14 only in Bazel), so the orders differ | FAIL, not caused by step 6 |
| Equal to Bazel 9.3.3, cycle graph: `deps(//qmcycle:a)`, `deps(//qmcycle/...)` | equal in order (7 and 8 lines) | PASS |
| `somepath` in path order by default, = Bazel | equal in order (bb-storage and cycle graph) | PASS |
| `streamed_proto` parses with Bazel 9.3.3's `build.proto` | 5,055 targets, all initialized, names = `--output=label` | PASS |
| `proto` parses with Bazel 9.3.3's `build.proto` | same | PASS |
| Output of every query of phase B identical to s4's (44 runs) | identical | PASS |

- Labels were compared after making them canonical on both sides
  (Bazel with `--consistent_labels`): Bonanza names repos of module
  extensions with a hash of the extension (`gazelle++uqlklj+go_deps+x`,
  Bazel `gazelle++go_deps+x`), repos of `use_repo_rule()`
  `<module>+++<name>` (Bazel `<module>++http_archive+<name>`), and
  `bazel_tools` and `platforms` with a trailing `+`.
- The implicit-deps difference predates step 6: Bonanza's implicit
  dependencies include `//command_line_option:` flags, `fragments` and
  `host_xcodes` targets; Bazel's include toolchain types. Step 1's output
  of Q1 is the same as before step 1.
- Bazel needed `--override_module=cel-spec=/root/deps/cel-spec`
  (v0.25.3 for v0.25.1): its archive is not in the distdir and the
  network refuses it. No `cel-spec` target is in Q1.

Build gate:

| s6 vs s4 | candidate | control | limit | result |
|---|---|---|---|---|
| C.build.cold wall (n=3/3) | 680.47 | 667.93 | <= 735.72 | PASS |
| C.build.cold builder CPU (n=3/3) | 327.63 | 319.67 | <= 352.64 | PASS |
| C.build.cold frontend CPU (n=3/3) | 493.12 | 484.54 | <= 533.99 | PASS |
| C.build.cold shards CPU (n=3/3) | 781.81 | 765.98 | <= 843.58 | PASS |
| C.build.cold worker+runner CPU (n=3/3) | 663.15 | 649.41 | <= 715.35 | PASS |
| C.build.cold keys (n=3/3) | 200760.00 | 200760.00 | 199756..201764 | PASS |
| C.build.cold resolves (n=3/3) | 403546.00 | 403546.00 | 401528..405564 | PASS |
| C.build.cold tag writes (n=3/3) | 464980.00 | 464980.00 | 462655..467305 | PASS |
| C.build.noop wall (n=3/3) | 116.44 | 107.26 | <= 113.62 | FAIL |
| C.build.noop builder CPU (n=3/3) | 77.06 | 72.24 | <= 76.85 | FAIL |
| C.build.noop frontend CPU (n=3/3) | 147.78 | 139.84 | <= 147.83 | PASS |
| C.build.noop shards CPU (n=3/3) | 174.39 | 163.37 | <= 172.54 | FAIL |
| C.build.noop worker+runner CPU (n=3/3) | 0.07 | 0.11 | <= 1.12 | PASS |
| C.build.noop keys (n=3/3) | 184617.00 | 184617.00 | 183694..185540 | PASS |
| C.build.noop resolves (n=3/3) | 369234.00 | 369234.00 | 367388..371080 | PASS |
| C.build.noop tag writes (n=3/3) | 0.00 | 0.00 | 0..0 | PASS |
| C.build.edit wall (n=3/3) | 100.69 | 93.09 | <= 98.74 | FAIL |
| C.build.edit builder CPU (n=3/3) | 67.98 | 62.02 | <= 66.12 | FAIL |
| C.build.edit frontend CPU (n=3/3) | 135.53 | 123.94 | <= 131.14 | FAIL |
| C.build.edit shards CPU (n=3/3) | 162.23 | 147.27 | <= 155.63 | FAIL |
| C.build.edit worker+runner CPU (n=3/3) | 0.22 | 0.20 | <= 1.21 | PASS |
| C.build.edit keys (n=3/3) | 184624.00 | 184624.00 | 183701..185547 | PASS |
| C.build.edit resolves (n=3/3) | 369488.00 | 369488.00 | 367641..371335 | PASS |
| C.build.edit tag writes (n=3/3) | 129.00 | 129.00 | 128..130 | PASS |

7 failed

## Diagnosis of the failed build-gate rows

Steps 2 to 6 change no key that a build evaluates: keys, resolves and tag
writes of every build are identical from c1 to s6 (184,617 keys for a
no-op build). The rows that fail are wall and CPU of the no-op and edit
builds, and the spread within one tree is larger than the differences
between trees:

| tree | no-op wall s (runs 1, 2, 3) | edit wall s (runs 1, 2, 3) |
|---|---|---|
| c0 | 117.7, 106.8, 106.9 | 86.7, 88.4, 83.8 |
| c1 | 119.4, 110.5, 108.4 | 102.7, 89.4, 86.4 |
| s2 | 146.9, 121.9, 117.3 | 100.5, 87.5, 85.5 |
| s3 | 119.8, 121.4, 145.9 | 86.7, 95.8, 123.4 |
| s4 | 130.8, 106.8, 107.3 | 110.3, 84.6, 93.1 |
| s6 | 108.7, 116.4, 117.1 | 86.1, 101.2, 100.7 |

s4 contains all of s3's code and passes against it, and s3 fails
against s2. With three runs, the `x 1.05 + 1` limit is below this
machine's noise for builds of 85 to 150 s. Recorded as FAIL, diagnosed as
noise; not a reason to change the threshold.
