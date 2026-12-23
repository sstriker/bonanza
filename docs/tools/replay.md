# bonanza\_replay: replaying recorded builds against the builder's cache policy

`bonanza_replay` replays [recordings of build graphs](../build_graph_recordings.md)
against a model of how bonanza\_builder uses the cache. For every build it
reports how many keys are looked up, how many sequential lookup rounds
that takes, and how many values and graphlets are written. It needs no
cluster: replaying the 24 recorded builds of bb-storage under two sets
and three policies takes 130 s and 0.8 GB (measured).

## What it is for

- Estimating the effect of a change to the builder's cache policy
  (minimum graphlet height, values of lookups, the feedback mechanism) on
  lookups, rounds and writes before implementing or deploying it.
- Comparing sets of hoisted keys, including sets with key types forced
  to be hoisted, such as the impure types of B.
- Estimating how builds react to impure values that change without the
  build changing (`perturb`), and how a policy scales to graphs larger
  than the recorded ones (`synth`).
- Exporting build graphs for analysis in Python (`export`).
- Simulating builders that hand out keys of a cold build to each other
  (fan-out, design C), to decide whether fan-out pays off (`fanout`). See
  [Fan-out](#fan-out).

It is not for training. `bonanza_bazel train-hoisted-keys` deliberately
uses the abstract model of `graphanalysis.BuildReplayer`, in which every
key has a cached graphlet and value, so that a trained set does not
depend on how a cluster configures its builders. `bonanza_replay` only
consumes trained sets.

Rounds are the dependency chain of lookups of a single builder, which no
fan-out over builders (C) shortens.

## Layout

| Path | Contents |
|---|---|
| `cmd/bonanza_replay` | The command: `replay`, `perturb`, `synth`, `export`, `fanout`. |
| `pkg/model/evaluation/graphanalysis/buildersim` | The model: `Build` (graphlet layouts, top level, lookups of one build under one set), `CachePolicy`, `Cache` (what the cache holds after a series of builds) and `Replayer`; `FanOutGraph` and `FanOutParameters` for `fanout`. |
| `pkg/model/analysis/keytypes` | Names, KEY\_TYPE messages and `isLookup` of all analysis functions, generated from `pkg/model/analysis/computer.json`. |
| `pkg/bazelclient/commands/build/recording_tools.go` | Opening archives and reading hoisted keys files outside of bonanza\_bazel. |

Build it with `bazel build //cmd/bonanza_replay`.

## Model

A cache policy has three settings, matching bonanza\_builder:

| Setting | Builder | Effect |
|---|---|---|
| `height=N` | `minimum_cached_graphlet_height` | Graphlets are written if they are at the top level of the results, or at least N high. |
| `lookups` | `isLookup` in `computer.json` | Values of lookups are neither written nor looked up; lookups are computed. |
| `feedback` | always on in main | If the cache holds a graphlet of a key that cannot be reused, the graphlets of the key, of the dependencies used to obtain its value and, transitively, of the keys hoisted from these are written. |

Presets: `abstract` (all graphlets and values are written; equals
`BuildReplayer` and the builder before #134) and `main`
(`height=6,lookups,feedback`, the demo deployment).

Replaying build *n* against the cache left by builds 1 to *n*−1:

1. Keys are requested starting from the roots of build *n*. A key
   without dependencies is known at once and not counted.
2. With a set of hoisted keys, the graphlet is looked up (one round). If
   the cache holds it, the hoisted dependencies are requested; once
   known, a second lookup (one round) hits if all are unchanged. If the
   cache does not hold it and the key was part of build *n*−1, this is a
   certain miss.
3. Otherwise, under `lookups`, a key that is a lookup is computed
   (step 5).
4. Otherwise the value is looked up (one round). For a key of build
   *n*−1, its old dependencies are requested; once known, a second lookup
   (one round) hits if all are unchanged.
5. Otherwise the dependencies in build *n* are requested and the value
   is computed once they are known (no round). A lookup that is no longer
   part of the build is computed from its old dependencies.
6. Writes: a value for every computed key that is not a lookup; a
   graphlet for every key that was computed or whose value was looked up,
   if the policy writes it (top level, height, feedback).
7. The cache after build *n* holds the graphlets that build *n* writes
   when computing all of its keys, plus those of every key the feedback
   mechanism has marked so far, and the values of all keys of build *n*
   that are not lookups.

The first build is replayed against an empty cache, which gives the
writes of a cold build.

## Inputs

- `-recordings`: an archive created by `bonanza_bazel record-build-graphs`,
  with the builds in the order in which they were performed, and
  `-remote_encryption_seed` it was recorded with.
- `-set NAME=SPEC`, repeatable: `none` (no set, values only), or a `+`
  joined list of hoisted keys files (`train-hoisted-keys`) and
  `types:T1,T2` (key types hoisted in their entirety). `synth` also
  accepts `trained`.
- `-policy NAME` or `-policy NAME=OPTIONS`, repeatable. Default:
  `abstract` and `main`.
- `-impure_types` (default `RawActionResult,HTTPFileContents`): types
  counted in `impure_lookups`.
- `-j`: replays run in parallel, one per set and policy.

## How we use it

The corpora of the #131 measurement are in `/home/user/bench92/m131`:
`recordings.bar` and the trained `hoisted_keys` of bb-storage (24
builds), the self-build and abseil.

```sh
M=/home/user/bench92/m131
SEED=3njt9k7EEh+PgsV5Y14XNtJfSTQrWcdiYBdEvJCuN1s=
R=bazel-bin/cmd/bonanza_replay/bonanza_replay_/bonanza_replay

# Policies: before #134, #134 without feedback, main.
for c in bb-storage selfbuild abseil; do
  $R replay -remote_encryption_seed=$SEED -recordings=$M/$c/recordings.bar \
    -set trained=$M/$c/hoisted_keys -set none=none \
    -policy abstract -policy h6=height=6,lookups -policy main \
    $([ $c = selfbuild ] && echo -noop) > $c.tsv
done

# A candidate policy: minimum height 4 with feedback.
$R replay -remote_encryption_seed=$SEED -recordings=$M/bb-storage/recordings.bar \
  -set trained=$M/bb-storage/hoisted_keys -policy main -policy h4fb=height=4,lookups,feedback

# B: forcing the impure types, with the values of 0.1% to 10% of the
# actions changing between builds.
$R perturb -remote_encryption_seed=$SEED -recordings=$M/bb-storage/recordings.bar \
  -set trained=$M/bb-storage/hoisted_keys \
  -set forced=$M/bb-storage/hoisted_keys+types:RawActionResult,HTTPFileContents \
  -policy main -fractions=0,0.001,0.01,0.1 > perturb.tsv

# A synthetic graph of 1M keys (graph.bin, vocab.json, builds.tsv and
# masks, written by bench92/readcost/perfm131/synth/export.py from the
# generator's output; the format is described in synth.go).
$R synth -dir $M/synth/1e6 -set trained=trained -set none=none -policy abstract -policy main > synth.tsv

# The cold build graph as text: "<key> <type> <count> <dependencies>".
$R export -remote_encryption_seed=$SEED -recordings=$M/bb-storage/recordings.bar -output=bb-storage.cold.txt
```

The self-build has no recorded no-op; `-noop` replays its last build
once more as one. The edits of a corpus are named in its archive
(bb-storage: `edit1`, `edit2`, `edit3` (relink), `noop`, `build`,
`bzl`; the others are commits).

## Output

One tab-separated line per build, set and policy. `replay` starts with
`build` and `previous` (`-` for the cold build), `perturb` with `build`,
`previous`, `fraction`, `candidates` and `perturbed`, `synth` with
`build` and `changed`. Then:

| Column | Meaning |
|---|---|
| `keys` | Keys in the build. |
| `lookups` | Keys for which at least one cache entry is read. |
| `impure_lookups` | Of these, keys of `-impure_types`. |
| `resolves` | Cache entries read (initial and second lookups). |
| `rounds` | Sequential rounds of resolves until all keys are known. |
| `certain_misses` | Graphlet lookups of keys of the previous build whose graphlet the policy did not write. |
| `graphlet_hits`, `value_hits` | Keys obtained from the cache. |
| `executed`, `executed_lookups` | Keys computed, and the lookups among them. |
| `value_writes`, `graphlet_writes` | Entries written. |
| `feedback_graphlet_writes` | Graphlets written only because of feedback (part of `graphlet_writes`). |
| `stuck` | Keys in cycles caused by colliding references; should be 0. |

Read it by comparing policies or sets on the same build, and summarize a
corpus as medians per kind of build (no-op, edit, relink, `BUILD`,
`.bzl`, commit), as `lookups · rounds · writes`. Cold builds are the
lines with `previous` set to `-`. Under `feedback`, results depend on
the history: the first incremental build pays the writes, later builds
with similar changes gain the lookups, so look at the whole series. In
`synth`, every edit is replayed against the cache of the cold build, so
it shows the cost of feedback but not its gain.

## Approximations

- The cache holds one graphlet per key, for the values of the last build
  (steady state, no eviction). A real cache also holds graphlets for
  earlier values, so reverts hit more often than replayed.
- A key whose graphlet existed only in builds before the last one is
  treated as having none (certain miss, no feedback).
- Recordings omit constant keys, which builds also look up: replayed
  lookups are lower than measured ones (bb-storage before #134, `edit1`:
  612 replayed, 688 measured; no-op: 486 both).
- `isLookup` comes from `computer.json`. Where the computer decides per
  key, it is approximated from dependency types: a nested `SourceTree`
  depends on exactly one `SourceTree` and only on directory parameters
  otherwise; `TargetProviders` without aspects does not depend on
  `ConfiguredAspect`; in recordings made before
  `RuleTargetIncomingEdgeTransition` existed, a
  `TargetIncomingEdgeTransition` that depends on Starlark encoders is
  not a lookup.
- Rounds: every resolve takes one round, computing takes none, and any
  number of lookups run in parallel.
- A key that is no longer part of the build writes nothing; one that is
  not a lookup and whose old dependencies changed is not computed.

## Validation

Simulated, on the corpora above (`bench92/replay-tool`):

| Check | Result |
|---|---|
| `abstract` vs `BuildReplayer` (lookups), random graphs | equal (unit test, 50 graphs) |
| `abstract`, trained set, vs `replay_variants.tsv` (lookups, rounds) | equal: bb-storage 46/46, abseil 40/40, self-build 38/38 values |
| `abstract` vs the #134 replay's `main` (8 columns, trained set) | equal: bb-storage 186/186, abseil 162/162, self-build 154/154 values |
| `h6` (#134 without feedback) vs `bench92/m134/bb-storage_final.tsv` | equal: 186/186 values, trained set and no set |
| `perturb`, `abstract`, vs `m131/bproj/perturb.tsv` | equal: 1,380/1,380 values |
| `synth` 1M, trained, `abstract` (lookups, rounds) | equal on all 7 builds |
| `export` vs `cdata/graphs/*.cold.rec.txt.gz` | byte-identical |

bb-storage, trained set, medians `lookups · rounds · writes` (simulated):

| Policy | cold writes | no-op | edit | relink | `BUILD` | `.bzl` | commits |
|---|---:|---:|---:|---:|---:|---:|---:|
| `abstract` (before #134) | 412,118 | 486 · 33 · 0 | 612 · 72 · 152 | 1,164 · 130 · 107 | 4,735 · 281 · 451 | 1,159 · 121 · 90 | 2,362 · 240 · 486 |
| `h6` (#134 without feedback) | 60,508 | 486 · 33 · 0 | 731 · 66 · 70 | 1,558 · 151 · 64 | 5,678 · 253 · 358 | 1,553 · 144 · 59 | 2,808 · 197 · 250 |
| `main` | 60,508 | 486 · 33 · 0 | 612 · 67 · 88 | 1,164 · 120 · 76 | 4,735 · 276 · 377 | 1,159 · 114 · 63 | 2,362 · 201 · 341 |

## Fan-out

`fanout` simulates a pool of builders evaluating one cold build, where a
saturated builder hands out `ConfiguredTarget` keys to idle builders as
tasks, as in `consolidation/drafts/c-design.md`. It is the go/no-go
check for that design: fan-out is worth building only if it shortens
large builds by enough for the extra evaluation it causes. It is not a
model of incremental builds: every run is a cold build against an empty
cache.

### Model

Time is simulated in seconds, as one queue of events.

- **Builders.** Builder 0 receives the build; the others start tasks.
  A builder runs one build or task at a time, and is busy until it
  returns. Each has `-slots` evaluation goroutines and
  `-lookup_concurrency` goroutines for cache lookups and for evaluating
  `RawActionResult` and `HTTPFileContents`.
- **Evaluation of a key**, per builder, as `Replayer` does it for one
  build: the initial lookup reads the graphlet and, on a miss, the value
  (not for lookups); a hit requests the hoisted, respectively direct,
  dependencies, followed by the subsequent read. A miss queues the key
  for evaluation. The first attempt costs the weight of `*` and
  requests the missing dependencies; once they are known the key is
  queued again and computed, which costs the rest of its type's weight.
  A key holds a slot while it is computed; a read holds a lookup
  goroutine for `-rt`.
- **Storage** is shared. Writes follow the policy (values of keys that
  are not lookups, graphlets of top-level keys and of keys at least the
  minimum height) and are visible to every builder `-rt` after the key
  is evaluated. Requested keys of the build and of tasks, and the keys
  hoisted from them, always get a graphlet. Within one build every
  graphlet found is reusable, so feedback never applies.
- **Fan-out**, per builder (§2–4 of the design): `ConfiguredTarget`
  keys whose lookups miss go to `cutPoints`. Goroutines take them in
  queue order while `mayTakeCutPoints`. While the surplus of cut points
  is positive, fewer tasks are waiting to be started than the window
  permits, fewer than `-tasks` have not returned and the retry time has
  passed, the last `min(surplus, -task_size)` leave `cutPoints` and
  become a task; a task of fewer than `-task_size` keys is only
  submitted while no task is waiting. The window is 1 initially, and
  grows by one for every task that starts, up to `-queued_tasks`. A
  goroutine without other work takes a key of the task submitted last
  that has not started; if the task still starts, that key is evaluated
  twice. The scheduler offers a task to idle builders after `-lat`, in
  FIFO order, to the builder idle the longest. If none starts it within
  `-probe`, all waiting tasks of its submitter are abandoned, their keys
  return to `cutPoints`, the window is 1 and no task is submitted for
  5 s, doubling to 60 s. The receiving builder marks the keys
  `localOnly`, evaluates them like a build (handing out in turn), and
  returns `-rt` after its last key and its own tasks; the result arrives
  `-lat` later. Stored keys are looked
  up again; others become `localOnly` (`failed`, `tainted`), or return
  to `cutPoints` (`not_evaluated`, at most twice). When the build
  completes, its running tasks are stopped after `-cancel`.
- **Sessions** (`-sessions`): a builder keeps its key states between
  tasks, and drops them after a minute idle, or when a task leaves it
  over `-budget` key states. Over budget, a builder hands out all its
  cut points and only evaluates them itself while no task executes and
  the last one was abandoned.

### Inputs

One graph: `-recordings` (the first build of the archive is used),
`-dir` (a synthetic graph, with `-set trained=trained` trained on its
`train` edits as in `synth`), or `-text_graph` (`KEY TYPE LOOKUP OVERRIDE
VALUE DEPS` lines, such as `cdata/graphs/envoy.full.txt.gz`; back edges
of a depth-first search from the root are removed). Exactly one `-set`,
and `-policy` (default `main`). `-weights`: CPU seconds per key type as
`TYPE<tab>SECONDS` lines, `*` for other types (`cdata/prof/w_*.tsv`).
`-builders`, `-rt`, `-lat` and `-budget` take comma separated lists;
every combination is simulated, and compared with a single builder
without fan-out at the same `-rt`. `-j` runs simulations in parallel.
`-by_type` writes computed and duplicated CPU per key type.

### How we use it

```sh
P=/home/user/bench92/cdata/prof
$R fanout -remote_encryption_seed=$SEED -recordings=$M/bb-storage/recordings.bar \
  -set trained=$M/bb-storage/hoisted_keys -weights $P/w_bb-storage.tsv -name bb-storage \
  -builders 1,4,16,64 -rt 0s,2ms -lat 0s,20ms,1s -j 3 > bb-storage.tsv
$R fanout -dir $M/synth/1e6 -set trained=trained -weights $P/w_bb-storage.tsv -name synth-1M \
  -builders 1,4,16,64 -rt 0s,2ms -lat 0s,20ms,1s -budget 0,250000 > synth-1M.tsv
# Envoy has no series of builds to train on: hoist the types that the
# trained sets of the recorded corpora hoist (module and singleton keys).
$R fanout -text_graph /home/user/bench92/cdata/graphs/envoy.full.txt.gz \
  -set types=types:ModuleExtensionRepoOverrides,FinalBuildListModuleDefinition,... \
  -weights $P/w_bb-storage.tsv -name envoy > envoy.tsv
```

Read `speedup` (one builder without fan-out ÷ makespan) against
`cpu_ratio` (evaluation CPU ÷ that of one builder) at 16 builders on
graphs of 1 M keys or more, with `-rt` and `-lat` set: the design's bar
is at least 2× for at most 2×. A simulation of the 1 M- or 2 M-key
graph takes 5 to 15 s and under 3 GB; the 4 M-key graph took 11 minutes
and 6.2 GB for training and 18 simulations (measured).

### Output

One line per run: `graph`, `keys`, `builders`, `fan_out` (`off` for
the baseline), `slots`, `rt_ms`, `lat_ms`, `budget`, `sessions`, then:

| Column | Meaning |
|---|---|
| `makespan_s`, `speedup` | Time until builder 0 has evaluated the build, and the baseline's makespan divided by it. |
| `cpu_s`, `cpu_ratio`, `dup_cpu_s`, `cpu_after_s` | Evaluation CPU of all builders, its ratio to the baseline, the part in excess of computing every key once, and the part of evaluations started after the build completed. |
| `computed`, `distinct` | Keys computed, counting every builder, and distinct keys computed. |
| `reads`, `rounds`, `hops` | Cache reads; sequential reads on the critical path, including those of the builders it passes through; hand-offs on it. |
| `value_writes`, `graphlet_writes` | Entries written by all builders. |
| `tasks_*` | Tasks submitted, started, abandoned (never started), completed, and stopped after `-cancel`. |
| `keys_handed_out`, `keys_taken_back`, `keys_not_found`, `keys_evaluated_twice` | Keys in started tasks; returned `not_evaluated`; stored, but missed on lookup; taken by a goroutine of the submitter before the task started. |
| `max_hand_outs` | Most started tasks of one builder containing the same key (at most 2). |
| `depth` | Deepest task (tasks of builder 0 have depth 1). |
| `peak_key_states`, `root_peak_key_states` | Largest number of key states on any builder, and on builder 0. |
| `stuck`, `failed`, `end_s` | Keys of builder 0 never known (cycles), whether the build failed, and when the last builder returned. |

### Approximations

- Weights are CPU per key type of one profiled build; every key of a
  type costs the same. Synthetic graphs and Envoy use bb-storage's.
  Actions take only their evaluation CPU, not their execution time.
- A key discovers all its dependencies in its first attempt.
- Reads never fail or miss after a hit: values are consistent within one
  build. Writes take no slot, and uploads are not limited.
- No failures, `keep_going`, restarts on superseded values (step 8) or
  refused certificates in the runs; failures and `keep_going` exist for
  the tests only. Cycle detection is not modelled.
- A builder runs one task at a time, and tasks have no priority among
  each other.
- Dropping a session discards its work in progress; work an idle
  session has queued continues on its builder.

### Validation

With one builder and fan-out off, `fanout` reproduces the cold build of
`replay` exactly: bb-storage, trained set, `main`: 243,049 reads, 44
rounds, 206,059 keys computed, 36,990 values and 23,518 graphlets
written. `TestFanOutBaseline` checks the same on random graphs.

## Keeping it in sync with main

- Key types and `isLookup` are generated from `computer.json`. A new
  per-key decider (`Is${Name}Lookup()`) needs a matching rule in
  `cmd/bonanza_replay/key_types.go`; until then its keys count as not
  being lookups.
- `buildersim` mirrors `pkg/model/evaluation/recursive_computer.go`: the
  lookup order (`initialValueState.evaluate()`, `startCacheLookup()`,
  `fallBackCacheLookup()`), what is written
  (`variableDependenciesMarshaledValueState.upload()`), the top level
  (`GracefullyStopUploading()`) and feedback
  (`newVariableDependenciesComputedValueState()`,
  `requireGraphletUpload()`). When these change, change `Replayer` and
  `TestReplayer` with them. The `main` preset follows
  `deployments/demo/bonanza_builder.jsonnet`.
- `TestReplayerAbstractPolicy` keeps `abstract` equal to
  `BuildReplayer`, and `TestFanOutBaseline` keeps `fanout` without
  fan-out equal to `Replayer`.
- The branch adds files and touches only `generate_computer`,
  `pkg/model/analysis/BUILD.bazel` and the build command's `BUILD.bazel`,
  so it rebases onto main without conflicts in the replay logic. After
  rebasing, run `bazel test //cmd/bonanza_replay/... //pkg/model/evaluation/graphanalysis/... //pkg/model/analysis/keytypes/...`
  and the `replay` command above on bb-storage; `abstract` must still
  give the numbers in the table.
