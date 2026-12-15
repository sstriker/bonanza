# Caching, retrying and replacing results of failed actions (2026-12-15)

Design and assessment. Docs only: nothing in this branch changes code. Written for review by Ed (@EdSchouten) after the principles in §1 were set.

Each claim is marked **C** (confirmed by reading the code or source named) or **E** (estimate or argument). Nothing was built or run for this document.

What was read:

- `sstriker/20261215-actioncache` (`b644810a`, on main `34b0c6cd`): `raw_action_result.go`, `action_result.go`, `successful_action_result.go`, `module_or_repository_context.go`, `configured_rule_target.go`, `computer.json`, `caching_client.go`, `executewithstorage.pr`, `recursive_computer.go`, `cache.pr`, `evaluation.pr`, `pkg/model/command/local_executor.go`, `pkg/remoteexecution`.
- `sstriker/20261215-fvw92-8-replacement` (`c482db94`): the commit messages of steps 5 to 8, and the diff of step 8.
- `sstriker/20261215-query-kg-1-evaluator` (`fe9de013`), `sstriker/20261215-query-kg-fvw92` (`2953462e`), and `docs/query-keep-going.md` in `sstriker/wip`.
- `sstriker/20261215-query-fanout` (`0ff10c69`), `sstriker/20261215-proto-f1` (`2335ca38`), `sstriker/20261215-f1f3-fvw92` (`20de1965`): commit messages.
- #53 as merged in `sstriker/wip` (`c1e04681`): `test_result.go`, `test_summary.go`, the `TestResult` and `TestSummary` messages.
- Bazel `master` on GitHub (§5.1). `bazel.build` could not be reached, so the documentation was read from its sources in the repository (`docs/docs/user-manual.mdx`, `docs/external/repo.mdx`, `docgen/templates/attributes/common/tags.html`, `docs/reference/test-encyclopedia.mdx`), and the Remote Execution API from `remote_execution.proto` in `bazelbuild/remote-apis`.

Not read: `docs/actioncache-failures-findings.md`. Its branch (`sstriker/20261215-actioncache-failures-wip`) did not exist on the remote when this was written. §2 was therefore established independently and should be compared with that note.

## 1. The principles

1. **Cache completed failures**: results where the command ran to completion with a non-zero exit code. Never cache infrastructure failures: a status other than OK, timeouts, failed input downloads, failure to start.
2. **The rerun policy is a hint from what is being run.** A cached failure of a test is executed again by default. A cached failure of another action (a compile error) is returned as is. The client can override.
3. **Hermeticity.** Actions that declare themselves non-hermetic or uncacheable must not get a cached failure back.
4. **Replacement.** The success of a rerun replaces the cached failure. Disagreements between runs are recorded in a flake log.

## 2. Today (question 1)

### 2.1 The three keys

| key | value | on failure | stored |
|---|---|---|---|
| `RawActionResult` | a reference to the outcome-only `Result` (status, exit code, outputs) | an evaluation error only if the scheduler or transport fails, or no result is returned. **Every result a worker returns is a value**, including a status other than OK | yes, always (C: `raw_action_result.go:136-162`) |
| `ActionResult` | exit code and outputs | error if the status is not OK; a non-zero exit code is a value | the value, yes (C: `action_result.go:35-44`) |
| `SuccessfulActionResult` | outputs | error if the exit code is not zero | never: errors are not stored (C: `recursive_computer.go:1620`, `1653-1657`) |

Who asks for what (C: `computer.json`):

- Build actions: `TargetActionResult` → `SuccessfulActionResult` → `ActionResult` → `RawActionResult`. A failed compile is an error from `SuccessfulActionResult` upwards.
- Repository rules and module extensions: `repository_ctx.execute()` and `which()` ask for `ActionResult` and use a non-zero exit code **as data** (`return_code`; `which()` returns `None`). Other calls ask for `SuccessfulActionResult`.
- Tests (#53): `TestResult` asks for `RawActionResult` directly, so that a timeout becomes the status `TIMEOUT` instead of an error. `TestSummary` embeds the values of `TestResult`.

### 2.2 Where a failed result is stored

**Evaluation cache.**

- `RawActionResult` depends on `ActionEncoders` only. Its entries are an initial entry under the key, and a graphlet or value under the key and the hash of that one dependency. So the entry depends on the action, the platform, the timeout and the encoders, and on nothing else of the build (C).
- `ActionResult` is stored under its key and the hash of its dependencies, which includes the value of `RawActionResult` (C: `cache.pr`, `SubsequentLookup.dependencies_hash`).
- **Finding 1: infrastructure failures are stored today.** A worker reports a timeout, a failure to read the action or the input root, a failure to start the command and a failure to capture outputs in `Result.status` (C: `local_executor.go:281-284`, `580-720`). The client does not turn these into errors (C: `pkg/remoteexecution`, `executewithstorage/client.go`). `RawActionResult` stores the result as a value. On the next build the lookup of `RawActionResult` hits, and `ActionResult` reports the same status again without running anything. This is on main, without the action cache, and contradicts principle 1.
- Parents that embed a failure in a value that is stored: only those that treat the failure as data. That is `TestResult`, `TestSummary` and `BuildResult` for a failed or timed-out test (C: `test_result.go:366-384`, which carries a TODO about this), and the repository keys for a non-zero `execute()`. Their graphlets may nest the evaluations of `ActionResult` and `RawActionResult`.
- Parents of a failed build action are errors. Nothing above `ActionResult` is stored.
- Deep entries (fan-out, `05c75b32`) and the index of graphlet hits (F1, `a91ead7d`) are written with a key's other tags. A key that is an error has none. A key that stored a failure as a value has them like any other value (C: commit messages; E: not traced in the code).

**Action cache** (`b644810a`). The key is the platform, the action, its encoders and type, and the timeout (C: `ActionResultTagKeyData`). `b62cad13` stores a result only if its status is OK and its exit code is zero. No failure is stored. Lookups return whatever is stored without looking at it (C: `caching_client.go:111-118`).

### 2.3 What each build sees

"Same parameters" means the same overrides set and chunking parameters, which is what `ActionTagKeyData` holds (C).

| | compile error (exit ≠ 0) | infrastructure failure in `Result.status` | failed or timed-out test (#53) | transport or scheduler error |
|---|---|---|---|---|
| identical rebuild | not run again; the error is rebuilt from the stored `ActionResult` | **not run again** (finding 1) | not run again; `BuildResult` hits at the top | run again |
| edit elsewhere | not run again, as long as the action is the same | not run again | not run again; only the changed tests run | run again |
| second builder, same parameters | as above: storage is shared | as above | as above | run again |
| second builder, other parameters | run again: the evaluation cache misses and the action cache holds no failures | run again | run again | run again |

There is no way to retry a stored failure other than changing the action.

### 2.4 Finding 2: first-value-wins step 8 classifies the wrong key

`c482db94` lets a success win over a failure. Its classifier knows one key type, `ActionResult`, and calls a non-zero exit code a failure (C: `value_classifier.go`). Evaluation errors are not involved, as they are not stored.

The run that differs is observed at `RawActionResult`, which the classifier does not know. A success and a failure of `ActionResult` are never written to the same tag, because the tag depends on the value of `RawActionResult` (§2.2). So (E, from reading; the tests of that commit use synthetic keys where the classified key is the source):

- Two builds run the same action; one fails, one succeeds. Both write `RawActionResult` as a result. The first one is kept. If that is the failure, the other build adopts it.
- The preference for successes is never reached for a real action.

This needs a test at the level of `pkg/model/analysis` before it is relied on. The design below removes the need for the classifier in the evaluator.

### 2.5 Finding 3: tags are not read

`ctx.actions.run(execution_requirements = ...)` is unpacked into a variable that is not used (C: `configured_rule_target.go:2150`, `2175`). The `tags` attribute of a target reaches no action. `ExecuteRequest` has no field for either.

## 3. Where the rerun decision should take effect (question 2)

A failure that must be retried is called **retryable** below: an infrastructure failure always, and a completed failure when the policy for the action says "run again".

### 3.1 (a) In the key of the action result

The key gets a field, RERUN or ACCEPT.

- A field in a key does not stop a lookup from hitting. So (a) is a way to carry the hint, not a mechanism. It needs (b) or (c) below.
- If the client's override is part of the key, successes are stored twice, and the flag changes the keys of everything above. `keep_going` and `fan_out` avoid exactly that by travelling in the action, outside every key (C: `fe9de013`).
- The part of the hint that follows from content, "this is a test", may be in a key. It is the same for every build.

Verdict: use a key field for what the requester declares. Do not put the client's choice in a key.

### 3.2 (b) Do not store retryable failures; taint their consumers

`keep_going` step K1 (`fe9de013`) has `taintedValueState`: the value is returned to consumers, no initial entry, graphlet, value or tag is written, and every key that reads it is tainted as well (C). A lookup that meets a failed or tainted dependency is not usable, so the key is computed. `2953462e` lets tainted keys count as settled under first-value-wins without writing tags (C).

- **Correctness.** Nothing that embeds the failure is stored: no graphlet of a parent, no deep entry, no index entry, no value tag. This holds by construction and needs no rule per mechanism. Settlement, option A′ and fan-out see a key that writes nothing, which they already handle.
- **Hot path.** None. A build without failures does the same lookups and writes the same tags.
- **Fit.** The evaluation cache keeps holding only values that are valid for every build.
- **What it cannot do alone.** A failure that is not stored cannot be returned as is (principle 2 for compile errors), cannot be accepted on request, and leaves nothing to compare a rerun with (principle 4).

### 3.3 (c) Store everything; skip hits that hold a retryable failure

- Lookups go from the top down. A hit on `BuildResult`, `TestSummary`, a deep entry or an index entry returns without ever reaching the lookup of the action. So every entry of every ancestor must carry a mark "rests on a failure", and every lookup must test it.
- After a rerun succeeds, the failure's entry must be replaced, at the right key (finding 2).
- With fan-out, a build must accept marked entries that its own tasks wrote and skip those of earlier builds. That needs an identity of the build in the entry.
- Hot path: one test per hit, which is small. The cost is in the evaluator: a mark in every lookup result, a classifier at lookup, replacement, and the fan-out rule.

Verdict: sound if all of that is built, and by far the largest change to the evaluator.

### 3.4 (d) Recommended: (b) in the evaluation cache, (c) only at the leaf, in the action cache

The action cache is keyed by the action alone and has no ancestors. It is the one place where "skip this hit" is a local decision.

- **Evaluation cache:** stores a result of an action only if every build may use it without asking. Retryable failures are tainted, as in (b).
- **Action cache:** records completed failures as well as successes, with the outcome in the entry. The caching client decides at lookup whether a recorded failure is returned or the action is run. After a run it replaces a failure by a success and reports the disagreement.
- **The key** says how the requester treats failures (from (a), §4.1). **The client's override** travels in the action (§4.4).

| | (a) alone | (b) | (c) | (d) |
|---|---|---|---|---|
| failure never served against policy | no | yes | yes, if every ancestor entry is marked | yes |
| compile error returned without running | n/a | no | yes | yes, from the action cache |
| override in both directions | splits keys | no | yes | yes |
| rerun can be compared with the earlier failure | no | no | yes | yes |
| change to the evaluator | none | one call to taint | marks, lookup classifier, replacement, fan-out rule | one call to taint |
| cost for builds without failures | none | none | one test per hit | none |

What (d) costs: failures are cached only where an action cache is configured. Without one, every failure runs again at every build. That is what Bazel does for failed actions (§5.1), and it is safe.

## 4. The design

### 4.1 What the requester declares

`RawActionResult.Key`, `ActionResult.Key` and `SuccessfulActionResult.Key` get a field next to `execute_request`. It is not part of `ExecuteRequest`, which stays "what is sent to the worker", and not part of the action cache's key. Two requesters of the same action with different declarations share the action cache entry.

| value | set by | completed failure in the evaluation cache | cached failure in the action cache, by default |
|---|---|---|---|
| `FAILURE_IS_ERROR` | build actions (`TargetActionResult`), and repository calls that need success | not stored: tainted | returned as is |
| `EXIT_CODE_IS_DATA` | `repository_ctx.execute()`, `which()` and the other probes | stored, as today | returned as is; a non-zero exit is not a failure here |
| `TEST` | `TestResult` | not stored: tainted | run again |

Two modifiers come from tags (§6):

- `failures_not_cached`: a completed failure is never recorded and never returned from a cache.
- `action_cache_bypass`: no lookup in and no write to the action cache.

For every value: **a result whose status is not OK is tainted and recorded nowhere** (principle 1, and the fix for finding 1). A timeout is in this class, also for tests.

Why `EXIT_CODE_IS_DATA` must stay stored: tainting it would taint the repository, and with it every key of the build that depends on that repository. Toolchain configuration runs probes that are expected to fail.

### 4.2 Evaluation cache

- `Environment` gets one call with which a function declares that its value must not be stored. It sets the same flag as a tolerated failure in K1. `ComputeRawActionResultValue()` calls it for retryable failures and for every completed failure of `FAILURE_IS_ERROR` and `TEST`.
- Nothing else changes. Graphlets, deep entries, the index of graphlet hits, settlement and option A′ are not touched.
- A failed test taints `TestResult`, `TestSummary` and `BuildResult`. The next build evaluates that spine again: passing tests hit, the failed ones reach the action cache.
- The evaluation cache then holds no failure of a build action or a test. A success and a failure never compete for a tag there, so the classifier of `c482db94` is not needed for results of actions. Conflicts that remain are two different successes, or two different results of a probe; first-value-wins handles them as today.

### 4.3 Action cache

- `ActionResultCacheEntry` gets the exit code inline, so that a lookup knows the class of an entry without reading the result. For a success the field is unset and the entry is byte for byte what it is today.
- **Store:** status OK, any exit code. Not with `failures_not_cached` and a non-zero exit code, and not with `action_cache_bypass`.
- **Lookup:**
  - a success is returned;
  - a failure is returned if the policy in effect is "accept";
  - a failure is remembered and the action is run if the policy is "run again".
- **After a run that followed a recorded failure:**
  - success: the entry is replaced, and a flake is reported (failure, then success);
  - the same failure: nothing is written;
  - a different failure (logs with times in them, another exit code): not a flake. The first one stays.
- The policy in effect is the default of §4.1, replaced by the client's choice if it made one (§4.4).

### 4.4 The client's override

- `Action` in `evaluation.pr` gets a field for the cached-failure policy, per class: tests and other actions, each "default", "accept" or "run again". Like `keep_going` it is in no tag key and no evaluation key; a test pins that. Tasks of a fanned-out build carry it.
- The builder hands it to the computer when it creates it for the action, the way the action cache and the credential grant are handed over (C: `ComputerFactory.NewComputer()`, per `WIP.md`).
- **Why a flag outside the keys is sound here.** It only chooses between returning a recorded failure and running the action. A failure is tainted either way. A success is a result of the action that every build may use. So no stored value depends on the flag.
- Flags of `bonanza_bazel`:
  - `--cache_test_results=auto|yes`, as in Bazel: `auto` runs cached test failures again, `yes` accepts them.
  - `--cache_test_results=no` and `--runs_per_test` run tests that passed. That is not about failures and is a later step (§8, step 8).
  - A flag for the other direction, to run cached failures of build actions again. Bazel has none, because it never caches them. Name to be chosen (§9, Q5).

### 4.5 Replacement and convergence (question 3)

**Without first-value-wins.** Tags of the action cache are written such that the last write is kept (C: `a3cfec3b`). A success written after a failure replaces it. A failure written after a concurrent success would overwrite it; the client therefore never writes a failure over an entry it read as a success, which leaves a small window between its lookup and its write (E).

**With first-value-wins.** Storage keeps the value with the highest epoch, and among equal epochs the one written first (C: `55555e5a`).

- Recommended: write failures with epoch zero and successes with the smallest epoch above zero. A success then wins from every failure whatever the order of arrival, the first success wins among successes, and the first failure among failures. It takes one write, no read before it, and replicas converge because the order depends on the values only. This needs one more `ResultTagMode` (E: to be checked with the author of the first-value-wins branch).
- Fallback: the two-step path of `c482db94` (write as a result; if a failure was kept, write again as a replacement), moved from the evaluator to the caching client.
- `UpdateActionResult()` returns the value that storage kept (C: step 4 provides this for tags). If it differs from what the build ran:
  - both are successes: the build continues with the kept one. Adoption happens at the leaf, before anything was computed from the build's own result, so the evaluator has nothing to restart.
  - the build's failure against a kept success: the build continues with the success, and a flake is reported (success, then failure). This is the decision `c482db94` made.

**How every build comes to see the success.**

1. The build that ran the action again writes the success to the action cache, where it replaces the failure, and stores `RawActionResult` in the evaluation cache as usual. There is no failure in the evaluation cache to replace.
2. A later build with the same parameters hits the evaluation cache. One with other parameters hits the action cache.
3. A build that saw the failure before the replacement stored nothing from it.

**Remaining divergence (E).** If the action cache's entry is evicted and the action then fails for a build with other parameters, that build records a failure while the first set of parameters still holds the success in the evaluation cache. This is a flaky action together with an eviction; it is not detected. The action cache is best-effort by design.

**Flake records.** The mechanism of `c482db94` is kept, fed by the caching client instead of by settlement:

- `bonanza_evaluation_flakes_total{direction, key_type}`, with the declaration of §4.1 as one more label;
- a log line of the builder with the action and both results;
- `Result.flakes` of the evaluation, which `bonanza_bazel` prints.

These records last as long as the builder's log and the build's result. A record that is kept with the entry is Q4 in §9.

### 4.6 Fan-out

- A failed build action is an error. It reaches other tasks through `FanOut.failed_keys`, as today.
- A tainted unit is not stored, so a builder that waits for it finds nothing and computes it itself (C: `docs/query-keep-going.md` §4.5). For a failed test that would run the test a second time, because the default for tests is "run again". Tests are not units of fan-out today (#53 is not on the fan-out branch). Before `TestResult` becomes a unit, the value of a tainted unit must travel to the coordinator in the task's result. This is a condition for that step, not part of this design.

## 5. Tests (question 4)

### 5.1 What Bazel does (C, Bazel `master`)

- `--cache_test_results` (`user-manual.mdx`): with `auto`, the default, "Bazel will only rerun a test if any of the following conditions applies: Bazel detects changes in the test or its dependencies / the test is marked as `external` / multiple test runs were requested with `--runs_per_test` / the test failed." With `no`, "all tests will be executed unconditionally." With `yes`, "the caching behavior will be the same as auto except that it may cache test failures and test runs with `--runs_per_test`." And: "The option only affects whether Bazel will use previously saved results, not whether it will save results of the current run."
- `TestRunnerAction.executeUnconditionally()` runs the test if the previous status is not cachable, or `if (cacheTestResults == TriState.AUTO && !status.get().getTestPassed())`, with the comment "Execute unconditionally if the previous test result was a failure, as otherwise we can get stuck forever in the event of a flaky failure."
- `StandaloneTestStrategy`: a failure is cachable only if `isConsideredUserError()`. A test that passed after retries gets the status `FLAKY` and stays cachable.
- The remote cache never receives a failure: `RemoteExecutionService.uploadOutputs` checks `SUCCESS && exitCode() == 0`. A failure returned by a cache is refused: `RemoteSpawnCache.lookup`, "In case the remote cache returned a failed action (exit code != 0) or failed to create a mandatory output, we treat it as a cache miss." So a cached test failure in Bazel exists only in the local action cache of one workspace.
- Remote Execution API: "If the status code is other than `OK`, then the result MUST NOT be cached." It has no rule about a non-zero exit code.
- A failed action is not kept across builds: `ActionExecutionFunctionException` is `Transience.TRANSIENT`, and such a node "will be reevaluated" on the next evaluation.
- Not verified: whether the persistent action cache is written only on success; whether attempts of a flaky test share an action digest.

So Bazel stores results always and decides at lookup, in a local cache. §4 does the same at the only place in Bonanza where a lookup is local to one action.

### 5.2 How the hint flows

- `TestResult` builds the key of `RawActionResult` itself (C: `test_result.go:340-357`). It sets `TEST`. No other key needs to know.
- `TestSummary` and `BuildResult` need no change. They become tainted when a test did not pass.
- The tags of the test target (`external`, and those of §6) are added to `ConfiguredTarget.Value.Test`, which `TestResult` already reads for size and timeout.

**Unlike Bazel:**

- A cached test failure is shared between users, and `--cache_test_results=yes` returns one that another user's build recorded.
- A timeout is never recorded, so `yes` does not return a cached timeout.
- A test that fails for one build and passes for a concurrent one is reported as passed, with a flake record (§4.5; Q3 in §9).

## 6. Hermeticity tags (question 5)

Bazel's meaning is quoted from `tags.html` and checked in `Spawns.java`, `ExecutionRequirements.java` and `TargetUtils.java` (C). Bonanza has no local execution, no sandbox choice and no separate upload of outputs: a worker always writes outputs to storage. Most of these tags are used in practice to avoid uploading large outputs or to force local execution, not to state that an action is non-hermetic. The mapping keeps what each tag says about trusting a cached result.

| tag | Bazel | Bonanza: action cache | Bonanza: evaluation cache | deviation |
|---|---|---|---|---|
| `no-cache` | "never being cached (locally or remotely)"; "Skyframe or the persistent action cache, are not affected" | bypass | success stored; failure never | **Unlike Bazel:** the evaluation cache plays the part of Skyframe but is shared, so a success is reused by other users |
| `no-remote-cache` | "never being cached remotely (but it may be cached locally; it may also be executed remotely)" | bypass | as `no-cache` | as `no-cache` |
| `no-remote-cache-upload` | disables the upload part of remote caching | no effect on successes; failures not cached | failure never | **Unlike Bazel:** there is no upload to skip |
| `no-remote` | `no-remote-cache` and `no-remote-exec` | as `no-remote-cache` | as `no-cache` | **Unlike Bazel:** execution stays remote |
| `no-remote-exec` | "never being executed remotely (but it may be cached remotely)" | none | none | **Unlike Bazel:** ignored; there is nowhere else to run |
| `local` | no remote cache, no remote execution, no sandbox; deprecated in the source | as `no-cache` | as `no-cache` | as `no-remote` |
| `requires-network` | allows network access in the sandbox; no effect on caching | failures not cached | failure never | **Unlike Bazel:** read as a declaration of non-hermeticity (principle 3). Successes are cached, as in Bazel |
| `block-network` | blocks network access in the sandbox | none | none | whether workers enforce it is outside this design |
| `external` (tests) | "force test to be unconditionally executed (regardless of `--cache_test_results` value)" | bypass | always tainted, also when passed | none in effect |
| `exclusive`, `exclusive-if-local`, `manual`, `no-sandbox`, `requires-fakeroot`, `supports-workers`, `cpu:` | scheduling, sandboxing, target selection | none | none | |
| `flaky` (attribute) | up to three attempts | none | none | retries are not designed here; a pass after a failed attempt belongs in the flake record |

`no-network` and `no-cacheable` were not found in Bazel's sources.

Principle 3 is met by every row that declares non-hermeticity or uncacheability: no failure is recorded and none is returned.

**Plumbing.**

- `ctx.actions.run()` and `run_shell()`: `execution_requirements` is reduced to the declaration of §4.1 and stored in `TargetActionDefinition`. The dict itself is not stored, so a tag without meaning for Bonanza changes no key.
- Tags of the target are merged in, as Bazel does by default (`incompatible_allow_tags_propagation` is true), for the prefixes of `TargetUtils.legalExecInfoKeys`: `block-`, `requires-`, `no-`, `supports-`, `disable-`, `cpu:`, `resources:`, and `local`.
- `TargetActionResult` copies the declaration into the key it requests. `TestResult` does the same from the test's tags; Bazel applies tags of tests regardless of the propagation flag.
- `--modify_execution_info` is not supported at first.

## 7. Repository rules and `execute()` (question 6)

- Results of `repository_ctx.execute()`, `which()` and the path probes depend on the host and are stored today under keys that hold only the action, in the evaluation cache, and successes also in the action cache (C: comment in `raw_action_result.go:87-94`).
- They are `EXIT_CODE_IS_DATA` (§4.1). A non-zero exit is an answer and is stored in both caches. `b62cad13` stopped recording such answers in the action cache; with the exit code in the entry they are recorded again.
- A status other than OK, including a timeout of `execute()`, is no longer stored (finding 1). It fails the repository as today, and the next build runs it again.
- No rerun policy applies. The override of §4.4 does not touch these keys.
- Bazel (C: `repo.mdx`, `RepositoryFetchFunction.java`): results of `execute()` are not cached per call. A whole repository is reused only if the rule declares it reproducible and is not `local`; `configure = True` marks rules that inspect the system and are refetched on `bazel fetch --force --configure`.
- **Unlike Bazel:** a probe of the host is reused until the action changes. Making host state part of the action is the work of #87 (named repo platforms, `--repo_platform_env`). A way to ask for fresh probes, the counterpart of `--force --configure`, is the same mechanism as `--cache_test_results=no` (§8, step 8) and is not designed here.

## 8. Recommendation (question 7)

One design: §4. In short: taint in the evaluation cache, policy in the action cache, declaration in the key, override in the action.

### 8.1 Steps

The work needs K1's tainted keys and the action cache. First-value-wins is needed only for step 6. Proposed base: main + #92, then F1/F3, then first-value-wins (`sstriker/20261215-f1f3-fvw92`), then `keep_going` on it (`sstriker/20261215-query-kg-fvw92`), then the action cache rebased onto that, then #53. Steps 1 to 5 can be developed on `fe9de013` plus the action cache if first-value-wins is not ready.

| step | change | needs | tests |
|---|---|---|---|
| 0 | Tests that pin today's behaviour: finding 1, and finding 2 at the level of `pkg/model/analysis` | action cache; step 8 of first-value-wins for finding 2 | a result with a status other than OK is served from the evaluation cache; two builds with a success and a failure of one action |
| 1 | `Environment`: declare a value as not to be stored | K1 | a key that declares it writes no tag; its consumers write none; under first-value-wins it settles |
| 2 | `RawActionResult` taints every result whose status is not OK | 1 | timeout, failed input and failure to start run again at the next build and store nothing |
| 3 | The declaration in the three keys; build actions and repository calls set it; completed failures of `FAILURE_IS_ERROR` are tainted | 2 | key references of `EXIT_CODE_IS_DATA` and of successes are pinned; a compile error stores no tag in the evaluation cache |
| 4 | Action cache: exit code in the entry; completed failures recorded; lookup by policy; `Action` field and client flags | 3 | the table of §4.3 as unit tests of the caching client; the field is in no tag key; a recorded compile error is returned without running; with the flag it runs |
| 5 | #53: `TestResult` sets `TEST`; `--cache_test_results=auto|yes` | 4, #53 | a failed test runs again and passing ones do not; with `yes` nothing runs; `TestSummary` and `BuildResult` of a run with a failed test store no tag |
| 6 | Action cache tags as results, with class order; kept value returned and adopted; flakes reported by the caching client; the classifier for `ActionResult` removed | 4, first-value-wins | both arrival orders of a success and a failure end at the success; two successes end at the first; one flake per direction; no restart in the evaluator |
| 7 | Tags and `execution_requirements` (§6) | 3, 5 | one test per row of the table; an unknown tag changes no key |
| 8 | Later: `--cache_test_results=no`, `--runs_per_test`, fresh host probes, through a value in the key that the client chooses per run, with tainted results | 5 | separate design |

### 8.2 Performance gate

On a cold and a warm build of bb-storage without failures, before and after step 4, and again after step 6:

- the numbers of `ResolveTag` and `UpdateTag` calls and of objects written are **equal**, not merely close;
- no extra object is read per action cache hit;
- wall time and builder CPU are within the noise of three runs.

With failures (one compile error; one failed test in a suite of passing ones), on the rebuild:

- no action is run for the compile error; the builder does at most one resolve in the evaluation cache and one in the action cache for it;
- only the failed test runs;
- fewer tags are written than before.

Step 6 adds: the count of keys evaluated again stays zero for a conflict at an action.

### 8.3 Migration

Entries written before step 2 may hold infrastructure failures, and entries written before step 3 hold completed failures of build actions. They are found under keys that do not change if the declaration's default is the zero value. See Q1.

## 9. Open questions for the user

| # | question | recommended answer |
|---|---|---|
| Q1 | Should the declaration have a zero value that means "build action", which keeps existing keys and their stale failures, or must every requester set a non-zero value, which makes every action key miss once? | Non-zero for all. With the action cache deployed, the miss costs one resolve per action and no execution, and it removes every stored failure at once. Do this after the action cache has been filled. |
| Q2 | Is it acceptable that failures are cached only where an action cache is configured? | Yes. Without one, failures run again, as in Bazel. The alternative is to keep `FAILURE_IS_ERROR` failures in the evaluation cache, which brings back the classifier, replacement in the evaluator and a lookup that skips. |
| Q3 | A build's own run failed, and a concurrent build stored a success first. Report the success? | Yes, with a flake record, as `c482db94` decided. An action that is hermetic has one result, and a build a second later would have had the success as a hit. |
| Q4 | Should a flake be recorded with the action's entry, so that later builds can show it, in addition to the metric, the log and the build's result? | Not now. It makes the entry depend on history, which conflicts with first-value-wins among successes. Revisit when there is a consumer. |
| Q5 | Name and scope of the flag that runs cached failures of build actions again. | `--rerun_cached_failures`, off by default, for all classes except `EXIT_CODE_IS_DATA`. |
| Q6 | Should `no-cache` and `local` also forbid reuse of a success from the evaluation cache? | No. Bazel leaves Skyframe out of `no-cache`, and tainting every success would keep everything above such an action from being stored. `external` covers the case where a rerun at every build is wanted. |
| Q7 | Should `requires-network` be read as non-hermetic? | Yes, for failures only. It is the one tag in common use that says the result depends on something outside the action. |
| Q8 | Encode "a success wins" as an order of epochs, or keep the two-step replacement? | The order of epochs, if the author of the first-value-wins branch confirms that a constant epoch above zero is a valid use. |
| Q9 | Should a timeout of a test be recorded as a completed failure, so that `--cache_test_results=yes` can return it? | No. Principle 1 names timeouts, and a worker cannot tell a slow test from a busy host. |
