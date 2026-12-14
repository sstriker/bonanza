# Query tables: results of steps 0 and 1 (2026-12-14)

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
