# Review: first-value-wins on top of #92, "option A"

Status: review of a proposal. Nothing described here is implemented.
The review is based on reading the code; no tests were written or run
for it. Scenarios marked "by reading" should be confirmed by the tests
listed at the end.

Revisions that were read:

- #92: `sstriker/20261215-pr92` (debaba88). Line numbers below refer
  to `pkg/model/evaluation/recursive_computer.go` at that revision,
  which is identical at the revision this document is committed on.
- First-value-wins (FVW) on main: `sstriker/20261215-fvw-1..8`
  (8dd33b02).
- FVW steps 6–8 rebased onto #92, failing:
  `sstriker/20261215-fvw92-wip` (5c443b98).

## Summary

Option A consists of two parts:

1. In result mode, always write the value entry of a key, even if its
   hoisted dependencies equal its direct dependencies.
2. When a key adopts the value of another build, rewrite every result
   tag that the losing generation wrote, so that it carries the
   adopted value.

Verdict: **part 1 is sound and needed. Part 2 is not sound as
proposed, and cannot be made fully sound**, because it repairs entries
after they have been published.

- The claim that part 2 rests on holds for the *value*, but not for
  the *graphlet*. A graphlet that was built for one set of hoisted
  dependencies and is stored under the tag of another set lacks
  evaluations of dependencies. If one hoisted set is a subset of the
  other, this entry is not transient: it is the entry that all later
  builds hit.
- The list of tags to rewrite only exists in the memory of the builder
  that lost. Between writing the losing graphlet and rewriting it,
  that graphlet is the one the lookup chain leads to. Other builds
  that read it treat it as settled, and nothing corrects them or the
  entries they derive from it. If the builder stops in between, this
  is permanent.
- Hoisted sets of different losing values frequently coincide. A third
  build can then lose the race for a graphlet tag to a stale losing
  graphlet, adopt it, and overwrite the value entry with it.

Recommended instead, entirely on the FVW side: keep part 1, and
replace part 2 by **ordering**. Write the value entry first, and only
write the lists of graphlet dependencies and the graphlet once the
cache has confirmed that it kept the value. A build that loses then
never publishes a graphlet, so there is nothing to enumerate, rewrite
or leave behind. See [Alternatives](#alternatives).

| Attack | Verdict |
| --- | --- |
| 1. Validity of the adopted graphlet under the old tag | value: holds; graphlet: breaks |
| 2. Settled dependencies of parents | holds |
| 3. Enumerating the tags of the losing generation | breaks |
| 4. Convergence with three or more builds | breaks |
| 5. The value entry as a race point | holds, with caveats |
| 6. The cost claim | incomplete |

## Notation

For a key `k` with variable dependencies:

- `D`: its direct variable dependencies.
- `S(v)`: its hoisted dependencies if its value is `v`. Under #92 this
  depends on `v`, as dependencies are compared against the
  `DependenciesHashRecord` of `k` itself (`gatherDependencies()`,
  line 1371).
- `N(v)`: the dependencies whose evaluations are nested into its
  graphlet.
- `G(S)`: the tag under which the graphlet is stored, which hashes the
  keys and values of `S` (scope `GRAPHLET`).
- `V(D)`: the tag under which the value is stored, which hashes the
  keys and values of `D` (scope `VALUE`).
- `w` and `l`: the values computed by the build that wins and the
  build that loses.

Two properties of the existing code matter for everything below.

**A graphlet hit does not look at the graphlet.** When a lookup reaches
a tag containing a graphlet, the key gets the value contained in it,
and the dependencies *that were hashed to reach the tag* become its
hoisted dependencies (lines 2176–2199). Nothing compares these against
the evaluations that are nested in the graphlet. Under #92 these always
correspond, because the only builder that writes `G(S(v))` is one that
derived `S(v)` from `v`.

**Only one hoisted set is reachable at a time.** Lookups start at a
single entry per key, and follow lists of dependencies that are written
such that the last one is kept. If two builds agree on the values of
all dependencies but hoist different sets, they write to the *same*
list entries. `uploadLookupResultChain()` reduces an existing list to
the keys it has in common with the remaining dependencies, or
overwrites it (lines 2712–2738). It also overwrites an existing
graphlet with a list if the chain needs to continue through its tag.
The result is that the chain leads to the hoisted set of whichever
build uploaded last. Graphlets of other hoisted sets remain stored, but
lookups no longer reach them until a later upload leads back to them.

This second property also holds without FVW. It means that in the case
that was diagnosed as "both values stay reachable", lookups reach one
of them at any point in time: the one of the build that uploaded last.

## Attack 1: validity of the adopted graphlet under the old tag

> "A graphlet built for the adopted value is valid under the old tag,
> because a lookup through that tag hashes the same, settled,
> dependency values."

### The value: holds

The losing build computed `l` from the values `d` of `D`, and stored
its graphlet under `G(S(l))`. It can only adopt `w` through `V(D)`
if the winning build computed `w` from the same values `d`, as these
are what the tag hashes. `w` is therefore a value that the function of
`k` yields for `d`, and `d` are the values that the losing build
observed below the values of `S(l)`. Storing `w` under `G(S(l))`
makes the same statement as storing `l` there did. A lookup through
that tag cannot obtain a value whose dependencies differ from the ones
it checked, any more than it could before.

This does not hold if the value is adopted by other means than a
collision on `V(D)`. With part 1 in place there are none, apart from a
collision on the graphlet tag itself, in which case the old and new
tags are the same.

### The graphlet: breaks

The graphlet that the losing build has at hand after adopting `w` is
built for `S(w)`, as `newVariableDependenciesComputedValueState()`
gathers dependencies using the `DependenciesHashRecord` of `w`. It
nests `N(w)`. A build that reaches it through `G(S(l))` gets `S(l)` as
its hoisted dependencies. Two things can go wrong:

- Keys in `N(l)` that are not in `N(w)` are neither evaluated by that
  build, nor present in the graphlet. Their evaluations are missing
  from the results of the build, and from the graphlets of all parents
  that nest `k`.
- Keys in `N(w)` that are not in `N(l)` are present twice: nested in
  the graphlet, and as hoisted dependencies.

Scenario. `O` is overridden. `a` depends on `O`, `b` depends on `a`,
and `k` depends on `a` and `b`. The values of `a` and `b` are the same
in both builds, and `a` comes before both `b` and `k` when comparing
their `DependenciesHashRecord` references, so that the settled
dependencies of `b` are `{a}`.

1. Build 1 computes `k = w`. `b` comes before `k`, so both
   dependencies are hoisted: `S(w) = {a, b} = D`, and nothing is
   nested. It writes `G(a, b)` and, due to part 1, `V(a, b)`. The
   initial entry lists `{a, b}` for the graphlet.
2. Build 2 computes `k = l`. `b` comes after `k`, and is replaced by
   its settled dependencies: `S(l) = {a}`, `N(l) = {b}`. It reduces
   the initial entry to `{a}`, and writes its graphlet, which nests
   `b`, under `G(a)`. Its write of `V(a, b)` loses.
3. Build 2 adopts `w`. Looking up `k` again reaches its own graphlet
   under `G(a)`, which it skips, and obtains `w` from `V(a, b)`. The
   hoisted set is now `{a, b}`. Uploading `k` overwrites `G(a)` with a
   list containing `b`, and writes `G(a, b)`, where the graphlet of
   build 1 is kept.
4. Part 2 rewrites `G(a)` as a replacement that carries the graphlet
   for `w`, which nests nothing. If it is written together with the
   other result tags of the key, which come after lists, it displaces
   the list that step 3 wrote.
5. Build 3 evaluates `a`, and gets a hit on `G(a)`: `k = w`, hoisted
   `{a}`. `b` is never evaluated, and no evaluation of `b` exists in
   its results. `bonanza_browser`, which resolves dependencies through
   the nested evaluations of their parents, cannot display it. The
   graphlet of build 1 under `G(a, b)` is no longer reached.

The entry written in step 4 is not a temporary state. As graphlet hits
don't cause anything to be uploaded, it is the entry that all
subsequent builds use.

If part 2 is kept, it needs these changes:

- Build the replacement using the hoisting of the *losing* generation.
  This requires retaining the reference of the `DependenciesHashRecord`
  of `l`, and gathering dependencies against it, so that the
  replacement nests `N(l)`. It is a second graphlet per adoption.
- Do not rewrite a tag that the new upload uses for a list of
  dependencies. This happens whenever `S(l)` is a subset of `S(w)`
  that the chain passes through. The list already displaced the losing
  graphlet.

With these changes a key can have hoisted dependencies that were
derived from a different value than the one it has. By reading, the
code tolerates this: `computeSettledDependencies()` and
`nestDependency()` already handle hoisted dependencies on either side
of the key, as the maximum number of hoisted dependencies causes the
same. The comment on `variableDependenciesGatherer` does state that
nested dependencies always come after the key, which would no longer
be true. This needs a test.

## Attack 2: settled dependencies of parents

When `k` adopts `w`, the reference of its `DependenciesHashRecord`
changes. This changes its position relative to its parents, and its
settled dependencies. Parents that nested or hoisted `k` based on `l`
made decisions that are no longer valid.

**Holds**, by reading, for the build that adopts:

- A key is only settled once all keys it consumed are settled. A
  parent can only have observed `l` while `k` was not settled, in
  which case it is registered as a consumer of `k` or of a key in
  between. `invalidateKeyStateLocked()` resets all of them,
  regardless of whether their values would change. Their hoisted and
  settled dependencies are computed from scratch.
- None of them have written tags, as tags are only written once all
  consumed keys are settled. No tag "written earlier" exists.
- Gathering dependencies reads the value states of transitive
  dependencies that the key did not consume directly. These are
  covered as well, as a direct dependency that is settled implies
  that everything below it is.

One place needs attention. Dependencies are gathered twice: once when
the value is computed (for the hoisted and settled dependencies), and
once when the graphlet is built (for the nested ones). On main this
only compares key references. Under #92 it reads
`getDependenciesHashRecordReference()` of other keys, which panics for
keys that were reset. The rebased branch tracks this in the gatherer
(`dependencyInvalidated`). Both places need to be covered by the
stress test.

Across builds there is a cost, not a correctness problem. With part 2,
builds can obtain `w` for `k` with different hoisted sets, depending on
which tag they reached. Their parents then compute different settled
dependencies for `k`, and store their graphlets under different tags.
They still share the value entries of those parents.

## Attack 3: enumerating the tags of the losing generation

The list is `keyUnsettledState.tagWrites` of the generation that lost.
On adoption, `checkLostResultTag()` copies the result tags that were
not reported as lost into `KeyState.ownResultTags`. Both only exist in
the memory of the builder.

For the builder's own generation the list is complete. A key writes
its tags at most once before it adopts, as `KeyState.adopted` permits a
single adoption per build, and keys that are invalidated because they
consumed another key have not written anything.

**Breaks** in the following cases.

**The builder stops.** The losing graphlet is published when the tags
of the key are first written. It is rewritten after the loss was
reported, the key was looked up again, the key was uploaded again, and
all keys it consumed are settled. If the builder crashes, is
restarted, or the evaluation is cancelled or aborted in between
(`adopted_twice` and `restart_limit` do exactly that), the losing
graphlet remains. Due to the second property above, the chain leads to
it, as the losing build was the last one to upload. All later builds
get `l` from the graphlet, while the build that won used `w`, and
`V(D)` contains `w`. Nothing detects this, as builds that get a hit on
the graphlet never look at `V(D)`.

On main the same window exists, but only if the two builds each win one
of the two tags. Under #92 with option A, the graphlet tag of the
losing build does not collide whenever the hoisted sets differ, so the
window exists for nearly every adoption.

**The entry belongs to another build.** Preferring successes over
failures lets a build that computed a success replace the failure that
another build stored. It replaces the tag on which it lost, which is
`V(D)`. The graphlet of the failure is stored under `G(S(failure))`,
which the build that computed the success never wrote, and has no list
of. The hoisted set cannot be recomputed from the failure either, as
it also depends on the hoisted sets through which the other build
obtained its dependencies. The same holds for graphlets that other
builds derived from a losing value (attack 4).

**Lease expiry.** Graphlet hits don't read `V(D)`, so its lease is
not renewed by them. Once it expires, storage no longer prefers it.
A build that misses the graphlet (e.g., because the lists leading to it
were evicted) computes a new value and wins `V(D)`. On main, the
graphlet tag is shared, so that build loses there and adopts the
existing value. Under #92 the graphlet tags differ, and both values
remain. Option A makes `V(D)` the only race point, but nothing keeps
it alive.

## Attack 4: convergence with three or more builds

### A third build reads the losing graphlet: breaks

> "As today, a third build can read the losing graphlet until the
> replacement lands."

This understates the effect. Build 3 gets `l` from `G(S(l))`. As the
value was obtained from the cache, the key is settled immediately, and
build 3 publishes the keys that depend on it. Consider a parent `p`:

- The value entry of `p` hashes the value of `k`. Build 3 writes it
  for `k = l`, while build 1 wrote it for `k = w`. They don't
  collide. Part 1 does not help: the race point of `p` is independent
  of the value of `p`, but not of the values of its dependencies.
- If `p` nests `k`, its graphlet tag hashes keys below `k`, whose
  values are the same in all builds. On main, builds 1 and 3 use the
  same tag, so build 3 loses and adopts. Under #92, the values of `p`
  differ, so the hoisted sets may differ, and nothing collides.

The graphlet of `p` that build 3 wrote contains a value derived from
`l`, nests `l`, and is stored under a tag that any later build can
reach. No builder has it in a list of tags to rewrite. The property
that the stress test checks for two builds ("nothing from a losing
generation stays reachable") does not hold for three.

### Hoisted sets of different values coincide: breaks

A key with `n` dependencies only has a handful of possible hoisted
sets. Different losing values regularly yield the same one. Graphlet
tags therefore still collide between some values, but not between
others.

Scenario, by reading. Build 2 lost, and its graphlet for `l` is still
stored under `G(S(l))` (the window of attack 3, or permanently after a
crash). Build 3 computes `k = x`, with `S(x) = S(l)`.

1. Build 3 writes `G(S(l))` and `V(D)`. Both lose: the first to `l`,
   the second to `w`.
2. If the loss of the graphlet is processed first, and the answer for
   the value has not arrived, the value tag is recorded in
   `ownResultTags`.
3. Looking up `k` again reaches the graphlet of build 2. It is not
   build 3's own, so it is used: build 3 adopts `l`.
4. `variableDependenciesUploadedValueState.upload()` rewrites the
   value tags in `ownResultTags` with the adopted value, as a
   replacement. `V(D)` now contains `l`.

The value that lost has displaced the value that won in the one entry
that option A relies on. If both answers arrive before either is
processed, step 4 does not happen, but build 3 still completes with
`l`.

### Two adoptions in flight: unclear, also on main

Tags get their timestamp when they are written, not when the build
started. Two builds that write the same two tags can each win one.
Scenario, by reading: `S(x) = S(y)`. Build X wins the graphlet tag,
build Y wins `V(D)`.

- X lost the value: it adopts `y`, and replaces the graphlet with one
  for `y`.
- Y lost the graphlet: it adopts `x`, and replaces the value with
  `x`.

If both look up the key before either replacement lands, the result is
a graphlet containing `y`, a value entry containing `x`, and two
builds that completed with each other's value. Neither adopts twice,
so nothing aborts. As both tags are shared on main, this is not
specific to #92 or to option A. Option A does not fix it. It should be
tested against the main-based stack.

### Chains: holds

If the adoption of `k` changes the value of a parent, and with that
the hoisted set of the parent, the parent has been reset and is
computed again (attack 2). It only writes its tags once `k` is
settled, using hoisted dependencies that were derived from the adopted
value.

## Attack 5: the value entry as a race point

**Holds.** The tag is computed by `getCacheLookupTagKeyHash()`
(line 787) from the action, the key, the scope, and a hash of the
references of the `DependenciesHashRecord` messages of the gathered
dependencies. For the last entry of the value chain these are exactly
`D`. A `DependenciesHashRecord` contains the key and value of the
*dependency*. The value of `k` itself is not part of it. The scope
keeps `V(D)` apart from `G(D)`, which is why a build with `S = D` and a
build with `S != D` do not collide today.

Part 1 amounts to removing the comparison of the hoisted and direct
dependencies at line 2439. The initial entry already stores both lists
of keys, and lookups already fall back to the value after missing the
graphlet, so nothing changes on the read side.

Caveats:

- Two builds only collide if they agree on the set of direct
  dependencies and on all of their values. The latter requires that
  dependencies have converged before their parents are written. The
  publication order ensures this, except for values that were read
  from a stale graphlet (attack 4).
- Entries with `valueIsCached` set are not written again, which is
  fine: the value was read from `V(D)`.
- The lease of `V(D)` is not renewed by graphlet hits (attack 3).
- Builders that don't write the value entry (older versions, or
  result mode disabled) don't race. Mixing them reintroduces the "no
  collision" case.

## Attack 6: the cost claim

> "One extra object and tag per key whose hoisted set equals its
> direct set. Rewrites happen only on adoption."

**Incomplete.** For writes, that is the only case in which a value
entry is not written today. In addition:

- A key whose direct dependencies vary between evaluations gets a
  chain of lists for the value as well, not one tag.
- A graphlet miss for a key with `S = D` now causes a second lookup
  that hashes the same dependencies.
- Rewriting with the correct shape (attack 1) requires building and
  storing a second graphlet per adoption.
- With #92, hoisted sets are bounded and small values are hoisted, so
  `S = D` is the common case for keys with few dependencies. The
  number of keys affected is likely a large share of all keys with
  variable dependencies. This should be measured on a real build
  before stating the cost.

## Alternatives

### A′: write the value first, the graphlet after it is confirmed

Keep part 1. Drop part 2. In result mode, for a key whose value was
computed:

1. Write the lists of the value chain, then `V(D)`.
2. If the cache kept another value, adopt it, as today. Nothing else
   was written for this generation.
3. Once the cache confirms that it kept the value, write the lists of
   the graphlet chain and the graphlet. Settle the key once the
   graphlet is confirmed.

Keys that obtained their value from `V(D)` write their graphlet
immediately, as they do today.

Properties:

- A graphlet is only ever written by a build whose value is the one in
  `V(D)`. There is no losing graphlet, so nothing to enumerate,
  rewrite, or leave behind when a builder stops. Attack 1 and the
  first two cases of attack 3 no longer apply.
- A losing build does not redirect the lookup chain either, as it does
  not write the lists of the graphlet chain. The window of attack 4
  disappears, and with it the stale graphlets that the other scenarios
  depend on.
- Two builds can no longer each win one tag of the same key.
- A graphlet can still lose to one containing a different value, if
  `V(D)` expired while the graphlet did not. The existing handling
  applies: the key adopts the graphlet, and replaces its own value
  entry, which is a tag it knows.
- No change to the format of cache entries.

Cost: part 1, plus one additional round trip to storage before a
computed key with variable dependencies is settled. This adds up along
chains of keys that are computed in the same build. A variant is to
settle the key as soon as the value is confirmed, write the graphlet
afterwards, and write the graphlet as a replacement if it loses. That
makes `V(D)` authoritative, and removes the additional latency. It
should be decided after measuring.

Remaining gaps, which A′ shares with option A:

- The lease of `V(D)` (attack 3).
- Success over failure: the graphlet of a failure cannot be found by
  the build that replaces it. Under A′ it is the only kind of stale
  graphlet that remains. As `ValueClassifier` only applies to results
  of actions, it may be acceptable to not write graphlets for values
  that are classified as failures at all.

### A back-reference from the graphlet to the value entry

Store the hash of `D` in the lookup result that contains the graphlet.
On a graphlet hit in result mode, resolve `V(D)` using that hash, and
fall back to the value if it refers to a different value. This closes
the remaining gaps: stale graphlets are detected by every reader, and
the lease of `V(D)` is renewed by graphlet hits. It costs one tag
lookup per graphlet hit, and changes `LookupResult`. As it changes the
format of cache entries, this is for Ed to decide. It can be added to
A′ later.

### A graphlet tag that does not depend on the key's own value

The tag has to hash a set of dependencies that readers can evaluate
before they know the value. If that set must not depend on the value,
it has to be chosen by a rule that does not look at it, which is
option B applied in result mode only. Graphlets would then differ in
shape between modes, so the mode would need to become part of
`ActionTagKeyData`. This is not simpler than either A′ or B.

### Option B: exclude the key's own value from the comparison in #92

If the hoisted set of a key does not depend on its own value, graphlet
tags collide as they do on main, and steps 6–8 apply without changes.
Part 1 is then not needed. The cost is on the side of #92: comparing
dependencies against the key is what bounds nesting ("the dependency
comes after the key") and what the definition of settled dependencies
is built on. Whether an order that only compares dependencies against
each other, bounded by `maximum_hoisted_dependencies_count`, retains
the hit rates #92 aims for is for Ed (@EdSchouten) to judge.

B and A′ are independent. B makes FVW on #92 behave as it does on
main, including the remaining window in which two builds each win one
tag. A′ removes that window, on main as well.

## Overall verdict

- Part 1: **sound**. Needed for A and for A′.
- Part 2 as proposed: **unsound**. It stores graphlets that lack
  evaluations (attack 1), in a place where they are used permanently.
- Part 2 with the changes listed under attack 1: the entries are well
  formed, but the approach still publishes a losing graphlet and
  repairs it later. Attacks 3 and 4 show that the repair can be lost,
  and that other builds act on the entry before it happens. This
  cannot be fixed within part 2.
- Recommendation: **A′** (part 1, plus ordering instead of rewriting).
  Option B remains an alternative that is Ed's to decide.

## Tests the implementation should add

For each, the hoisted set of a key needs to be controlled through its
value. As values of equal shape are ordered by hash, tests can search
for values that come before or after a given dependency.

Lookups and shape:

1. **Subset.** The scenario of attack 1 (`S(l) = {a}`,
   `S(w) = {a, b}`). After both builds, a third build must obtain
   `w`, and its results must contain an evaluation of every key that
   is reachable from the requested key. The same with the sets
   swapped (`S(w)` a subset of `S(l)`), and with disjoint remainders.
2. **Completeness of results.** A helper that walks the evaluations
   returned by a build, and fails if a direct dependency of an
   evaluated key is neither hoisted nor nested. Run it in the stress
   test, for every build.
3. **Chain direction.** After builds with hoisted sets `S1` and `S2`
   and identical dependency values, assert which graphlet a lookup
   reaches, and that a build which loses does not change it (A′).

Race point:

4. **`S = D` against `S != D`.** One build of each kind, in both
   orders. Exactly one value survives, and one adoption is counted.
5. **No losing graphlet.** With A′: intercept the answer for `V(D)`,
   and assert that no tag of scope `GRAPHLET` and no list of the
   graphlet chain was written for the key before the answer was
   delivered.
6. **Stopping after a loss.** Cancel the losing build after the loss
   was reported, before it uploads again. A third build must obtain
   `w`, and no tag may reach an object containing `l`.

Three or more builds:

7. **Reader in the window.** Hold back the adoption of build 2, and
   let build 3 look up `k` and write a parent that nests it. No tag
   may reach a value derived from `l` once all builds are done.
8. **Coinciding hoisted sets.** Build 1 stores `w`. Builds 2 and 3
   compute `l` and `x` with `S(l) = S(x)`, with their answers
   delivered in every order. All builds complete with `w`, and `V(D)`
   contains `w`.
9. **Crossed race.** Two builds with the same hoisted set, where each
   wins one of the two tags, with both orders of processing the
   losses. Also run this against the main-based stack.
10. **Stress test with three builds**, the third starting while the
    second is adopting, with the check for reachable values applied
    to the values of both losing builds.

Settled dependencies:

11. **Parent restarts.** `k` adopts a value that moves it to the other
    side of its parent. The parent's hoisted and settled dependencies
    must be recomputed, and the tags it writes must match them.
12. **Gathering during invalidation.** Invalidate a transitive
    dependency while a parent is being computed and while its graphlet
    is being built. Neither may panic or write a tag.

Leases and other entries:

13. **Expired value entry.** Expire `V(D)` while the graphlet remains,
    and let a build miss the graphlet and compute a different value.
    Document the outcome, and assert it.
14. **Success over failure.** A failure with a graphlet under
    `G(S(failure))`, followed by a success with a different hoisted
    set. A third build must not obtain the failure.
15. **Mixed builders.** One builder with result mode enabled, one
    without. Document the outcome.
