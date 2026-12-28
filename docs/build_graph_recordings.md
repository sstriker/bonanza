# Design: recordings of build graphs

Status: implemented, except for the [open questions](#open-questions).
These don't affect which information is recorded.

## Motivation

Evaluating a build yields a graph of keys, in which every key depends on
the keys whose values were requested while computing it. How this graph
is shaped, and how it changes between builds, determines how well the
results of previous builds can be reused. It's therefore useful to be
able to analyze graphs of series of builds:

- To find functions whose values change more often than necessary, or
  that have so many dependencies that checking whether they are still up
  to date is expensive.
- To decide which results should be cached together, based on which keys
  tended to change in the past.
- To determine the effects of changes to the caching strategy, without
  having to perform builds repeatedly.

The results of builds already contain the full graph, but these are not
suitable for this purpose. They contain the messages of all keys and
values, meaning that they are large and refer to the sources and outputs
of the build. All of this needs to remain present in storage for as long
as the graph needs to be accessible. Their layout also depends on how
keys are grouped for caching, so graphs that are identical may be stored
differently.

A recording is a compact copy of the graph that does not have these
downsides. They are used as follows:

```
results of a build ──► recording ──► archive
   (in storage)      (in storage)   (local file)
                          │              │
                          └──► analysis ◄┘
```

## Requirements

- **Self-contained.** A recording must remain usable if the results of
  the build are removed from storage. It should be possible to interpret
  one without having access to the action of the build.
- **Compact.** Storing recordings of many successive builds should be
  cheap. Only the parts that changed should take up space.
- **Not limited in size by that of an object.** Building bb-storage
  yields more than 200,000 keys.
- **Independent of caching.** Builds that have the same graph should have
  the same recording, regardless of which results were obtained from the
  cache, or how keys are grouped for caching. Analysis would otherwise be
  influenced by decisions that were made based on previous analysis. The
  one exception is the builder's `minimum_cached_graphlet_height`, as the
  tags that builds write depend on it.
- **Confidential.** Recordings should be encrypted the same way as the
  results from which they are created.
- **Not specific to a kind of build.** Recordings can be created for any
  kind of evaluation. Analysis should be completely oblivious of what
  keys represent, and only consider the shape of the graph and how it
  changes. Recordings therefore don't contain messages of keys and
  values, or literal names of types.

## Contents

Recordings are stored in storage as a
[`bonanza.model.evaluation.graphanalysis.Recording`](../pkg/proto/model/evaluation/graphanalysis/graphanalysis.pr)
message. It consists of a list of all keys, stored as a B-tree that is
sorted by key reference, and a description of
[how references of keys are computed](#equivalence-classes). The
following is stored for every key:

- `key_references`: the references of the key, and of the
  [equivalence classes](#equivalence-classes) to which it belongs.
- `value_reference`: the reference of the value. Values are only compared
  for equality, so there is no need to store them.
- `dependency_references`: the references of its direct dependencies.

The recording also contains the `minimum_cached_graphlet_height` with
which the builder performed the build, if the result states it. Results
of builders that predate it don't. The tags that builds write depend on
it (see [footprints](#footprints)).

Recordings only contain keys that were evaluated successfully. If a build
failed, its recording contains the part of the graph that succeeded. Keys
that succeeded never depend on ones that failed, so the graph below every
key is complete. The absence of a key from such a recording does not mean
that it's no longer part of the graph. Analysis should therefore only
compare keys that are present in both recordings.

Only keys that are variable (i.e., ones that transitively depend on an
input of the build) and ones that were requested are part of the results
of a build. The same holds for recordings.

This means that dependencies on keys whose values are constant are not
recorded. As these keys also need to be looked up when a key that
depends on them is evaluated again, the number of lookups that is
computed from recordings is too low. Including them would require adding
them to the results of builds, and therefore to every entry in the cache.

Leaving them out does not affect how caching strategies compare to each
other. Which keys are evaluated again follows from which values changed,
and does not depend on how results are cached. Constant keys thus add the
same number of lookups to every strategy.

### References

References are truncated to 64 bits. A graph having 10⁶ keys contains a
collision with a probability of less than 1 in 30 million. Keys whose
references collide are treated as being the same key. This tends to make
the outcome of analysis slightly inaccurate, but if one of the keys
transitively depends on the other, the graph contains a cycle.

This is rare enough that it does not justify storing larger references.
It does mean that analysis can't assume that graphs are acyclic. Code
that traverses a graph must terminate if it contains a cycle, either by
visiting every key only once, or by rejecting the recording.

Dependencies are identified by reference, and not by their position in
the list of keys. Positions would take up less space, but adding a single
key would alter the positions of all keys following it, and thereby most
of the recording. Using references, only the objects containing keys that
changed need to be replaced.

For builds of bb-storage, a recording consists of approximately 1,500
objects, having a total size of 18 MB. Recordings of successive commits
typically only add between 13 and 290 new ones.

### Equivalence classes

Analysis based on individual keys is not sufficient, as many keys only
exist in a small number of builds. Every key therefore belongs to a
series of classes that are increasingly coarse. Keys that have a class in
common also have all subsequent classes in common. Analysis can use these
to match up keys of different builds, to aggregate results, or to make
predictions about keys for which few observations are available, by
falling back to the next class.

Every class is identified by a reference. For keys these are currently,
from fine to coarse:

1. The reference of the key itself.
2. The reference of the key [with its links erased](#erased-keys).
3. The reference of [the type of the key](#types-of-keys).

All keys have the same number of references. Two keys belong to the same
class if their references at the same position are equal. For keys that
don't contain any links, the first two references are identical. Omitting
one of them would only make recordings a couple of percent smaller, while
causing the positions of references to lose their meaning.

Analysis does not need to know what the classes represent. It can only
assume that the first reference is different for every key in the
recording, as dependencies refer to it. This makes it possible to add
more classes later, such as ones for keys that belong to the same
package.

The reference of the value is not one of these. Keys that have the same
value don't need to be related, and the same key may have different values
in different builds.

The results of analysis may need to be applied to keys of later builds.
For example, a list of keys whose results should be cached separately is
of no use if it's unclear to which keys the references in this list
correspond. Recordings therefore contain `key_reference_types`, which
states for each position from which message the references are computed.
Analysis copies these into its results, without interpreting them. The
`KeyReferenceType` enumeration is part of
[`evaluation.pr`](../pkg/proto/model/evaluation/evaluation.pr), as it's
the evaluation framework that has to compute the same references.

### Erased keys

Many keys refer to objects, such as the configuration of a target. If the
contents of such an object change, the key is replaced by a different
one. To analysis it looks as if one key disappeared and an unrelated one
was added, even though both play the same role in the graph.

Recordings therefore also contain the reference that the key would have
if all links contained in it were erased. Keys that only differ in the
objects they refer to have this reference in common. Decoding parameters
that are stored next to links need to be erased as well. If objects are
encrypted, these depend on the contents of the object. It's not possible
to compute this reference afterwards, as recordings don't contain the
messages of keys.

It can't replace the reference of the key itself. Multiple keys in the
same graph may be identical after erasing their links. Treating these as
a single key would combine their values and dependencies, and may cause
the graph to contain cycles. For example, a compiler may be built using
an earlier stage of itself, which is the same target having a different
configuration. Analysis should therefore use the references of keys to
traverse the graph, and only use the other classes to match up keys or to
aggregate results.

### Types of keys

Keys of the same type tend to behave similarly. Analysis only needs to
know which keys have the same type, so it suffices to store a reference
of the type.

Tools that display results can obtain types by computing the references
of the ones that they know. Types that are not known, for example because
they have been renamed, can only be displayed as a reference.

Storing a list of types, and letting keys refer to their positions in
this list would take up less space. However, the first use of a type
would alter the positions of all types following it, and thereby most of
the recording.

### Roots

Recordings don't state which keys were requested. A build could have
requested any key, so this is not an interesting property of the graph.
What matters is the shape of the graph below those keys.

Analysis that needs a starting point, such as simulating a build, can use
the keys on which no other keys depend. Every other key can be reached
from these, unless the graph contains a cycle. If this causes no roots to
be found, the recording can be rejected. If the build failed, these may
also be keys on which only keys that failed depend.

### Requested keys

The references of [equivalence classes](#equivalence-classes) are
computed from the messages of keys. The lists of dependencies in the
results of a build contain these, but no other keys need to depend on
ones that were requested. The messages of requested keys are part of the
action of the build, and need to be provided when creating a recording.

## Creating recordings

Recordings are created by the `RecordingFromEvaluations` evaluation
function. It takes the keys that were requested as part of an evaluation
and the reference of its outcomes, and returns a reference of the
recording. Performing this remotely means that clients don't need to
download the results of the build, and that recordings can be analyzed
without leaving the cluster. The same encoders are used for the recording
as for the outcomes.

The function is provided by `bonanza_graph_analyzer`, which is a worker
that is separate from `bonanza_builder`. Analysis requires loading entire
build graphs into memory, which should not affect builds that are taking
place at the same time. It also doesn't need to run any actions, meaning
it only needs access to storage and the scheduler. Clusters that don't
make use of analysis don't need to run it. It also provides the function
that performs [training](#training).

## Archives

Recordings can be stored in a [Bonanza Archive (BAR)](bar_file_format.md),
so that they can be retained independently of storage. Its root object is
a `RecordingArchiveManifest`, which lists the recordings in the order in
which the builds were performed. It also contains the parameters that are
needed to decode each of them, meaning that the encryption key is the
only additional information that is needed to read the archive. The
manifest itself is not encrypted.

Because archives store every object once, recordings of successive builds
can be stored efficiently. An archive containing recordings of 21 builds
of bb-storage is 70 MB in size.

Archives are created by providing the references of the action and the
result of builds, which are printed when a build starts and completes.
The client obtains the requested keys from the action, and the outcomes
and `minimum_cached_graphlet_height` from the result. It lets
`bonanza_graph_analyzer` create the recordings, and only downloads those.
Merely copying recordings between archives does not require access to a
cluster.

Files are never modified. A series is extended by creating a new archive
that also contains the recordings of an existing one.

Builds can be given a name that is stored in the manifest, such as the
commit that was built. The result of a build doesn't contain this
information. The reference of the result is used if no name is provided:

```sh
bonanza_bazel record-build-graphs recordings1.bar "${commit1}=${action1}:${result1}" "${commit2}=${action2}:${result2}"
bonanza_bazel record-build-graphs recordings2.bar recordings1.bar "${commit3}=${action3}:${result3}"
```

Backups created using `bonanza_bazel export-archive` use a different
manifest, as these are sets of arbitrary objects. This means that
`bonanza_bazel import-archive` can't be used to copy recordings from an
archive to storage.

## Training

The `HoistedKeysFromRecordings` evaluation function determines which keys
should be hoisted when storing the results of builds. It takes a list of
references of recordings of successive builds, and returns a
`bonanza.model.evaluation.HoistedKeys` message. It is invoked as follows:

```sh
bonanza_bazel train-hoisted-keys recordings.bar
```

The keys are written to the file from which builds read them, which is
provided through `--remote_hoisted_keys_file` (see
[below](#using-the-resulting-keys)).

The client attaches the recordings contained in the archive to the
request. Storage asks the client for any objects that it does not have.
There is thus no need to upload archives separately, and recordings can't
expire before training starts.

Training always starts from scratch, meaning that the archive is the only
state that needs to be retained. The function reads recordings one by
one, and only compares each of them with the one before it. Memory usage
thus doesn't depend on the number of recordings. Training on 21 builds of
bb-storage takes about 30 seconds, most of which is spent on
[replaying them](#expected-performance), and uses about 600 MB of memory.

### Which keys are selected

If a dependency of a key changes, the key is executed again. If it yields
the same value as before, it absorbed the change. Nesting such a key
means that the graphlets of all keys that transitively depend on it can't
be reused, even though they are not affected by the change. These keys
are selected:

- Keys that absorbed a change before. Their score is the average number
  of lookups per build that would have been saved by hoisting them.
- Keys that have not absorbed any changes, but directly depend on a key
  that was executed again before. Their score is the probability of the
  dependency changing, multiplied by the probability of the key absorbing
  it, multiplied by the number of keys that transitively depend on them.
  If there are few observations of a key, these probabilities are based
  on those of keys that belong to the same coarser class, such as ones
  having the same type.

Keys that are not selected are nested, except for dependencies whose
graphlets are taller than those of all others. The latter are hoisted to
prevent long chains of dependencies from leading to deeply nested
graphlets. Training does not take this into account, though
[replaying](#expected-performance) does.

The graphlet of a key can only be reused if all keys below it that
absorbed the change are hoisted. Missing a single one of them may cause
most of the graph to be looked up. The lookup that is saved by reusing a
graphlet is therefore divided evenly among the keys that need to be
hoisted to achieve this. Crediting each of them with the full lookup
would cause changes that are absorbed by thousands of keys, such as
updating all dependencies of a project, to displace the few keys that are
needed to deal with other changes.

As every build needs to look up all keys that are hoisted, keys are only
selected if their score is at least 0.5, or 100 if they have not absorbed
any changes. The latter is higher, as these scores assume that no other
keys need to be hoisted. The number of keys is also limited. The limit
can be set using `--maximum_hoisted_keys`, and is 1000 by default. If
there are too many, the ones having the highest score are preferred.

Changes can't be predicted if they are the first of their kind. For
example, the first time the dependencies of a project are altered, keys
are executed of types for which there are no observations at all. Such
builds may need to look up most of the graph. Archives should therefore
contain enough builds to cover the kinds of changes that are common.

Keys are identified by their `ERASED_KEY` references, as regular ones
change whenever any of the objects they refer to do. Because multiple
keys may have the same reference, observations are combined, and the
limit applies to the number of keys that would be hoisted in the last
build. Scores are divided by the number of keys that share the reference.
The format permits results to contain references of multiple types, but
this is not used yet.

### Expected performance

Training also reports how many keys builds are expected to look up.
Before training on a build, it is replayed using the keys that would have
been selected based on just the builds preceding it. The results thus
show how well changes are predicted that training has not seen. This
makes it possible to compare different limits and ways of selecting keys.
The first two builds are not replayed, as these are needed to select an
initial set of keys.

Replaying assumes that the cache only contains the results of the
previous build. To look up a key, the keys that are hoisted from its
graphlet are looked up first. If any of these changed, its direct
dependencies are looked up to reuse just its value. If any of those
changed as well, the key is executed. The following is printed for every
build:

- **Lookups**: the number of keys that are looked up.
- **Minimum**: the number of lookups that can't be avoided, regardless of
  which keys are hoisted. Keys that were requested or need to be executed
  always have to be looked up, and so do the dependencies of the latter.
- **If unchanged**: the number of lookups if the build would have been
  identical to the previous one. This is the cost of hoisting keys.

Replaying deliberately uses an abstract model of the cache, in which every
key that was part of the previous build has an entry for both its graphlet
and its value. Which entries are actually written is an implementation
detail of bonanza\_builder that may change over time. Keys should be
selected based on the structure of the build graph and how it changes,
so that they don't need to be selected again if bonanza\_builder starts
to make different choices.

The reported numbers should therefore only be used to compare sets of
keys with each other. They don't predict how many requests builds send to
storage. Actual builds also perform lookups for
[constant keys, which recordings don't contain](#contents), and every
lookup may request multiple objects.

### Footprints

Training also decides whether builds of the workspace use footprints. The
footprint of a key consists of the paths in the sources of the workspace
and the value leaves, such as the roots of repositories that are fetched,
whose values determine the value of the key. If these have the same values
as before, builds obtain the graphlet of the key without looking up its
hoisted dependencies. This saves lookups after changes to large build
graphs, but costs more lookups in small ones, as builds need to look up
the value leaves.

After training, the `FootprintsFromRecordings` evaluation function
replays the builds once more against the keys that are hoisted, with and
without footprints of at most 128 source keys, carrying the footprints
that each build writes to the next. Builds use footprints only if this
shows that they pay off: no build after the first looks up more keys or
waits for more rounds of lookups with footprints, what footprints add to
the tags that builds write is at most half of the lookups they save, both
summed over all builds, and builds write at most 1.2 times as many bytes.
In that case the file contains the line `footprint-source-keys 128`.

The tags that builds write depend on the
`minimum_cached_graphlet_height` configuration option of builders, which
they state in the results of builds, and which recordings contain.
Training therefore requires all recordings to have the same one, and
rejects recordings that don't contain it, such as recordings created by
clients or of builds by builders that predate it. Such builds need to be
recorded again. The hoisted keys are written before the builds are
replayed with footprints, so that they are kept without the line if
replaying fails. The work of every build without and with footprints is
printed, including the objects it reads and the number of keys it holds
in memory, which don't affect the decision.

### Using the resulting keys

Builds read the keys to hoist from the file that is provided through
`--remote_hoisted_keys_file`, which defaults to `.bonanza/hoisted_keys`
in the workspace. The file can be placed under version control, so that
all users of a project store graphlets in the same way.

As the set determines how graphlets are laid out, graphlets are only
reused by builds that use the same set. This ensures that identical
results are always stored as identical objects. Replacing the file thus
causes the next build to look up every key individually. Values are
still reused, so keys are only executed if their dependencies changed.
The file is therefore best updated occasionally, such as when the kinds
of changes that are made to a project change, as opposed to after every
build. The [expected performance](#expected-performance) reported by
training does not include this, as replaying assumes that the cache was
created using the same set.

If the file does not exist, builds use an empty set, as they do for an
empty file. This causes only keys that are overridden to be hoisted, in
addition to keys whose graphlets are tall. If the file contains a
`footprint-source-keys` line, builds ask the builder to use footprints
with at most that number of source keys. Builders cap it at a fixed
limit, so that clients can't let them compute arbitrarily large
footprints. The `.bonanza` directory is not uploaded as part of the
workspace, as changes to the set would otherwise be changes to the
sources.

## Open questions

### Is more information about builds needed?

Names suffice if recordings of a single branch are collected manually. If
recordings are going to be collected automatically, builds of multiple
branches may end up in the same archive. Comparing successive builds is
only meaningful if one is based on the other, so the manifest would need
to state with which recording each of them should be compared. As this is
part of the manifest and not of recordings, it can be added later.
