# Query scale: results of step 7 (2026-12-15)

MEASUREMENT ONLY. Step 7 of `docs/query-design.md` §9 (branch
`sstriker/20261212-query-design`): `deps` and `rdeps` over the top-level
targets of generated workspaces at N = 10^5, 3×10^5 and 10^6 targets, with
the code of step 1, and the decision on step 8.

The measured tree is upstream `main` (`34b0c6cd`) with the four commits of
bonanzabuild/bonanza#92 (`eab862ef..1f49d864`), then step 1
(`34b0c6cd..511c369f`), then the measurement-only commits. A first series
on the same tree without #92 is kept in the appendix, labelled as such.

## Result

At N = 10^6 as a new query on a warm tree, median of 6 runs per template:

| condition of §9 step 7 | `bbs` | `bon` | threshold | holds? |
|---|---|---|---|---|
| `deps` key's share of builder CPU (CPU profile) | **30.05%** (26.8 to 30.2) | **33.3%** (29.2 to 34.0) | > 30% | `bon`: yes (5 of 6 runs). `bbs`: at the threshold (4 of 6 runs above) |
| `deps` key's time in its function (`ComputeValue`) | 29.5 s | 20.4 s | > 60 s | no |
| builder heap for the query (peak above its start) | 0.44 GB (at most 0.82) | 0.19 GB (at most 0.46) | > 4 GiB | no |

**The condition for closure nodes (QD1 to QD3) holds**, on its first clause
only: clearly on `bon`, and within noise of the threshold on `bbs`. Applied
literally, step 8 is in the plan. The condition for the tier (QD4) can only
be evaluated once closure nodes exist: it is about the share of closure
keys among the keys a new query reaches.

Before step 8 is started, three things should be weighed (see "What the
numbers say" below):

1. **The share does not grow with N.** On #92 it is 30 to 34% from 10^5
   to 10^6 on both templates, and 27.5% on one stratum of `bbs`. On real
   bb-storage with the same tree it is 19% (function time over builder
   CPU). The clause measures a constant factor of the search over tables,
   not growth.
2. **The `deps` key spends its CPU on the restarts of the search.** It
   restarts once per level (16 times for 17 levels, at every N), and each
   restart decodes the tables of every earlier level again. That is the
   depth × size cost that §4.0 says closure nodes remove.
3. **The tier cannot be built on this base.** QD4 and QD18 put the
   `closure` tier in the frontier of the fan-out follow-up, which upstream
   `main` does not have. Closure nodes as ordinary keys (QD1 to QD3) can be
   built on it. Step 8's gate also needs the height guard fixed from a
   deeper repository (QD20) and the fan-out review's tests P1, P2, P8 and
   P13, neither of which this base offers.

## Setup

| item | value |
|---|---|
| machine | 4 vCPU, 15 GB RAM, 60 GB free disk, Linux 6.18; cluster and client on one machine |
| Bonanza | upstream `main` `34b0c6cd` + #92 (`eab862ef..1f49d864`) + step 1 (`sstriker/20261214-query-tables`, `34b0c6cd..511c369f`) + the measurement-only commits of this branch; Bazel 9.3.3 with the distdir of `claude/refgraph-tools` |
| cluster | `//deployments/demo`: 1 builder, scheduler, fetcher, worker + bb_runner, frontend, 4 shards × 2 replicas |
| templates | `bbs` (bb-storage, recorded) and `bon` (Bonanza's own build, recorded) from `generator/lib/` on `sstriker/20261213-graph-generator` (`16e16e88`) |
| scripts | `tools/query-measurements/`: `wsgen.py`, `scale.sh`, `qrun.py`, `analyze.py`, `scale_table.py`, `profile_share.py`. Per-run summaries are in `tools/query-measurements/step7/` (`repeats/` holds the repeated new queries, and `no-pr92/` the series without #92; `bbsreal.json` is real bb-storage) |

#92 conflicts with upstream `main` in one place. `main` renamed
`ModuleWithLocalOverrideRootDirectory` to `ModuleWithLocalOverride` in
`computer.json`; #92's "Remove isLookup from computer definitions" removes
`isLookup` from the old entry. The resolution keeps `main`'s entry and
drops its `isLookup`, as #92 does for every other entry. Step 1 and the
measurement commits applied without conflicts.

Measurement-only commits on this branch:

- the counters of ComputeValue calls per key type and outcome, and of keys
  created per type, ported from `3094e9a3`. Upstream `main` has no
  evaluator statistics, so the counter of keys created is added as well.
- a log line per restart of the `deps` search;
- diagnostics servers on the storage shards;
- the scripts.

### The workspace generator

`wsgen.py` writes a workspace from a template, as §5.4 asks:

- **One package per `Package` key and one target per `Target` key**, with
  the edges between targets that the template holds. A `ConfiguredTarget`
  belongs to the `Target` it reads that the fewest `ConfiguredTarget`s read
  (1,549 of bb-storage's read two: their own and, for example, a platform).
  Its target depends on every `Target` its `VisibleTarget` keys point to,
  directly or through a `Select`. Edges through `TargetProviders` alone are
  not followed: they include toolchain resolution, which a query does not
  follow. With them, the closure of bb-storage's top-level targets has
  10,904 labels instead of 4,556 (the Go SDK's file groups included).
- **Strata.** The template's shared tier (`gen.py`'s split) is written once
  under `//x/`, the project tier once per stratum under `//s<k>/`. No
  coupling between strata (`--mix 0`, `gen.py`'s default).
- **Rules.** A target with dependencies is a rule `n` of `//rules:defs.bzl`
  (no actions, one `label_list` attribute); a target without dependencies is
  a source file, declared with `exports_files()`. External repositories of
  the template become packages of the main repository: the workspace has no
  module dependencies, so cold runs fetch nothing.
- **Sizes.** N counts all targets in the workspace; `deps` of the top-level
  targets reaches about 28% of them (the template's other targets were
  loaded by the build, not depended on).

| workspace | strata | N targets | packages | rules | `deps(T)` labels | N' | E | levels |
|---|---|---|---|---|---|---|---|---|
| `bbs`, 1 stratum (self-check) | 1 | 21,120 | 1,000 | 4,814 | 4,564 | 960 | 11,583 | 17 |
| `bbs`, 10^5 | 6 | 100,045 | 5,325 | 10,354 | 27,224 | | | 17 |
| `bon`, 10^5 | 6 | 94,613 | 3,629 | 10,112 | 19,706 | | | 16 |
| `bbs`, 3×10^5 | 19 | 305,250 | 16,570 | 24,758 | 86,140 | | | 17 |
| `bbs`, 10^6 | 63 | 999,790 | 54,630 | 73,510 | 285,548 | 59,364 | 725,575 | 17 |
| `bon`, 10^6 | 68 | 1,003,099 | 39,713 | 65,292 | 221,516 | 43,087 | 521,202 | 16 |

T is the top-level targets of every stratum (the project-tier targets the
template's `BuildResult` depends on, 4 per stratum); x, the target of
`rdeps(T, x)` and of the edit, is the stratum 0 copy of the rule most rules
of the closure depend on directly.

### Check of the generator (§5.4)

| | one stratum of `bbs` | real bb-storage, same tree | criterion | |
|---|---|---|---|---|
| labels of Q1 | 4,564 | 5,055 | 4,550 to 5,055 | pass |
| restarts of the `deps` key | 16 | 16 | 20 ± 2 | fails as written |
| levels of the search | 17 | 17 | | equal |
| N', E | 960, 11,583 | 1,312, 20,302 | | lower |

The criterion of 20 restarts came from the code before step 1, where the
search restarted per level on two key types. With step 1's code, real
bb-storage restarts 16 times (with and without #92), as the generated
workspace does, and both have 17 levels. The numbers are used on that
basis.

The generated graph has 43% fewer edges. The template holds the configured
graph of one build, so the `select()` branches that build did not take,
and edges a query follows but a build does not, are missing. §5.4 expected
about 5%.

Real bb-storage (`deps(//cmd/bb_storage)`) on the same tree: cold 186.9 s,
as a new query 6.84 s, with the `deps` key at 0.85 s of 4.5 s builder CPU.

### Runs

`scale.sh` per workspace: phase A on a fresh cluster: `deps(T)` cold,
`deps(T)` again, `deps(T - //zz:a)` as a new query (with a CPU profile of
the builder), `rdeps(T, x)` as a new query, an edit of x's `BUILD` file
(`tags = ["qm-edit"]` added to x), `deps(T)` and `rdeps(T, x)` after the
edit. Phase B on a fresh cluster: `rdeps(T, x)` cold. One run per cell,
except the new query at 10^6. That was repeated 5 more times per template
on a fresh cluster after a cold `deps(T)`, as `deps(T - //zz:<b..f>)`, each
with a profile. The cold runs of `deps` and `rdeps` in phases A and B do
the same loading work and agree within 1% (`bbs`) and 2% (`bon`) at 10^6.

- **QE s**: wall time in `ComputeValue()` of `QueryExpansion` keys, all
  calls (the `deps` key and the few small keys of its operand).
- **QE share (profile)**: cumulative samples under
  `ComputeQueryExpansionValue` over all samples of a CPU profile of the
  builder taken during the new query, nothing else running.
- **deps restarts**: restarts of the `deps` search (log line per
  `ErrMissingDependency`).
- **heap**: builder `go_memstats_heap_alloc_bytes`, sampled every 0.25 s:
  peak minus the value at the start of the run.
- **resolves** and **tag writes** as in `docs/query-measurements.md`.

## Results

| workspace | run | wall s | results | builder CPU s | QE s | QE s / builder CPU | deps restarts | keys | `Package` keys | `PackageDependencies` keys | resolves | tag writes | heap above start GB |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| `bbs` ×1 | deps cold | 10.51 | 4,564 | 6.5 | 1.11 | 0.17 | 16 | 3,560 | 815 | 815 | 7,278 | 8,121 | 0.03 |
|  | deps again | 2.55 | 4,564 | 1.4 | 0 |  | 0 | 3,135 | 814 | 815 | 6,270 | 0 | 0.01 |
|  | deps new query | 2.81 | 4,564 | 1.7 | 0.44 | 0.25 | 16 | 3,141 | 815 | 815 | 6,282 | 15 | 0.01 |
|  | rdeps new query | 2.68 | 374 | 1.7 | 0.47 | 0.27 | 16 | 3,127 | 814 | 815 | 6,254 | 8 | 0.01 |
|  | deps after edit | 3.15 | 4,564 | 2.0 | 0 |  | 0 | 3,136 | 814 | 815 | 7,932 | 831 | 0.01 |
|  | rdeps after edit | 1.82 | 374 | 0.9 | 0 |  | 0 | 3,127 | 814 | 815 | 6,256 | 1 | 0.01 |
|  | rdeps cold | 9.51 | 374 | 5.5 | 0.98 | 0.18 | 16 | 3,552 | 815 | 815 | 7,262 | 8,105 | 0.03 |
| `bbs` 10^5 | deps cold | 38.71 | 27,224 | 25.5 | 5.35 | 0.21 | 16 | 19,779 | 4,850 | 4,850 | 39,716 | 44,594 | 0.16 |
|  | deps again | 12.52 | 27,224 | 6.8 | 0 |  | 0 | 17,357 | 4,849 | 4,850 | 34,714 | 0 | 0.01 |
|  | deps new query | 13.08 | 27,224 | 8.8 | 2.68 | 0.30 | 16 | 17,363 | 4,850 | 4,850 | 34,726 | 15 | 0.02 |
|  | rdeps new query | 13.42 | 374 | 8.5 | 2.60 | 0.30 | 16 | 17,295 | 4,849 | 4,850 | 34,590 | 9 | 0.05 |
|  | deps after edit | 11.34 | 27,224 | 6.8 | 0 |  | 0 | 17,358 | 4,849 | 4,850 | 36,386 | 836 | 0.04 |
|  | rdeps after edit | 10.85 | 374 | 5.7 | 0 |  | 0 | 17,294 | 4,849 | 4,850 | 34,590 | 1 | 0.03 |
|  | rdeps cold | 41.81 | 374 | 27.6 | 5.76 | 0.21 | 16 | 19,717 | 4,850 | 4,850 | 39,592 | 44,471 | 0.15 |
| `bon` 10^5 | deps cold | 23.20 | 19,706 | 14.5 | 3.46 | 0.24 | 15 | 12,005 | 2,911 | 2,911 | 24,168 | 27,107 | 0.11 |
|  | deps again | 6.65 | 19,706 | 3.5 | 0 |  | 0 | 10,544 | 2,910 | 2,911 | 21,088 | 0 | 0.00 |
|  | deps new query | 7.86 | 19,706 | 5.0 | 1.72 | 0.34 | 15 | 10,550 | 2,911 | 2,911 | 21,100 | 15 | 0.01 |
|  | rdeps new query | 8.92 | 166 | 5.9 | 1.99 | 0.34 | 15 | 10,499 | 2,910 | 2,911 | 20,998 | 6 | 0.04 |
|  | deps after edit | 7.89 | 19,706 | 4.7 | 0 |  | 0 | 10,546 | 2,910 | 2,911 | 22,194 | 552 | 0.04 |
|  | rdeps after edit | 6.53 | 166 | 3.3 | 0 |  | 0 | 10,499 | 2,910 | 2,911 | 21,000 | 1 | 0.02 |
|  | rdeps cold | 26.77 | 166 | 18.1 | 4.10 | 0.23 | 15 | 11,960 | 2,911 | 2,911 | 24,078 | 27,017 | 0.10 |
| `bbs` 3×10^5 | deps cold | 132.57 | 86,140 | 94.1 | 17.58 | 0.19 | 16 | 61,962 | 15,341 | 15,341 | 124,082 | 139,451 | 0.52 |
|  | deps again | 34.28 | 86,140 | 20.1 | 0 |  | 0 | 54,354 | 15,340 | 15,341 | 108,708 | 0 | 0.07 |
|  | deps new query | 38.02 | 86,140 | 27.1 | 8.46 | 0.31 | 16 | 54,360 | 15,341 | 15,341 | 108,720 | 15 | 0.03 |
|  | rdeps new query | 38.59 | 374 | 27.2 | 8.57 | 0.31 | 16 | 54,138 | 15,340 | 15,341 | 108,276 | 8 | 0.03 |
|  | deps after edit | 34.28 | 86,140 | 20.5 | 0 |  | 0 | 54,355 | 15,340 | 15,341 | 110,406 | 849 | 0.04 |
|  | rdeps after edit | 34.08 | 374 | 19.1 | 0 |  | 0 | 54,138 | 15,340 | 15,341 | 108,278 | 1 | 0.05 |
|  | rdeps cold | 115.03 | 374 | 83.8 | 18.75 | 0.22 | 16 | 61,746 | 15,341 | 15,341 | 123,650 | 139,019 | 0.52 |
| `bbs` 10^6 | deps cold | 398.79 | 285,548 | 307.7 | 66.17 | 0.22 | 16 | 204,720 | 50,849 | 50,849 | 409,598 | 460,475 | 1.80 |
|  | deps again | 130.58 | 285,548 | 82.2 | 0 |  | 0 | 179,424 | 50,848 | 50,849 | 358,848 | 0 | 1.15 |
|  | **deps new query** | 123.33 | 285,548 | 92.8 | 27.88 | 0.30 | 16 | 179,430 | 50,849 | 50,849 | 358,860 | 15 | 0.82 |
|  | rdeps new query | 133.45 | 374 | 104.4 | 31.79 | 0.30 | 16 | 178,702 | 50,848 | 50,849 | 357,404 | 8 | 0.38 |
|  | deps after edit | 104.43 | 285,548 | 64.9 | 0 |  | 0 | 179,425 | 50,848 | 50,849 | 360,634 | 893 | 0.26 |
|  | rdeps after edit | 98.09 | 374 | 60.0 | 0 |  | 0 | 178,702 | 50,848 | 50,849 | 357,406 | 1 | 0.68 |
|  | rdeps cold | 395.81 | 374 | 304.5 | 66.23 | 0.22 | 16 | 203,998 | 50,849 | 50,849 | 408,154 | 459,031 | 1.71 |
| `bon` 10^6 | deps cold | 257.95 | 221,516 | 187.8 | 46.20 | 0.25 | 15 | 130,876 | 32,423 | 32,423 | 261,910 | 294,361 | 1.16 |
|  | deps again | 75.58 | 221,516 | 46.7 | 0 |  | 0 | 114,567 | 32,422 | 32,423 | 229,134 | 0 | 0.42 |
|  | **deps new query** | 83.69 | 221,516 | 61.4 | 20.43 | 0.33 | 15 | 114,573 | 32,423 | 32,423 | 229,146 | 15 | 0.06 |
|  | rdeps new query | 87.23 | 166 | 65.4 | 22.44 | 0.34 | 15 | 114,009 | 32,422 | 32,423 | 228,018 | 6 | 0.13 |
|  | deps after edit | 68.00 | 221,516 | 40.5 | 0 |  | 0 | 114,569 | 32,422 | 32,423 | 230,364 | 614 | 0.17 |
|  | rdeps after edit | 69.59 | 166 | 40.5 | 0 |  | 0 | 114,009 | 32,422 | 32,423 | 228,020 | 1 | 0.20 |
|  | rdeps cold | 263.48 | 166 | 195.7 | 50.33 | 0.26 | 15 | 130,318 | 32,423 | 32,423 | 260,794 | 293,245 | 1.15 |

Share of builder CPU under `ComputeQueryExpansionValue` in the profile of
the new `deps` query:

| workspace | profile samples s | under `QueryExpansion` s | share |
|---|---|---|---|
| `bbs` ×1 | 1.60 | 0.44 | 27.5% |
| `bbs` 10^5 | 8.38 | 2.55 | 30.4% |
| `bon` 10^5 | 4.82 | 1.66 | 34.4% |
| `bbs` 3×10^5 | 25.79 | 7.99 | 31.0% |
| `bbs` 10^6 | 89.01 | 26.70 | 30.0% |
| `bon` 10^6 | 58.93 | 19.39 | 32.9% |

Repeats of the new query at 10^6 (`deps(T - //zz:<b..f>)`):

| workspace | run | wall s | builder CPU s | QE s | profile share | heap above start GB |
|---|---|---|---|---|---|---|
| `bbs` 10^6 | b | 140.88 | 104.4 | 28.01 | 26.83% | 0.61 |
| | c | 131.05 | 98.6 | 29.86 | 30.10% | 0.44 |
| | d | 134.85 | 101.7 | 30.62 | 30.20% | 0.43 |
| | e | 133.70 | 100.0 | 29.83 | 30.17% | 0.36 |
| | f | 131.22 | 98.1 | 29.16 | 29.73% | 0.24 |
| `bon` 10^6 | b | 93.68 | 69.9 | 20.44 | 29.22% | 0.46 |
| | c | 91.27 | 68.8 | 23.46 | 33.97% | 0.42 |
| | d | 89.48 | 67.4 | 23.09 | 33.80% | 0.17 |
| | e | 84.32 | 61.1 | 19.25 | 31.46% | 0.06 |
| | f | 82.28 | 60.2 | 20.44 | 33.76% | 0.21 |

With phase A's run, these are the 6 runs per template behind the medians
of the Result.

The builder's absolute heap peaked at 2.6 GB at 10^6 (`bbs`, the repeated
query after the cold one). The machine held every run, and nothing failed
for memory or disk: after a cold `deps(T)` and five new queries of `bon` at
10^6, the cluster's state took 2.8 GB of disk.

## What the numbers say

- **Everything is linear in N.** From 10^5 to 10^6 (×10 in N and in labels
  reached, `bbs`), keys and resolves grow ×10.3 to ×10.4, and restarts stay
  at 16. Nothing breaks down at 10^6 on this machine.
- **Where the `deps` key's CPU goes.** These are shares of all builder CPU,
  from repeat c's profile at 10^6 (`bbs`). The key takes 30.1%:
  - 10.4% obtaining table values from the environment and decoding them;
  - 7.1% finding targets in the tables' B-trees;
  - 6.4% turning the dependency strings into canonical labels, with a
    regular expression per label;
  - the rest in maps of seen labels.

  Each of the 16 restarts runs the search from the start, so the tables of
  the first levels are decoded up to 17 times. Signature verification
  (22.7% of builder CPU) happens outside the key, in the lookups of the
  tables.
- **This share is a property of the search, not of N.** The depth fixes the
  number of restarts, and strata do not change the depth, so the repeated
  decoding stays a constant multiple of the work of one pass. A deeper graph
  (more levels) would raise the share; the templates have 16 and 17 levels.
- **Time in the function (29.5 s) and heap (0.44 GB) are far from their
  thresholds** (60 s, 4 GiB). Projected linearly, the function time reaches
  60 s at about 2×10^6 targets.
- **`rdeps` costs the same as `deps`** of its universe, as step 1 intended:
  one search plus the inversion in memory.
- **With #92, an edit is cheap and a repeat is not.** At 10^6 (`bbs`):

  | run | without #92 | with #92 |
  |---|---|---|
  | `deps` after the edit | 460 s | 104 s |
  | repeated query | 60 s | 131 s |
  | new query | 103 s | 123 s |
  | cold | 697 s | 399 s |

  With #92, every warm query looks up all 50,849 `Package` keys and all
  50,849 tables (about 179,000 keys and 359,000 resolves), whether it is a
  repeat, a new query or the first query after an edit. The `QueryResult`
  of a repeat is not found with one resolve on this base (as it was on
  `sstriker/wip`, where step 1 was measured). That difference is of the
  base, not of step 1, and closure nodes would not change it.

## Decision on step 8

Applied literally, the condition for closure nodes holds at N = 10^6 as a
new query on a warm tree. The `deps` key takes a median of 33.3% (`bon`)
and 30.05% (`bbs`) of builder CPU, above 30% on `bon` with margin and on
`bbs` within noise. Its other two clauses do not hold.

- **Closure nodes (QD1 to QD3): in the plan**, by the condition as written.
- **The tier (QD4): not decidable yet.** Its condition is measured with
  nodes. It also depends on the fan-out follow-up's frontier (QD18), which
  is not on this base.

Not covered here:

- the fan-out run of step 9 and §5.4's coordinator-memory condition (no
  `force` mode on this base);
- repetitions of runs other than the new query at 10^6;
- coupling between strata (`--mix`);
- templates other than `bbs` and `bon`. The translated templates have no
  main-repository packages and were not tried.

## Appendix: the same series without #92

Same tree without #92's four commits (upstream `main` `34b0c6cd` + step 1 +
the measurement commits), one run per cell. These numbers are not
representative of the gate's reference base. They are kept because they
show the condition holding with more margin (38 to 42%), and the edit
costing far more.

| workspace | run | wall s | results | builder CPU s | QE s | QE s / builder CPU | deps restarts | keys | `Package` keys | `PackageDependencies` keys | resolves | tag writes | heap above start GB |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| `bbs` ×1 | deps cold | 14.91 | 4,564 | 6.6 | 1.18 | 0.18 | 16 | 3,560 | 815 | 815 | 7,278 | 9,359 | 0.06 |
| | deps again | 1.08 | 4,564 | 0.4 | 0 | | 0 | 1,094 | 265 | 348 | 2,188 | 0 | 0.02 |
| | deps new query | 2.37 | 4,564 | 1.3 | 0.41 | 0.32 | 16 | 1,798 | 409 | 815 | 3,596 | 18 | 0.01 |
| | rdeps new query | 1.90 | 374 | 1.2 | 0.38 | 0.32 | 16 | 1,785 | 409 | 815 | 3,570 | 11 | 0.00 |
| | deps after edit | 7.70 | 4,564 | 4.0 | 0 | | 0 | 3,323 | 766 | 815 | 11,036 | 2,433 | 0.04 |
| | rdeps after edit | 1.39 | 374 | 0.6 | 0 | | 0 | 1,784 | 409 | 815 | 3,572 | 3 | 0.00 |
| | rdeps cold | 12.24 | 374 | 6.1 | 1.02 | 0.17 | 16 | 3,552 | 815 | 815 | 7,262 | 9,344 | 0.07 |
| `bbs` 10^5 | deps cold | 59.85 | 27,224 | 33.1 | 5.76 | 0.17 | 16 | 19,779 | 4,850 | 4,850 | 39,716 | 53,037 | 0.33 |
| | deps again | 6.07 | 27,224 | 2.9 | 0 | | 0 | 6,798 | 1,761 | 2,358 | 13,596 | 0 | 0.02 |
| | deps new query | 9.94 | 27,224 | 6.4 | 2.53 | 0.40 | 16 | 10,243 | 2,412 | 4,850 | 20,486 | 18 | 0.07 |
| | rdeps new query | 11.10 | 374 | 7.3 | 2.90 | 0.40 | 16 | 10,177 | 2,412 | 4,850 | 20,354 | 10 | 0.02 |
| | deps after edit | 38.25 | 27,224 | 17.9 | 0 | | 0 | 18,652 | 4,575 | 4,850 | 58,864 | 11,022 | 0.21 |
| | rdeps after edit | 6.76 | 374 | 3.2 | 0 | | 0 | 10,177 | 2,412 | 4,850 | 20,358 | 3 | 0.18 |
| | rdeps cold | 60.20 | 374 | 33.2 | 6.06 | 0.18 | 16 | 19,717 | 4,850 | 4,850 | 39,592 | 52,913 | 0.34 |
| `bon` 10^5 | deps cold | 30.87 | 19,706 | 18.1 | 4.14 | 0.23 | 15 | 12,005 | 2,911 | 2,911 | 24,168 | 32,186 | 0.18 |
| | deps again | 3.03 | 19,706 | 1.1 | 0 | | 0 | 2,829 | 697 | 840 | 5,658 | 0 | 0.06 |
| | deps new query | 5.84 | 19,706 | 3.8 | 1.57 | 0.42 | 15 | 6,245 | 1,453 | 2,911 | 12,490 | 19 | 0.05 |
| | rdeps new query | 5.86 | 166 | 3.9 | 1.71 | 0.44 | 15 | 6,197 | 1,453 | 2,911 | 12,394 | 8 | 0.02 |
| | deps after edit | 19.56 | 19,706 | 9.7 | 0 | | 0 | 11,286 | 2,747 | 2,911 | 35,520 | 6,662 | 0.11 |
| | rdeps after edit | 4.43 | 166 | 2.0 | 0 | | 0 | 6,197 | 1,453 | 2,911 | 12,398 | 3 | 0.06 |
| | rdeps cold | 28.70 | 166 | 16.3 | 3.80 | 0.23 | 15 | 11,960 | 2,911 | 2,911 | 24,078 | 32,096 | 0.19 |
| `bbs` 3×10^5 | deps cold | 193.46 | 86,140 | 105.2 | 20.11 | 0.19 | 16 | 61,962 | 15,341 | 15,341 | 124,082 | 166,510 | 1.08 |
| | deps again | 19.99 | 86,140 | 10.1 | 0 | | 0 | 22,923 | 6,073 | 8,286 | 45,846 | 0 | 0.14 |
| | deps new query | 28.59 | 86,140 | 19.6 | 7.75 | 0.40 | 16 | 32,289 | 7,689 | 15,341 | 64,578 | 18 | 0.15 |
| | rdeps new query | 30.36 | 374 | 21.7 | 8.87 | 0.41 | 16 | 32,114 | 7,689 | 15,341 | 64,228 | 11 | 0.19 |
| | deps after edit | 128.42 | 86,140 | 57.7 | 0 | | 0 | 58,293 | 14,462 | 15,341 | 182,228 | 33,073 | 0.73 |
| | rdeps after edit | 21.03 | 374 | 10.6 | 0 | | 0 | 32,114 | 7,689 | 15,341 | 64,234 | 4 | 0.33 |
| | rdeps cold | 203.08 | 374 | 111.2 | 23.08 | 0.21 | 16 | 61,746 | 15,341 | 15,341 | 123,650 | 166,077 | 1.07 |
| `bbs` 10^6 | deps cold | 697.32 | 285,548 | 379.1 | 77.16 | 0.20 | 16 | 204,720 | 50,849 | 50,849 | 409,598 | 548,042 | 3.96 |
| | deps again | 60.33 | 285,548 | 32.5 | 0 | | 0 | 65,170 | 17,483 | 21,964 | 130,340 | 0 | 0.14 |
| | **deps new query** | **103.48** | 285,548 | **78.0** | **29.94** | 0.38 | 16 | 106,568 | 25,578 | 50,849 | 213,136 | 18 | **0.53** |
| | rdeps new query | 101.06 | 374 | 78.5 | 32.89 | 0.42 | 16 | 106,317 | 25,578 | 50,849 | 212,634 | 11 | 0.48 |
| | deps after edit | 460.05 | 285,548 | 205.6 | 0 | | 0 | 191,091 | 47,870 | 50,849 | 589,882 | 104,139 | 2.48 |
| | rdeps after edit | 73.92 | 374 | 43.3 | 0 | | 0 | 103,726 | 25,526 | 48,311 | 207,456 | 3 | 1.06 |
| | rdeps cold | 710.73 | 374 | 403.2 | 82.91 | 0.21 | 16 | 203,998 | 50,849 | 50,849 | 408,154 | 546,591 | 4.00 |
| `bon` 10^6 | deps cold | 387.27 | 221,516 | 230.1 | 57.34 | 0.25 | 15 | 130,876 | 32,423 | 32,423 | 261,910 | 349,800 | 2.14 |
| | deps again | 34.39 | 221,516 | 13.6 | 0 | | 0 | 28,922 | 7,589 | 8,651 | 57,844 | 0 | 0.69 |
| | **deps new query** | **76.26** | 221,516 | **56.2** | **22.39** | 0.40 | 15 | 68,233 | 16,370 | 32,423 | 136,466 | 18 | **0.60** |
| | rdeps new query | 68.33 | 166 | 52.1 | 23.34 | 0.45 | 15 | 67,943 | 16,370 | 32,423 | 135,886 | 8 | 0.08 |
| | deps after edit | 234.07 | 221,516 | 114.3 | 0 | | 0 | 121,956 | 30,543 | 32,423 | 374,978 | 65,772 | 1.26 |
| | rdeps after edit | 46.02 | 166 | 24.1 | 0 | | 0 | 67,943 | 16,370 | 32,423 | 135,890 | 3 | 1.29 |
| | rdeps cold | 362.54 | 166 | 222.9 | 55.88 | 0.25 | 15 | 130,318 | 32,423 | 32,423 | 260,794 | 348,679 | 2.22 |

Share of builder CPU under `ComputeQueryExpansionValue` in the profile of
the new `deps` query:

| workspace | profile samples s | under `QueryExpansion` s | share |
|---|---|---|---|
| `bbs` ×1 | 1.21 | 0.36 | 29.8% |
| `bbs` 10^5 | 6.12 | 2.37 | 38.7% |
| `bon` 10^5 | 3.59 | 1.50 | 41.8% |
| `bbs` 3×10^5 | 18.72 | 7.34 | 39.2% |
| `bbs` 10^6 | 75.12 | 28.62 | **38.1%** |
| `bon` 10^6 | 54.17 | 21.49 | **39.7%** |

Absolute builder heap at its peak at 10^6 (`bbs`): 4.0 GB cold, 2.1 GB in
the new query, 4.3 GB after the edit, 5.0 GB in `rdeps` after the edit.

