# Working on this fork

This is a fork of buildbarn/bonanza (now bonanzabuild/bonanza). Changes go upstream as small PRs, each on its own branch cut from `upstream/main`. Never include this file in a PR to upstream.

We have maintain access to bonanzabuild/bonanza, but never merge, approve or land our own PRs: Ed lands them. Use the access to read CI results and PR state. PR branches stay on the fork.

## How upstream reviews (learned from Ed Schouten's reviews)

Follow this reasoning before opening or updating an upstream PR. Each point comes from review feedback.

- **Check upstream first.** Before fixing a bug, check whether `upstream/main` already fixed it. Drop anything a rebase made redundant. In #30, a duplicated block was left over from a rebase onto a commit that already fixed the first crash.
- **Ask whether Bazel's full behaviour is actually needed.** Some features are leftovers from WORKSPACE (for example, `maybe()` calling `native.existing_rule()`). If nothing in the Bzlmod world depends on the detail, the simplest behaviour that keeps rules working is preferred (#38: always return `None`).
- **Fix the caller, not bonanza, for deprecated or undocumented APIs.** When a ruleset uses an API such as `Label.workspace_name` or `config_feature_flag()`, send a fix to that ruleset instead of adding a compatibility shim. This also helps the Bazel team. Fall back to a shim only if upstream won't take the fix (#39, #59). Decide with the procedure in "Supporting a Bazel feature" below.
- **Don't trade core properties for a ruleset quirk.** Check whether the ruleset has already removed the pattern before supporting it in bonanza. In #48, supporting recursive values would have made a value's encoding depend on visit order and broken `model_core.Patch()`, while rules_python had already fixed the trigger.
- **Be compatible with definitions, not with how Bazel executes them.** Don't copy Bazel misfeatures such as running every test through a shell wrapper. Check what the definition actually requires (for tests, the Test Encyclopedia). But don't trim the environment that real code relies on: bare tests and wrappers that start other executables assume `RUNFILES_DIR`, `TEST_SRCDIR`, `TEST_TMPDIR` and the like are set and absolute, so keep every variable Bazel sets and make its paths absolute (#53). Prefer a small, explicit mechanism in the component that has the information (#53: only the runner knows the absolute build directory, so bb-remote-execution#303 lets the runner expand it).
- **Give every value exactly one encoding.** Prefer a structured representation over escape syntax: bb-remote-execution#303 stores strings as a literal prefix plus parts that are each a typed directive followed by a literal suffix, so nothing needs escaping. When a protocol change makes old peers misinterpret requests, renumber the fields so they reject them instead.
- **Derive, don't hand-maintain.** If data already exists somewhere in the tree, generate from it instead of keeping a handwritten copy. In #40, command-line flags are read from `bazel_tools/command_line_option/BUILD.tools`. The goal: "we never need to look into this going forward".
- **Finish the sweep.** When a general mechanism replaces special cases, remove the special cases it makes redundant in the same change (#40: explicit flag definitions that now duplicate build-setting overrides). This includes older mechanisms the new one covers: in #49, `--repo_env` made the repo platform's `repository_os_environ` redundant, so it went.
- **Put an invariant in one place.** Factor shared logic out so the rule holds on every code path. In #37, every `MODULE.bazel` parse in `pkg/model/analysis` injects the implicit `bazel_tools` dependency, not just one call site.
- **Use the data structures as designed.**
  - Use `sort.Find()` on sorted lists.
  - Use `btree.Find()` on B-trees, adding a first-key summary if one is missing, even when that changes a storage format.
  - Don't settle for a linear scan with a TODO when a lookup by key is common (#35).
  - Document ordering guarantees in the `.proto` or `.pr` file.
- **Store lists as B-trees, the way the rest of the system does** (#49).
  - Use the type that already exists for the data, even in `BuildSpecification`. Inconsistent representations of the same list are what Ed objects to. In #49, `--repo_env` became an `EnvironmentVariableList` that commands embed as is, instead of a plain repeated field that each consumer converted.
  - Build: `btree.NewBuilder(ctx, btree.Options{Capturer, Encoder, ChunkingParameters}, summarizer)`, `PushLeaf()` in sorted order (it takes ownership), then `FinalizeList()`, and embed the result with `btree.BuildAll(list.Merge(patcher))`. In the analysis package, `newActionBTreeOptions()` gives the options for lists that end up in commands.
  - Encode the objects with the encoders of whoever reads them: action encoders for anything a worker reads (commands and what they embed), analysis encoders for analysis values.
  - Summarizer: `btree.NoSummarizer` only for lists that are always read in full. If lookups by key are needed, add a first-key summary and use `btree.Find()` (see above).
  - Read with `btree.AllLeaves(ctx, reader, root, &errIter)` and check `errIter` after the loop. Readers live in `ActionReaders` (action_encoders.go) and `Readers` (analysis_encoders.go); add one there if the list type has none.
  - To pass a list on, embed it with `model_core.Patch(e, model_core.Nested(m, m.Message.GetList()))`. Don't decode it and build a new one.
- **Call the primitive directly.**
  - Don't wrap a single library call (`btree.Find()`, `sort.Find()`, `spill.GetList()`) in a helper method or type just to give it a nicer name. Write the call at the place that needs it, so the reader sees the data structure being used.
  - Factor code out only when several callers share it, or when it carries an invariant (see above). In #35, Ed asked for `getenv()` to call `btree.Find()` itself instead of going through a `lookup()` method that had no other caller.
- **Keep compute functions narrow.**
  - A function that exposes data from `BuildSpecification` is a pure lookup (`"isLookup": true` in `computer.json`). Don't mix it with other dependencies (#49).
  - Give expensive, reusable work its own function, keyed by its inputs only, so its result is reused when the caller misses the cache. In #52, Ed asked for an `ArchiveContents` function (archive file plus format) underneath `HTTPArchiveContents` and `repository_ctx.extract()`.
- **Minimise restarts in compute functions.**
  - Request all dependencies (`e.Get…()`) at the top of the function, before doing work.
  - Return `evaluation.ErrMissingDependency` once, after all of them have been requested, so a single restart discovers every missing dependency (#35).
- **Use the existing helpers.** For example, `util.Must()` instead of `if err != nil { panic(err) }` (#50).
- **Use bonanza's path library, not Go's.** Don't use `path` or `path/filepath` for build or host paths. Use `pkg/filesystem/path` (parsers, `path.Resolve()`) and `model_starlark.PathResolver`/`BarePath`, so the path format is chosen in one place and Windows can be supported later (#55).
- **Answer a question about code with a proposed change.** When a reviewer asks what code is for, or says they'll look into it themselves, explain it and push a concrete improvement as a new commit in the same round, offering to revert. Don't park it waiting for them (#55).
- **Leave a TODO for known future concerns** instead of pretending they don't exist. In #36, `module_ctx.facts` has a TODO to revisit it once lockfiles are supported.

## Supporting a Bazel feature

Before implementing a Bazel builtin, attribute or behaviour that bonanza lacks, find out whether bonanza should have it at all. This is Ed's test from #59: if a pattern is widespread, bonanza must support it, because fixing dozens of modules is impossible. If it is rare, and (a) the callers' code gets nicer without it and (b) their maintainers would likely accept the change, fix the callers instead.

1. **Status.** Check whether it's documented on bazel.build (Build Encyclopedia, Starlark API reference). Check whether it's deprecated, behind an `--incompatible_*` flag or slated for removal. Look at Bazel issues and discussions for its status and for complaints. Undocumented counts against a feature as much as deprecated does: Ed's argument in #59 was that `config_feature_flag()` is "completely undocumented".
2. **Reach.** Search for real uses across GitHub and count distinct repositories, not hits:
   - Code: `gh api -X GET search/code -f q='config_feature_flag language:Starlark' --jq '[.items[].repository.full_name] | group_by(.) | map("\(length) \(.[0])") | .[]'`. This reaches all of public GitHub, a page of 30 at a time. Discount copies of Bazel's own source and toy repositories. For #59 that left rules_android and a handful of small projects.
   - Issues and PRs: `gh api -X GET search/issues -f q='<term> repo:bazelbuild/bazel is:issue'` (the query must contain `is:issue` or `is:pull-request`).
   - Also grep the `external/` directories of real builds (bonanza, bb-storage), which show what we need today.
3. **Decide.** Widespread or impossible to replace: implement it in bonanza. Rare and replaceable: send the fix to the callers, carry a patch in our own builds meanwhile (as bb-storage does for rules_android), and keep the bonanza PR open as a tracking issue until upstream merges, or close it if Ed prefers.
4. **Show the evidence.** Put the status, the search with its counts, and links to fixes sent upstream in the PR description, so the decision rests on data and the reviewer doesn't have to redo the search.

## Style of PRs and replies

- Keep PRs to one logical change. A review fix is a new commit on the PR branch. Don't force-push over commits that were already reviewed.
- Descriptions say what was broken, how to reproduce it, and what changed. Include the failing output when there is one.
- Comments:
  - Describe only the thing the comment is attached to. Don't restate details that belong to other code, such as the default a caller picks or a constant's value elsewhere: they go stale when that code changes. Say where the behaviour lives instead ("If unset, build() creates its own"), and document the detail at the place that implements it.
  - Keep them succinct and to the point: what it does and why, in as few sentences as possible.
  - Never narrate how the code got here (earlier attempts, what was tried, what changed in review). That belongs in the commit message or PR, not in the code.
- Before pushing, run what upstream's lint job checks: `buildifier` formatting on changed BUILD files, `gofumpt -l -extra` and `golint`. `bazel run @com_github_buildbarn_bb_storage//tools:reformat` doesn't build in the sandbox, so install the tools with `go install` at the versions in `go.mod`. A plain `golint` reports "receiver name ... for invalid-type" on generic code; these are false positives that upstream's patched build doesn't report, so only look at new findings. #40 went red because buildifier wanted genrule `srcs` before `outs`.
- Replies are short and direct. Say what changed and where. When pushing back, give the concrete trade-off (such as a format change that affects workers) and offer to do it separately.
