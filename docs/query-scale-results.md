# Query scale: results of step 7 (2026-12-15)

MEASUREMENT ONLY. Step 7 of `docs/query-design.md` §9 (branch
`sstriker/20261212-query-design`): `deps` and `rdeps` over the top-level
targets of generated workspaces at N = 10^5, 3×10^5 and 10^6 targets, with
the code of step 1, and the decision on step 8.

## Result

| condition of §9 step 7, at N = 10^6, new query on a warm tree | `bbs` | `bon` | threshold | holds? |
|---|---|---|---|---|
| `deps` key's share of builder CPU (CPU profile) | **38.1%** | **39.7%** | > 30% | **yes** |
| `deps` key's time in its function (`ComputeValue`) | 29.9 s | 22.4 s | > 60 s | no |
| builder heap for the query (peak above its start) | 0.53 GB | 0.60 GB | > 4 GiB | no |

**The condition for closure nodes (QD1 to QD3) holds**, on its first clause
only, on both templates. Applied literally, step 8 is in the plan. The
condition for the tier (QD4) can only be evaluated once closure nodes exist:
it is about the share of closure keys among the keys a new query reaches.

Three things about this outcome should be weighed before step 8 is started
(§ "What the numbers say" below):

1. **The share does not grow with N.** It is 38–42% from 10^5 to 10^6, on
   both templates, and 30% on one stratum of `bbs`. On real bb-storage with
   the same code it is 22% (function time over builder CPU, no profile). The
   clause catches a constant factor of the search over tables, not growth.
2. **What the `deps` key spends its CPU on is the restarts of the search:**
   it restarts once per level (16 times for 17 levels, at every N) and each
   time decodes the tables of every level again. That is the depth × size
   cost that §4.0 says closure nodes remove.
3. **The tier cannot be built on this base.** QD4 and QD18 put the
   `closure` tier in the frontier of the fan-out follow-up, which upstream
   `main` (the base of step 1) does not have. Closure nodes as ordinary keys
   (QD1 to QD3) can be built on it.

The edit is the most expensive warm case at every N (460 s at 10^6, against
103 s for a new query), and none of its time is in the `deps` key: the
`QueryExpansion` value is found in the cache, and the time goes into
validating the loading keys below it (191,000 keys, 590,000 resolves,
104,000 tag writes). Closure nodes do not address this; the fan-out
follow-up's frontier does.

## Setup

| item | value |
|---|---|
| machine | 4 vCPU, 15 GB RAM, 60 GB free disk, Linux 6.18; cluster and client on one machine |
| Bonanza | step 1, `sstriker/20261214-query-tables` (`511c369f`, on upstream `main` `34b0c6cd`), plus the measurement-only commits of this branch; Bazel 9.3.3 with the distdir of `claude/refgraph-tools` |
| cluster | `//deployments/demo`: 1 builder, scheduler, fetcher, worker + bb_runner, frontend, 4 shards × 2 replicas |
| templates | `bbs` (bb-storage, recorded) and `bon` (Bonanza's own build, recorded) from `generator/lib/` on `sstriker/20261213-graph-generator` (`16e16e88`) |
| scripts | `tools/query-measurements/`: `wsgen.py`, `scale.sh`, `qrun.py`, `analyze.py`, `scale_table.py`; per-run summaries in `tools/query-measurements/step7/` (`bbsreal.json` is real bb-storage) |

Measurement-only commits on this branch: the counters of ComputeValue calls
per key type and outcome and of keys created per type, ported from
`3094e9a3` (upstream `main` has no evaluator statistics, so the counter of
keys created is added as well); a log line per restart of the `deps`
search; diagnostics servers on the storage shards; the scripts.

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

| | one stratum of `bbs` | real bb-storage, same code (`511c369f`) | criterion | |
|---|---|---|---|---|
| labels of Q1 | 4,564 | 5,055 | 4,550 to 5,055 | pass |
| restarts of the `deps` key | 16 | 16 | 20 ± 2 | fails as written |
| levels of the search | 17 | 17 | | equal |
| N', E | 960, 11,583 | 1,312, 20,302 | | lower |

The criterion of 20 restarts came from the code before step 1, where the
search restarted per level on two key types. With step 1's code, real
bb-storage restarts 16 times, as the generated workspace does, and both have
17 levels. The numbers are used on that basis. The generated graph has
fewer edges: the template holds the configured graph of one build, so
`select()` branches it did not take and edges a query follows but a build
does not are missing (§5.4 expected about 5%; edges are 43% lower).

### Runs

`scale.sh` per workspace: phase A on a fresh cluster: `deps(T)` cold,
`deps(T)` again, `deps(T - //zz:a)` as a new query (with a CPU profile of
the builder), `rdeps(T, x)` as a new query, an edit of x's `BUILD` file
(`tags = ["qm-edit"]` added to x), `deps(T)` and `rdeps(T, x)` after the
edit. Phase B on a fresh cluster: `rdeps(T, x)` cold. One run per cell (the
cold runs of `deps` and `rdeps` in phases A and B do the same loading work
and agree within 2% at 10^6 and 8% at 10^5).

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
the new query, 4.3 GB after the edit, 5.0 GB in `rdeps` after the edit (the
heap left by the run before it plus 1.1 GB). The machine held every run;
nothing failed for memory or disk (after a cold run of `bon` at 10^6 the
cluster's state took 3.7 GB of disk).

## What the numbers say

- **Everything is linear in N.** From 10^5 to 10^6 (×10 in N and in
  labels reached), wall grows ×9.1 to ×12.0 and builder CPU ×10.8 to ×13.7
  for every run (`bbs`), keys and resolves ×10.4, and restarts stay at 16. Nothing breaks down at
  10^6 on this machine.
- **Where the `deps` key's CPU goes** (`bbs`, 10^6, profile of the new
  query, shares of all builder CPU): 38.1% under the key, of which 13.9%
  obtaining table values from the environment and decoding them, 8.1%
  finding targets in the tables' B-trees, 8.1% turning the dependency
  strings into canonical labels (a regular expression per label), and the
  rest in maps of seen labels. Each of the 16 restarts runs the search from
  the start, so the tables of the first levels are decoded up to 17 times.
  Tag resolution (signature verification: 15.3% of builder CPU) is outside
  the key, in the lookups of the tables.
- **This share is a property of the search, not of N.** Restarts are fixed
  by the depth, which strata do not change, so the repeated decoding stays
  a constant multiple of the work of one pass. At 10^5 the share is already
  above 30%. A deeper graph (more levels) would raise it; the templates
  have 16 and 17 levels.
- **Time in the function (29.9 s) and heap (0.53 GB) are far from their
  thresholds** (60 s, 4 GiB). Projected linearly, the function time reaches
  60 s at about 2×10^6 targets, and the heap 4 GiB at about 8×10^6.
- **`rdeps` costs the same as `deps`** of its universe, as step 1 intended:
  one search plus the inversion in memory.
- **The repeated query is not one resolve on this base.** Upstream `main`
  looks up 1,094 keys for a repeat on one stratum and 65,170 at 10^6 (60 s).
  On `sstriker/wip`, where step 1 was measured, a repeat took 1 resolve;
  that difference is of the base, not of step 1.
- **After an edit, the first query revalidates the loading tier.** The
  `QueryExpansion` value hits (0 s in the function), but 191,000 keys are
  looked up, 47,870 `Package` keys among them, and 104,000 tags are written
  at 10^6. A second query after the edit (`rdeps`) costs what a new query
  costs. This is the cost the frontier and deep entries of the fan-out work
  address; closure nodes would not change it.

## Decision on step 8

Applied literally, the condition for closure nodes holds at N = 10^6 as a
new query on a warm tree: the `deps` key takes 38.1% (`bbs`) and 39.7%
(`bon`) of builder CPU, above 30%. Its other two clauses do not hold.

- **Closure nodes (QD1 to QD3): in the plan**, by the condition as written.
- **The tier (QD4): not decidable yet.** Its condition is measured with
  nodes. It also depends on the fan-out follow-up's frontier (QD18), which
  is not on this base.

Not covered here: the fan-out run of step 9 and §5.4's coordinator-memory
condition (no `force` mode on this base); repetitions beyond one run per
cell at 3×10^5 and 10^6 (the cold runs of phases A and B agree within
2% to 8%); coupling between strata (`--mix`); templates
other than `bbs` and `bon` (the translated templates have no main-repository
packages and were not tried).
