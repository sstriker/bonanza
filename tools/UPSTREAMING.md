# Upstreaming plan for the sstriker fork

*Sander Striker, 2026-12-14. Relative to upstream `main` at `560c7ac1`.*

## Purpose

This lists the work on my fork that I'd like to bring upstream, in the
order I propose to send it. I'm asking for Ed's (@EdSchouten) view on the direction of each
item before the PRs arrive, so no review time is spent on a shape
he'd reject. Each item ends with one question.

**How to respond:** per item ID, e.g. "Fix 2: agree",
"Perf 3: disagree, because …" or "Feature 1: talk first".
[WIP.md](WIP.md) on this branch lists every branch and head mentioned here.

## Ordering principles

- **Fixes first, then features, then performance work.**
- **One PR at a time per area** (storage, analysis, repositories, query).
  PRs in different areas can be in review at the same time.
- **Schema changes are called out up front** (table below), so Ed can
  review the `.proto`/`.pr` part before the code.
- **Support what is used in practice, not exotic cases.** Where a Bazel
  quirk doesn't fit Bonanza's model, we'd rather leave the feature out (or
  fail clearly) than port the quirk. Each item lists its "Unlike Bazel"
  deviations.
- All branches will be rebased onto current `main` before their PR is opened.

### Schema changes at a glance

| Item | File | Change | Compatibility |
|---|---|---|---|
| Fix 1 | `storage/object/object.proto` | New optional `LeaseValidationContext.expected_incarnation_obtained_at` (field 4) | Wire compatible both ways; old peers ignore it |
| Fix 2 | `storage/object/object.proto` | `GetWatermark(google.protobuf.Empty)` becomes `GetWatermark(GetWatermarkRequest)` with an optional `lease_validation_context` | Wire compatible both ways |
| Fix 4 | `model/analysis/analysis.pr` (no file edit) | `RawActionResult` values keep their type, but the `Result` they reference holds less | Old values remain readable |
| Feature 1 | `model/analysis/analysis.pr` | New `repo_overrides` and `client_directories` in the build specification | Additive |
| Feature 2 | `model/analysis/analysis.pr` | New `PackageDependencies` key (one table of dependencies per package); errors of partial results in `QueryExpansion`/`QueryResult` values | Additive |
| Perf 2 (C4) | `storage/tag/tag.proto` | Streaming `ResolveTags`/`UpdateTags` | Additive |
| Perf 3 (C3) | on-disk tag record | Record checksum | Tag stores start cold once |
| Perf 4 (F1) | `model/evaluation/cache/cache.pr` | `graphlet_hits` in `LookupResult.Initial` | Additive |
| Perf 5 (frontier) | `model/tag/tag.proto`, `cache.pr` | Never-nest set hash in `ActionTagKeyData`; deep lookup results | Changes tag keys when enabled |

## 1. Fixes

Proposed order, with the reason for each position:

1. **Fix 1** (two-frontend lease invalidations): smallest schema change, and Fix 2 is built on it.
2. **Fix 2** (lease race at incarnation changes): needs Fix 1's "view obtained at" time, and removes the root cause of a build failure.
3. **Fix 3** (lease renewal retry): only useful once Fix 2 has closed the main window. No schema change.
4. **Fix 4** (outcome-only action results): independent of storage. It changes stored values, so it gets its own review.
5. **Fix 5** (reproducible `git_repository`): independent, but it adds a worker requirement that should be agreed first.

Fixes 4 and 5 are in other areas than 1–3 and can be reviewed in parallel
with them.

All measurements below come from a local demo cluster on one machine:
4 storage shards, one replica, storage frontends polling every 10 s. The
workload is either a cold build of bb-storage `//cmd/bb_storage` or a load
generator that calls `ResolveTag` through the frontends.

### Fix 1: Don't invalidate leases for incarnations hashes of outdated views

- **Branch:** [`sstriker/20261213-incarnations-hash-alternation`](https://github.com/sstriker/bonanza/tree/sstriker/20261213-incarnations-hash-alternation) @ `6cfaeba3`
- **Problem.** Frontends poll shards independently. After a shard restarts
  uncleanly, a frontend that has re-polled sends the new incarnations hash,
  while one that hasn't sends the old hash. A shard receiving both
  invalidates all leases on every alternation, until the second frontend
  polls again.
- **Evidence.** Two frontends, 200 req/s each, one shard SIGKILLed and
  restarted, and the lagging frontend sending no lease-carrying requests to
  that shard. Today: 151–227 lease invalidations per non-restarted shard in
  the ~5 s until the lagging frontend re-polls. That was a median of 187 in
  one series of 12 trials and 178 in a second series. With the fix: exactly 1
  per shard in every trial. With load spread evenly, the median went from 23
  (range 1–71) to 1. No client saw FAILED_PRECONDITION in any of the 114
  trials.
- **Change.**
  - Frontends send the time at which they obtained their view of the cluster,
    measured on the shard's own clock.
  - If the hash differs and the view is older than the one behind the last
    hash, the shard rejects the request with FAILED_PRECONDITION and keeps
    its leases. The frontend re-polls and retries, as it already does.
  - Frontends only advance that time after a poll that reached every shard.
    Polls wait for connections to become ready, for at most half the poll
    interval.
  - After the retries, frontends return UNAVAILABLE instead of
    FAILED_PRECONDITION.
- **Schema.** One optional field; old frontends and shards keep today's
  behaviour.
- **Unlike Bazel:** n/a.
- **Dependencies.** None. It overlaps #77 in `watermark_poller.go`;
  whichever lands second adapts.
- **Size.** About 190 lines of code and 590 lines of tests, plus generated code.
- **Question:** OK to add `expected_incarnation_obtained_at`, and to
  let shards reject outdated views (without invalidating) instead of
  invalidating on every hash change?

### Fix 2: Announce new incarnations hashes before using them

- **Branch:** [`sstriker/20261213-lease-startup-race`](https://github.com/sstriker/bonanza/tree/sstriker/20261213-lease-startup-race) @ `fe0540b2` (on Fix 1)
- **Problem.** When a shard sees a new incarnations hash, it invalidates
  leases by raising its own watermark. Other shards learn about this only
  from the cluster watermark that frontends send, up to a poll interval
  later. In that window, the shard holding a parent rejects child leases
  that the child's shard still considers valid. That has two effects:
  - On a cluster start, parents are finalized without leases, so tags are
    stored incomplete and rewritten by later builds.
  - After an unclean shard restart, builds fail with
    `Leases of children of object … expired before renewing leases completed`
    (`Internal`).
- **Evidence.**
  - *Cluster starts* (fresh cluster, first 10 s of a cold build, 80 starts per
    binary): the start-up renewal storm fired in 3 of 80 starts without the
    fix and 0 of 80 with it. Those counts alone aren't significant. The
    mechanism shows in every trial, though: the spread between the shards'
    lease invalidations fell from a median of 3.4 ms to 0.3 ms.
  - *Unclean shard restart during a cold build* (two frontends):
    - Without the fix, 1–4 build reruns in a row failed with the error above
      at the default 10 s poll interval, and up to 13 at 30 s (12 of 12 trials).
    - With the fix: 0 failed reruns in 8 of 8 trials.
  - *Cost:* exactly one extra `GetWatermark` call per shard per hash change.
    A final speed comparison on full builds is still pending.
- **Change.**
  - The poller collects the results from all shards before publishing them.
  - If the incarnations hash changed, it first calls `GetWatermark` on every
    shard with a lease validation context carrying the new hash. Shards
    invalidate during that call, and the watermarks they return already
    reflect it.
  - Only then is the new hash used in requests.
  - If announcing fails, the results are published anyway, so requests never
    stall, and the hash is announced again at the next poll.
- **Schema.** `GetWatermark` takes a `GetWatermarkRequest` instead of
  `Empty`. Old shards ignore the field. Old frontends send an empty message.
- **Unlike Bazel:** n/a.
- **Dependencies.** Fix 1. Same overlap with #77.
- **Size.** About 290 lines of code changed and 590 lines of tests on top of
  Fix 1.
- **Question:** OK to change `GetWatermark`'s request type to
  `GetWatermarkRequest` with a `lease_validation_context`, and to have the
  poller announce a new hash to every shard before publishing it?

### Fix 3: Retry lease renewal when the children's leases are rejected

- **Branch:** [`sstriker/20261213-lease-renewal-retry`](https://github.com/sstriker/bonanza/tree/sstriker/20261213-lease-renewal-retry) @ `a87f76be` (on Fix 2)
- **Problem.** The lease-renewing tag resolver returns `Internal` when the
  parent's shard rejects the renewed children's leases. The code comment
  already calls this transient. Fix 2 makes the window small but not empty:
  - a restarted shard's first writes carry leases from its start-up time;
  - a renewal can straddle an announcement.
  We also saw the same error once in a run with three builders.
- **Evidence.** In the Fix 2 runs the retry path was never triggered. These
  runs show it is harmless on the normal path, not that it helps.
- **Change.**
  - After a delay of 1 s, start over renewing that object once. Callers and
    waiting parents stay attached.
  - If the retry fails too, return UNAVAILABLE instead of INTERNAL.
  - `NewResolver()` takes a clock.
  - The success path is unchanged.
- **Schema.** None.
- **Unlike Bazel:** n/a.
- **Dependencies.** Fix 2. Without it, a retry within the window gets the
  same stale leases back.
- **Size.** About 80 lines of code and 190 lines of tests.
- **Question:** OK to retry once after a delay inside the resolver,
  and to report exhaustion as UNAVAILABLE?

### Fix 4: Store only the outcome of an action in RawActionResult values

- **Commits:** `7fcc9558` on [`sstriker/20261211-actioncache`](https://github.com/sstriker/bonanza/tree/sstriker/20261211-actioncache)
  (adapted to #78's typed writers). The same change against `main` is
  `48ed9ff3` on [`sstriker/20261212-deterministic-action-results`](https://github.com/sstriker/bonanza/tree/sstriker/20261212-deterministic-action-results).
- **Problem.** The `RawActionResult` value references the worker's `Result`
  as is: worker ID, resource usage, log timings. These differ on every run,
  even when the outputs are byte-identical. Graphlets embed their
  dependencies' values, so every dependent up to the next unit misses
  whenever an action runs again: concurrent misses on several builders,
  eviction, or duplicate tasks.
- **Evidence.** Two fresh single-builder builds of bb-storage stored
  different results for 4,348 keys. Of these, 4,342 trace back to this
  metadata. All 973 build actions had byte-identical outputs. Details in
  [`docs/reproducibility.md`](https://github.com/sstriker/bonanza/blob/sstriker/20261212-reproducibility/docs/reproducibility.md).
- **Change.** `ComputeRawActionResultValue()` stores a copy of the `Result`
  that holds only the status, exit code and outputs reference. Clients still
  get the worker ID and resource usage from the execution's completion event.
  Fetch results are unaffected.
- **Schema.** No field changes. Stored values computed before and after the
  change differ, as they already do between any two runs today.
- **Unlike Bazel:** nothing user-visible.
- **Dependencies.** None in function. Its text depends on whether #78 lands
  first.
- **Size.** About 55 lines of code and 200 lines of tests.
- **Question:** OK for `RawActionResult` values to drop worker ID,
  resource usage and log timings, leaving those only in execution events?

### Fix 5: Reproducible `git_repository` with a single `git clone --revision`

- **Branch:** [`sstriker/20261212-git-repository-repro`](https://github.com/sstriker/bonanza/tree/sstriker/20261212-git-repository-repro) @ `f8376e1d`
- **Problem.** The embedded `git_repository` runs each git step (init,
  remote add, fetch, reset, clean, log) as its own cached action. After
  `git reset --hard`, `.git` holds stat times and a reflog with a timestamp
  and the worker's git identity. So the later steps get new keys and run
  again on every fetch, even though the final tree is identical. This caused
  6 of the 4,348 differing keys above.
- **Evidence.** End to end on the demo cluster, using the previous revision
  of the branch, which lacked only the shallow-clone fallback. Cases tested:
  commit, annotated tag, branch, `shallow_since`, recursive and
  non-recursive submodules, `patch_cmds` that need `.git`, `patches`, and
  `git_override`.
  - Every case produced byte-identical trees in two runs, identical to
    today's trees.
  - A cold build of that test workspace scheduled 14 worker tasks instead
    of 64: one action per fetch instead of seven.
- **Change.**
  - One command clones with `git clone --revision` (shallow and recursive
    options included), then removes `.git`.
  - Like Bazel, a failed shallow clone falls back to a full clone.
  - Git runs with a temporary HOME and `GIT_CONFIG_GLOBAL`. `/etc/gitconfig`
    still applies (mirrors, proxies, CA bundles).
  - With `patch_cmds`, `.git` is removed after patching.
  - The rule's attributes are unchanged.
- **Schema.** None.
- **Unlike Bazel.**
  - Workers that run repository rules need **Git ≥ 2.49**. The script checks
    this and fails with a clear message.
  - If the server won't serve the requested revision, the clone fails with
    Git's error. It no longer falls back to fetching all branches and tags.
  - Per-user git configuration on the worker is ignored.
- **Dependencies.** None. Known gap: `strip_prefix` fails today, before and
  after this change, because `path.readdir()` isn't implemented for
  input-root paths.
- **Size.** Two `.bzl` files (about +180/−130) and a note in
  `docs/building_bb_storage.md`.
- **Question:** OK to require Git ≥ 2.49 on workers, and to drop the
  "fetch everything" fallback?

## 2. Features already in review

No re-description, just the links:

- [#53](https://github.com/bonanzabuild/bonanza/pull/53): `bazel test`.
- [#59](https://github.com/bonanzabuild/bonanza/pull/59): `config_feature_flag()`.
- [#77](https://github.com/bonanzabuild/bonanza/pull/77): batched object uploads, which lower storage CPU in cold builds.
- [#78](https://github.com/bonanzabuild/bonanza/pull/78): typed `MessageObjectWriter`s, and object pool metrics by kind.
- [#86](https://github.com/bonanzabuild/bonanza/pull/86): patch to bazel_lib's `write_source_file()`.
- [#87](https://github.com/bonanzabuild/bonanza/pull/87): narrow what repository rules depend on from the repo platform.
- [#89](https://github.com/bonanzabuild/bonanza/pull/89), [#91](https://github.com/bonanzabuild/bonanza/pull/91), [#93](https://github.com/bonanzabuild/bonanza/pull/93): credentials stack (drafts).
- [#102](https://github.com/bonanzabuild/bonanza/pull/102): `package()` after targets.

## 3. Features not yet in review

### Feature 1: Local directories: `--override_repository`, `local_repository()`, `new_local_repository()`

- **Problem.** These are commonly used and missing. The existing
  `--override_module` also has gaps:
  - `%workspace%` isn't expanded;
  - an empty value overrides with the current directory instead of removing
    the override;
  - a relative `local_path_override()` path is resolved against the current
    directory, not the workspace root.
- **Change.** One mechanism for all four features, the one
  `local_path_override()` already uses: the client uploads the directory, and
  the builder grafts it in by reference. The builder implements the two rules
  natively instead of running `local.bzl`. It is staged as five small PRs:
  1. `--override_module` path fixes (client only);
  2. `--override_repository` with canonical names;
  3. `--override_repository` with apparent names;
  4. the two rules;
  5. a client-side digest cache.
- **Schema.** `analysis.pr`: `repo_overrides`, `client_directories` and
  new functions. Ed would review that first.
- **Unlike Bazel.**
  - A snapshot is taken when the client starts. There is no live symlink
    and no watching.
  - A `path` the client didn't upload is an error naming the flag. This
    affects rules created by module extensions and by non-root modules.
  - Symlinks that leave the directory are rejected.
- **Dependencies.** #87 (field numbers).
- **Size.** Design only so far. Stage 1 is small; stages 2–4 are a few
  hundred lines each.
- **Question:** OK to implement these as client-uploaded snapshots
  handled natively by the builder, with "fail and name the flag" for paths
  the client didn't provide?

### Feature 2: Query: fewer keys per query, the missing operators, and `--keep_going`

- **Design:** [`sstriker/20261212-query-design`](https://github.com/sstriker/bonanza/tree/sstriker/20261212-query-design)
  (`docs/query-design.md`, `docs/query-keep-going.md`), based on
  [measurements](https://github.com/sstriker/bonanza/blob/sstriker/20261212-query-measurements/docs/query-measurements.md)
  on bb-storage. The fixes that measuring turned up are already upstream
  (#99, #100) or in review (#102).
- **Problem.**
  - Repeating a query costs one resolve, but a new or edited query costs two
    keys per target reached (`Target` and `TargetDirectDependencies`):
    `deps(//cmd/bb_storage)` reaches 15,600 keys, takes 31,200 resolves and
    4.5–5 s on a warm tree.
  - `allpaths`, `somepath`, `same_pkg_direct_rdeps`, `loadfiles` and
    `buildfiles` are missing.
  - One package that fails to load fails the whole query, and failures
    aren't stored, so a failing query is evaluated again every time. Three
    of seven queries measured on bb-storage failed this way.
- **Change**, in steps, each with its own gate:
  1. One table of dependencies per package (`PackageDependencies`), which
     the search reads; per-target keys leave the query path. Expected on
     bb-storage: about 6,500 keys, 13,000 resolves and 2 s for that query.
     Builds are unaffected; the gate checks this.
  2. `allpaths`, `somepath` (shortest path, ties broken by label) and
     `same_pkg_direct_rdeps` on those tables; then `loadfiles` and
     `buildfiles`.
  3. `--keep_going`: print the partial result and the errors and exit with
     3, like Bazel. Nothing computed with knowledge of a failure is stored,
     so stored entries stay functions of content; the flag travels in the
     action, not in any key.
  4. Streaming output and `--order_output` only after measuring that they
     pay off; a closure index or tier only if larger graphs need it.
- **Schema.** `analysis.pr`: a new `PackageDependencies` key, and the errors
  of partial results in the `QueryExpansion`/`QueryResult` values.
- **Unlike Bazel.** A label that can't be made canonical is an error of that
  one edge, recorded in the table, rather than failing its whole package.
- **Dependencies.** None for step 1.
- **Size.** Design only so far. Step 1 is a new function plus changes to the
  query search; the others are smaller.
- **Question:** is one table of dependencies per package the right first
  step for `deps`/`rdeps`, and is "partial results under `--keep_going` are
  returned but never stored" acceptable?

## 4. Performance direction

These are prototypes in one integration tree
([`sstriker/20261211_perf_int`](https://github.com/sstriker/bonanza/tree/sstriker/20261211_perf_int)),
**not upstream-ready as is**. Each would become a clean series off `main` with
its own measurement.

**How this builds on #92.** Perf 2–7 were prototyped on top of Ed's #92.
He closed it to pursue trained weights files that choose which nodes to
hoist, and reopened it on 2026-12-14. It is back in `sstriker/wip`
(rebased onto `main` as `sstriker/20261215-pr92`), and F1, F3 and first
value wins are adapted to it. Measured on the same target, #92 made edits cheap to write: a one-file
edit rewrote 134 graphlets (1.8 MB), against 1,215 (29 MB) with #47, and cold
builds were unchanged. But reads became expensive: a no-op looked up 186k of
201k keys (about 371k tag resolves, against 216k with #47), and took 78–81 s
against 47–51 s. The prototypes below started as ways to win those reads back
(Perf 2–4, 7). The frontier set and deep entries then go further, and are
meant to be largely independent of how nesting is chosen: deep entries don't
depend on the nesting rule, and the never-nest list would be a global rule that
a weights file shapes nesting between, not across. We'll follow Ed's direction
there and not propose Perf 4–6 until that settles.

**Beyond bb-storage.** The cluster numbers below are from one Go project. To
check that the directions hold for larger C++ builds, we translated real Bazel
Skyframe graphs into Bonanza's key graph and replayed 16 consecutive upstream
commits of each project
([Envoy and LLVM results](https://github.com/sstriker/bonanza/blob/claude/refgraph-envoy-llvm/docs/refgraph-envoy-llvm.md);
the translation was first validated against a recording of a real bb-storage
build, [gate](https://github.com/sstriker/bonanza/blob/claude/refgraph-tools/docs/refgraph-gate.md)):

| | bb-storage (recorded) | Envoy `envoy-static` | LLVM `clang` |
|---|---|---|---|
| keys / edges | 201k / 810k | 436k / 2.48M | 166k / 689k |
| longest chain | 252 | 382 | 213 |

The never-nest set of Perf 5 was chosen on seven such graphs (two recorded Go
builds, five translated). On the real edit mix it leaves 4.9% of today's
lookups
([recommendation](https://github.com/sstriker/bonanza/blob/claude/refgraph-tools/docs/frontier-set-recommendation.md)).
On Envoy, the model predicts a no-op visits 904 keys and a one-commit source
edit 25–32k, and that edit cost grows with the number of actions in the build
rather than with the size of the edit. These are model results on translated
graphs, not cluster runs; the translation undercounts the no-op floor by about
20–25%.

**Setup for all numbers:** bb-storage `//cmd/bb_storage` on a fresh demo
cluster (4 cores, one storage replica, four shards), with a cold build, then
an edit (one declaration appended to one Go file), then a no-op. Mostly one
run per variant. Two baselines appear in the table:

- *Base A:* #92 plus the lease renewal fix that became #94. No-op 55 s, 371k tag resolves.
- *Base B:* a later base that adds #77, #95, #86 and #87. No-op 41 s, second edit 43 s.

| Item | Direction | Measured | Proposed position |
|---|---|---|---|
| **Perf 1** Action cache ([`actioncache`](https://github.com/sstriker/bonanza/tree/sstriker/20261211-actioncache)) | Cache command results keyed by what is sent to the worker, independently of the evaluation graph. Best effort, successes only. | After a change that alters every evaluation tag key: 0 of 1,348 commands re-ran, 170 s against 426 s cold. | First: independent of #92, and it carries the action-cache half of Fix 4. |
| **Perf 2** Tag streams (C4, [`proto-c4`](https://github.com/sstriker/bonanza/tree/sstriker/20261211-proto-c4)) | Bidirectional streams for `ResolveTag`/`UpdateTag`, like #77 for objects. Transport only. | No-op 55 → 40 s (Base A). | After #77, sharing its stream code. |
| **Perf 3** Fewer signature checks (C3, [`proto-c3`](https://github.com/sstriker/bonanza/tree/sstriker/20261211-proto-c3)) | Verify tag signatures where a tag enters a shard and in the client. Shards trust their disk (record checksum); frontends trust their shards. | About 30% less storage CPU on a no-op (shards 75 → 51 CPU-s, Base A). | As a question first, not a patch. |
| **Perf 4** Graphlet hit index (F1, [`proto-f1`](https://github.com/sstriker/bonanza/tree/sstriker/20261211-proto-f1)) | A bounded index (8 entries) of graphlet hits in `LookupResult.Initial`: one lookup per key instead of two. | Resolves halved (371k → 186k); no-op 55 → 36 s (Base A). | After #92. |
| **Perf 5** Frontier set ([`proto-frontier`](https://github.com/sstriker/bonanza/tree/sstriker/20261211-proto-frontier)) | A global set of key types that are never nested, plus "deep" entries that skip everything below them when their cut is unchanged. | Second edit 43 → 6 s, and no-op 41 s → under 1 s with 1 resolve (Base B). Edit CPU 146 → 18 CPU-s. Cold unchanged. | Depends on Ed's #92 direction. |
| **Perf 6** Fan-out ([`proto-fanout`](https://github.com/sstriker/bonanza/tree/sstriker/20261211-proto-fanout)) | Evaluate one build on several builders: unit keys, tasks that never wait, one coordinator per build. | Correctness only: 3 builders stored 0 mismatches over 196,932 keys against single builds, with 1.005× duplication. No speed-up on one 4-core machine; the target is graphs too big for one builder. | Last, after Perf 5. |
| **Perf 7** Builder tag cache (F3, [`proto-f3`](https://github.com/sstriker/bonanza/tree/sstriker/20261211-proto-f3)) | Soft state in the builder that defers re-resolves to the background. | No-op 10–12 s on the same builder (Base A), but the lookups are deferred, not removed. | Experiment. It would need the lease returned with each resolve first. |

Perf 1–5 and 7 together take the second edit to 2 s with 582 resolves on the
critical path, and the no-op to under 1 s, against 43 s and 41 s for Base B.

**Questions:**
- **Perf 1:** is an action cache below the evaluation cache something Ed wants
  in the builder?
- **Perf 2:** OK to add streaming tag RPCs, sharing #77's stream code?
- **Perf 3:** where should tag signatures be verified: at the shard on entry
  plus in the client, or (as today) on every read as well?
- **Perf 4–6:** do a global never-nest set and deep entries fit the
  weights-file direction Ed has in mind for #92?
- **Perf 7:** is builder-local soft state acceptable at all, if a builder
  without it falls back to storage with the same result?

## 5. Not planned upstream

- **Bloom filter of tag keys** (answers lookups of absent tags in the
  frontend). We're keeping it on the fork for now and aren't proposing it.
- **Demo and benchmark tweaks.** These are a single storage replica, the demo
  worker as execution platform, several builders in the demo, and the
  instrumentation and load generators used for the numbers above. They're
  for measuring, not for `main`.
- **The `sstriker/wip` branch itself.** It is generated by merging everything
  above, so anyone can check whether something is already addressed. Never use it
  as a base.
- **The synthetic build-graph generator and the reference graphs.** These
  are research tooling that lives in a separate tree.
