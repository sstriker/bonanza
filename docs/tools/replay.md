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

It is not for training. `bonanza_bazel train-hoisted-keys` deliberately
uses the abstract model of `graphanalysis.BuildReplayer`, in which every
key has a cached graphlet and value, so that a trained set does not
depend on how a cluster configures its builders. `bonanza_replay` only
consumes trained sets.

Rounds are the dependency chain of lookups of a single builder, which no
fan-out over builders (C) shortens; the tool has no model of fan-out
itself.

## Layout

| Path | Contents |
|---|---|
| `cmd/bonanza_replay` | The command: `replay`, `perturb`, `synth`, `export`. |
| `pkg/model/evaluation/graphanalysis/buildersim` | The model: `Build` (graphlet layouts, top level, lookups of one build under one set), `CachePolicy`, `Cache` (what the cache holds after a series of builds) and `Replayer`. |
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
  `BuildReplayer`.
- The branch adds files and touches only `generate_computer`,
  `pkg/model/analysis/BUILD.bazel` and the build command's `BUILD.bazel`,
  so it rebases onto main without conflicts in the replay logic. After
  rebasing, run `bazel test //cmd/bonanza_replay/... //pkg/model/evaluation/graphanalysis/... //pkg/model/analysis/keytypes/...`
  and the `replay` command above on bb-storage; `abstract` must still
  give the numbers in the table.
