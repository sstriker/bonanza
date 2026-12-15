# sstriker/wip: all unmerged work in progress

This branch combines all of our unmerged work on Bonanza: open pull
requests, fixes that have no pull request yet, prototypes and design
documents. Use it to check whether something has already been addressed,
and to read or build the combined state.

[UPSTREAMING.md](UPSTREAMING.md) describes the order in which we propose to bring this work upstream.

- **Generated.** It is rebuilt from scratch with `tools/rebuild-wip.sh`
  on the `sstriker/wip-tools` branch, and force-pushed whenever a
  component changes. **Never base work on it, and never use it as a
  pull request base.** Use the source branch or PR listed below.
- **Base:** upstream `main` (github.com/bonanzabuild/bonanza) at
  `34b0c6cd5872674fbf37d984daf4a4b6c26166ce`, pinned with `BASE=` (`tools/rebuild-wip.sh`): main has
  moved on since, and moving to it is left to the next rebuild.
- **Generated on:** 2026-12-15.
- Each component is one merge commit, "Merge <component> (<source> @
  <sha>) into wip", with the component's head as second parent. So
  `git log --first-parent` lists them in order, and
  `git merge-base --is-ancestor <sha> origin/sstriker/wip` tells whether
  a commit is included.

## Components

| # | Area | What it addresses | Source | Head merged | Status |
|---|------|-------------------|--------|-------------|--------|
| 1 | Builder / metrics | Object pool metrics by object kind; objects written through typed MessageObjectWriters | [#78](https://github.com/bonanzabuild/bonanza/pull/78) (fork `sstriker/object-kind-metrics`) | `f4346b9f` | open PR |
| 2 | Storage | Batched object uploads: bidirectional `UploadObjects()` stream, bounded unsent results, up/downloader metrics, single-replica frontend option, storage write-path load generator | [#77](https://github.com/bonanzabuild/bonanza/pull/77) (fork `sstriker/storage-batching`) | `ac7386b0` | open PR |
| 3 | Client / analysis | `bazel test` support (TestResult, TestSummary, `run_tests`; several keys evaluated in one evaluation) | [#53](https://github.com/bonanzabuild/bonanza/pull/53) (fork `claude/test-command`) | `c1e04681` | open PR |
| 4 | Starlark | `config_feature_flag()` | [#59](https://github.com/bonanzabuild/bonanza/pull/59) (fork `claude/config-feature-flag`) | `d1fcd379` | open PR |
| 5 | Dependencies | Patch bazel_lib's `write_source_file()` to resolve `out_file` correctly | [#86](https://github.com/bonanzabuild/bonanza/pull/86) (fork `claude/bazel-lib-to-label`) | `752cdafe` | open PR |
| 6 | Repositories | Named repo platforms, `--repo_platform_env`, `--repo_strategy`; per-variable `repository_os.environ`/`getenv()` dependencies | [#87](https://github.com/bonanzabuild/bonanza/pull/87) (upstream `sstriker/20261210-host-dependencies`) | `d2bf97ad` | open PR |
| 7 | Credentials | `bonanza_credential_service`; fetchers obtain credentials on behalf of a build; results obtained with credentials only reused by builds that may obtain them | [#89](https://github.com/bonanzabuild/bonanza/pull/89) (upstream `sstriker/20261210-credentials-prototype`) | `8f556889` | open PR (stack 1/3) |
| 8 | Credentials | `--credential_helper` for remote services; `--credential_host`; authenticated clients and fetchers | [#91](https://github.com/bonanzabuild/bonanza/pull/91) (upstream `sstriker/20261210-credential-identity`) | `4bd1f84f` | open PR (stack 2/3) |
| 9 | Credentials | `bonanza_credential_helper`; workers serve credentials to commands of builds that carry a grant | [#93](https://github.com/bonanzabuild/bonanza/pull/93) (upstream `sstriker/20261210-credential-endpoint`) | `5deacba0` | open PR (stack 3/3) |
| 10 | Scheduling | Affinity key on `ExecuteRequest`; commands of a module extension or repo rule carry one, so the scheduler may run them on the same worker; `InMemoryBuildQueue` retains it | `sstriker/20261214-affinity-hint` | `1a30132f` | no PR yet |
| 11 | Starlark | `package()` permitted after targets have been declared | [#102](https://github.com/bonanzabuild/bonanza/pull/102) (fork `sstriker/20261213-package-after-rule`) | `da42ba5f` | open PR |
| 12 | Query | Follow dependencies in queries through one table per package (with three preparatory refactorings) | `sstriker/20261214-query-tables` | `511c369f` | no PR yet |
| 13 | Query | Query steps 2, 3 and 6: `allpaths()`, `somepath()`, `same_pkg_direct_rdeps()`, `loadfiles()`, `buildfiles()`, `--order_output` and proto output formats (step 4 excluded) | `sstriker/20261215-query-6-order-no4` | `567fdd6e` | no PR yet |
| 14 | Repositories | Reproducible `git_repository` fetch: single `git clone --revision`, falling back to a full clone if a shallow one fails | `sstriker/20261212-git-repository-repro` | `c0acf26e` | no PR yet: needs Git ≥ 2.49 on workers |
| 15 | Storage | Lease fixes, in order: don't invalidate leases for incarnations hashes of outdated views (`ce280579`); announce new incarnations hashes before using them (`465033a6`); retry lease renewal once when the children's leases are rejected (`e081ef1f`) | `sstriker/20261213-lease-renewal-retry` | `e081ef1f` | no PR yet (UPSTREAMING.md Fixes 1–3) |
| 16 | Analysis | RawActionResult values only store the outcome of an action (no worker ID, timings, resource usage), so re-running an action doesn't invalidate dependents | `sstriker/20261212-deterministic-action-results` | `605d530a` | no PR yet (also the first commit of the action cache, row 17); UPSTREAMING.md Fix 4 |
| 17 | Storage | Storage frontends answer lookups of absent tags from Bloom filters of shard keys | upstream `sstriker/tag-bloom-filter` (tip commit only) | `d2b57617` | no PR, kept PR-less on purpose |
| 18 | Analysis / evaluation | Hoist dependencies by the height and size of their values, and limit nesting by the number of hoisted dependencies of a graphlet (`maximum_hoisted_dependencies_count`) | [#92](https://github.com/bonanzabuild/bonanza/pull/92) (Ed Schouten; rebased onto main as fork `sstriker/20261215-pr92`) | `debaba88` | open PR, reopened 2026-12-14 |
| 19 | Performance | F1: index of graphlet hits in the initial lookup result (one lookup per key instead of two), with its follow-ups | `sstriker/20261215-proto-f1` (on #92) | `2335ca38` | prototype |
| 20 | Performance | F3: builder-local cache of resolved tags with dirty-set renewal (`tag_resolution_cache`), `GetStorageState` on frontends, with its follow-ups | `sstriker/20261215-proto-f3` (on #92) | `3f8471a7` | prototype |
| 21 | Performance | Action cache: results of actions stored in the tag store under keys that only cover what is sent to the worker; best-effort use, only successful commands cached, outcome-only results | `sstriker/20261215-actioncache` (without its first commit, the same change as row 16) | `b644810a` | prototype |
| 22 | Performance / security | C3: tag records with checksums; `BONANZA_PROTO_C3` selects where tag signatures are verified; shards always verify before storing; `NewResolver` always verifies | `sstriker/20261215-proto-c3` | `25b2d599` | prototype |
| 23 | Docs | Cryptography overview: what storage and the scheduler can observe | `sstriker/20261213-cryptography-overview-exposure` | `fe650795` | design doc |
| 24 | Docs | Query design (fanned-out, streamed query evaluation) and `--keep_going` for query | `sstriker/20261212-query-design` (document commits only) | `ed0fe193` | design doc |
| 25 | Docs | Cost of `bazel query` on bb-storage (measurement document only) | `sstriker/20261212-query-measurements` (document commits only) | `a2fa71b6` | design doc |
| 26 | Docs | Review of the fan-out follow-up design | `sstriker/20261212-fanout-design-review` (document commits only) | `6a570014` | design doc |
| 27 | Docs | What the read-path changes expose to storage | `sstriker/20261212-storage-exposure-review` (document commit only) | `7220361a` | design doc |
| 28 | Docs | Why two builds of bb-storage store different results | `sstriker/20261212-reproducibility` (document commits only) | `29d1f7e6` | design doc |
| 29 | Storage / evaluation | First value wins: tag values carry an epoch and storage keeps the preferred value; `UpdateTag()` returns the kept value; builders write graphlets and values as result tags, adopt values other builds stored first and evaluate dependents again (`--retry_superseded_evaluations`); a bb-storage patch decides same-key replacements; values with future timestamps rejected; RawActionResult carries the exit code, so failures and successes of other builds are classified | `sstriker/20261215-fvw92-9-classify-raw-action-result` (steps 1–9, on #92) | `b9bee520` | prototype |
| 30 | Performance | F1 and F3 adapted to first value wins: only index graphlet hits the cache confirmed it kept; the builder forgets cached tags it writes | `sstriker/20261215-f1f3-fvw92` (its top 3 commits) | `e6a5d845` | prototype |
| 31 | Performance | C4: `ResolveTags`/`UpdateTags` streams for tag operations (builder → frontend → shard), carrying the value that storage kept; bounded unsent results, deadlines propagated | `sstriker/20261215-proto-c4-fvw92` (its six C4 commits) | `1a603f5b` | prototype |
| 32 | Query | `--keep_going` for query: evaluation functions tolerate failures of keys if the action has `keep_going` set (K1, with its #92 port); `bazel query --keep_going` yields partial results (K2); adapted to first value wins | `sstriker/20261215-query-kg-fvw92` (its top 3 commits) | `c66440dd` | prototype |
| 33 | Query / performance | Fan-out: global frontier set and deep entries, depth-first evaluation, units of fan-out that wait for other builders, a coordinator that fans units out to batches of tasks, and package dependency tables as units | `sstriker/20261215-query-fanout-fvw92` (its top 10 commits) | `82f3bf34` | prototype |

Order: components are merged in the order of this table.

All components except the design documents are based on upstream `main`
(rows 19, 20, 29–33 through #92, row 13 through row 12). Some rows apply
only their own commits (a merge commit with the branch as second
parent):

- Row 17, the bloom filter: its tip commit; its other commits are a
  pre-version of #77.
- Row 21, the action cache: all but its first commit, which is the same
  change as row 16.
- Rows 30–33: the commits listed in their merge commits. Their other
  commits are copies of #92, #77, first value wins, F1, F3 and query
  step 1 that are merged in other rows.
- The design documents (24–28) are stacked on the perf-base/fan-out code
  of the excluded `sstriker/20261211_perf_int`, so only their document
  commits are applied. Commits that only edit `docs/proto-fanout.md`
  (perf_int's document, not included) are left out, as is
  `tools/query-measurements/README.md` (`8e383c6c`), which belongs to the
  measurement-only commit.

## Conflict resolutions

Resolutions favour the newer version of a component, and the structure
of upstream `main`. Generated files (`*.pb.go`) were never merged by
hand: one side was taken and everything was regenerated in the final
"Regenerate code after merging" commit.

Merge-time resolutions (recorded with `git rerere`, in `tools/rr-cache`
on `sstriker/wip-tools`):

- **#87, #89, #91** — `pkg/bazelclient/commands/build/do_build.go`,
  `pkg/model/fetch/{BUILD.bazel,local_executor.go}`: both sides (#78's
  typed writers, #53's multi-key `Evaluate()`, #87's repo platforms,
  #89's overrides and #91's credential-helper setup).
- **affinity-hint** — `pkg/model/analysis/base_computer.go` and
  `module_or_repository_context.go`: both sides (the credential grant
  and public keys of #89, #87's kind/identifier/repo platform name, and
  the affinity keys).
- **lease-renewal-retry into #77** — `pkg/storage/object/grpc/watermark_poller.go`:
  the branch's restructured poller, with #77's "Return the same lease
  validation context until it changes" re-applied on top.
  `cmd/bonanza_storage_frontend/main.go` keeps #77's `serve()`, with the
  clock argument that the retry adds.
- **deterministic-action-results** — `raw_action_result.go`: #87's
  environment-variable helpers next to the new `newOutcomeOnlyResult`,
  with the encoding adapted to #78's writers.
- **tag-bloom-filter** — only the tip commit is applied; its parents are
  a pre-version of #77. The frontend keeps #77's metrics-wrapped
  uploaders and wraps the tag resolver/updater with the key filter; the
  new config fields follow #77's.
- **query-order (row 13) into #53** — `definitions.go`: both enums
  (`TestOutput`, `OrderOutput`); `do_query.go`: #53's multi-key request
  with the order of the query result.
- **#92** — `bonanza_builder.proto`: #92's
  `maximum_hoisted_dependencies_count` keeps 25; #89's
  `credential_authorization_pkix_public_keys` moves to 29. The demo
  builder configuration has both.
- **F3** — `tag.proto`: the bloom filter's `GetKeyFilter` and F3's
  `GetStorageState`; `resolver_server.go`: both, with
  `NewResolverServer()` taking the key filter and
  `NewResolverServerWithStorageState()` the storage state;
  `cmd/bonanza_storage_frontend/main.go`: #77's `serve()` registering
  `NewResolverServerWithStorageState()`. `recursive_computer.go`: F1's
  graphlet hit index next to F3's `initialServedFromTagCache`, with
  `readLookupResultForUpdate()` also returning the reference F1 needs.
  The test storage combines F1's counters and hooks with F3's cached
  tags. `bonanza_builder.proto`: F3's `tag_resolution_cache` keeps 28.
- **actioncache** (applied commit by commit) — `raw_action_result.go`:
  the version with #87's helpers and the affinity key, plus the branch's
  caching client and `storeOutcomeOnlyResult()` (encoded through #78's
  `MessageObjectWriter`). `ComputerFactory.NewComputer()` takes both
  `credentialGrant` (#89) and `actionCache`. The test harness has #92's
  hoisting limit and the action cache's chunking parameters.
- **proto-c3** — the frontend wraps the shard resolver with the bloom
  filter's key filter; the shard wraps `NewTagRecordArrayFactory()`
  (with the prototype's read verification) with the bloom filter's
  factory.
- **first-value-wins**:
  - `object_pool.go`: FVW's tag requests and result-tag outcomes, with
    the action cache's best-effort tags kept (a failed tag without a
    result receiver and with an error logger is counted and logged).
  - `recursive_computer.go`: FVW's deferred tag writes, with
    `createLookupResult()` writing through #78's `lookupResultWriter`;
    F1's and FVW's metrics are both registered.
  - `raw_action_result.go`: the outcome-only result of
    deterministic-action-results and the action cache, with FVW's
    `exit_code`.
  - `do_build.go`: FVW's retry loop, with #89's `CredentialGrant` and
    #53's `buildExecutionTimeout`.
  - `block_device_backed_tag_record_array.go`: FVW's layout (epoch) and
    cache of verified records, plus C3's checksum after the probing
    attempt (records are 201 bytes) and C3's `verifySignaturesOnRead`.
  - `export_test.go`, test harnesses: both sides.
- **f1f3-fvw** — `executor.go`: the evaluation tag store uses the action
  cache's shared tag resolver with F3's forgetting tag updater.
- **proto-c4** — the builder uses `NewStreamingResolver()` underneath
  F3's tag cache; the frontend uses the streaming resolver and updater,
  wrapped by the bloom filter's key filter. `tag.proto`: `GetKeyFilter`,
  `GetStorageState`, `ResolveTags` and `UpdateTags`.
- **query-keep-going** — `recursive_computer.go`: F1's graphlet hit index
  lookups report failures as evaluator errors, like K1 does elsewhere.
  `query_expansion.go`: query step 2's `getQueryPackageDependencies()`
  takes K2's tolerant environment. `do_build.go`, `do_query.go`: K2's
  `EvaluateOptions` with #53's multi-key `Evaluate()`, #91's credential
  helpers, and the order of the query result.
- **query-fanout** — `executor.go`: fan-out's `newRecursiveComputer()`
  creates the RecursiveComputers with the credential grant, the action
  cache, the forgetting tag updater and `keep_going`.
  `recursive_computer.go`: the deep-entry lookup of the frontier before
  F3's `evaluateInitialLookup()`; interned key type names with K1's
  error return. `evaluation.pr`: `keep_going` 4, `fan_out` 5.

Semantic fixes that are not textual conflicts, amended into the merge
commit of the component named (`tools/fixups/<component>.patch`):

- **#53** — `test_result.go` uses #78's writers instead of
  `MarshalAndEncodeDeterministic()`.
- **#87** — its tests use #78's typed `ActionEncoders` and `newObject()`.
- **query-order** — `file_transitive_loads_test.go` uses #78's typed
  `newObject()`.
- **lease-renewal-retry** — restores the `empty.proto`/`emptypb` imports
  that #77 still uses.
- **deterministic-action-results** — its test uses #78's typed
  `newObject()`.
- **actioncache** — `ActionEncoders`, `newObject()` and the keyed cache
  entry writer adapted to #78; `storeOutcomeOnlyResult()` encodes
  through its object manager; its executor test passes #89's credential
  grant and #92's hoisting limit.
- **first-value-wins** — `tag.proto` imports `empty.proto` again (for
  `GetKeyFilter`); the bloom filter, C3's test and the action cache's
  test fakes follow FVW's `UpdateTag()`, `UpdateResultTag()` and
  `NewExecutor()`. Shard configuration renumbered (see Known caveats).
- **f1f3-fvw** — the now unused evaluation tag store variable of the
  executor is removed.
- **proto-c4** — its streaming tests pass the bloom filter's key filter
  argument to `NewResolverServer()`.
- **query-keep-going** — `bazel test` (#53) passes `EvaluateOptions`;
  `allpaths()`/`rdeps()`, `somepath()` and `same_pkg_direct_rdeps()`
  (query steps 2–3) obtain dependencies tolerantly, leaving out packages
  that failed; ordering query results (step 6) never tolerates failures;
  F1's fallback lookup reports evaluator errors; FVW's RawActionResult
  test passes `keepGoing`.
- **query-fanout** — the frontier's deep lookup falls back to F3's
  `evaluateInitialLookup()`; `fanout_remote.go` encodes actions through
  #78's writers; the executor wiring above; duplicate test counters of
  F1 and fan-out merged; the action cache's executor test passes no
  fan-out client.

## Not included

- Merged PRs (among them #100 and #105, now on `main`), and branches
  already on main.
- Query step 4 and step 8 (closure), fan-out sessions, the failure
  cache, and `sstriker/20261211_perf_int`.
- The main-based `sstriker/20261215-fvw-*` stack: first value wins is
  merged on #92 (`fvw92`).
- `sstriker/20261213-graph-generator` and `claude/refgraph-*`: a separate
  tool tree.
- The `-v2`, `-rebased` and `-review` copies of branches.
- From `sstriker/20261212-query-measurements`: `409a431b` "MEASUREMENT
  ONLY: count ComputeValue calls per key type; query scripts"
  (instrumentation, not meant to land), its README cleanup `8e383c6c`,
  and `c6ca585c` (the same fix is on main as `27a504e1`).
- From the design document branches: their commits that only edit
  perf_int's `docs/proto-fanout.md`.

## Known caveats

- **Git ≥ 2.49** is required on workers by
  `sstriker/20261212-git-repository-repro` (`git clone --revision`).
- **The prototypes have not been gated together in this exact
  combination.**
- **F1 and fan-out:** fan-out's `TestFanOutStoredTagsEdit/WritesOnlyWhatChanged`
  fails, because F1 rewrites initial lookup results to add entries to
  its graphlet hit index after hits in an edit build, which a cold build
  never writes (4 extra tags in the test). These are F1's hit-index
  entries, not result tags. With `maximumGraphletHitsCount` set to 0 the
  test passes. Whether "writes only what changed" should cover F1's
  index tags is decided on the F1 or fan-out branch for the next wip;
  the test is not changed here.
- C3's verification modes don't apply to the frontend's streaming
  resolver (C4), which always verifies.
- Tag records on disk change format (C3's checksum plus FVW's epoch, 201
  bytes). Records written by other versions read as absent.
- Field numbers that differ from the source branches, because
  components added fields with the same number:
  - `bonanza_builder`: #92 `maximum_hoisted_dependencies_count` 25, FVW
    `maximum_restarted_keys_ratio` 26 and `write_evaluation_cache_results`
    27, F3 `tag_resolution_cache` 28, #89
    `credential_authorization_pkix_public_keys` 29 (25 in #89).
  - `bonanza_storage_shard`: FVW `maximum_tag_timestamp_skew` 9, #77
    `maximum_concurrent_uploads_per_stream` 10 (9 in #77), the bloom
    filter's `tag_key_filter_size_bytes` 11 (10 there).
  - `evaluation.pr`: Action `keep_going` 4, `fan_out` 5; Result
    `cache_conflicts` 3, `flakes` 4, `needed_keys` 5 (as on the
    branches).
  - `analysis.pr`: RawActionResult.Value `exit_code` 3 (as on FVW).
  - `tag.proto`: FVW `Value.epoch` 3 and `UpdateTagResponse`; C4's
    `UpdateTagsResponse.Result` (id 1, updated 2, error 3); F3
    `GetStorageState`; the bloom filter's `GetKeyFilter` (as on the
    branches).
  Jsonnet configurations are unaffected.

## Verification

Run with Bazel 9.3.3 on the tree of this branch (before WIP.md), with
`--distdir` holding the hash-verified archives of `claude/refgraph-tools`:

- **`bazel test //...`:** 68 of 69 test targets pass. The one failure is
  `//pkg/model/evaluation:evaluation_test`, in
  `TestFanOutStoredTagsEdit/WritesOnlyWhatChanged` only (see Known
  caveats: F1's graphlet hit index and fan-out).
  `//pkg/bazelclient/embeddedmodules:embeddedmodules_test` passes, so the
  public functions of `git_worker.bzl` that aspect_rules_js loads are
  present.
- **Reformat tool:** run through `tools/regenerate.sh`, which produced
  the "Regenerate code after merging" commit. Running it again on the
  result changes nothing.
- The branch was generated by `tools/rebuild-wip.sh` (with `STRICT=1`
  and `BASE=34b0c6cd5872674fbf37d984daf4a4b6c26166ce`) from `sstriker/wip-tools`; every conflict was
  resolved by the recorded resolutions, and the fixups above applied.
- Not run: a loading test of bb-storage with this branch's
  `bonanza_bazel`, and anything on a cluster.
