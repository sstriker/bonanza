# Branches of the sstriker/bonanza fork

Audit of 11 December 2026, covering the 130 branches of the fork and two
branches on bonanzabuild/bonanza (`sstriker/20261210-contributing` and
`sstriker/tag-bloom-filter`, marked `upstream:` below). Each branch is
compared with upstream `main` at 38c468bf. For each branch it gives the
status and a proposed action. Nothing was deleted or rewritten.

## Summary

| Category | Branches | Commits authored "Claude" |
|---|---:|---:|
| 1. Open PR head | 5 | 0 |
| 2. Merged upstream | 33 | 62 |
| 3. Superseded | 63 | 105 |
| 4. Unmerged work, no PR | 6 | 24 |
| 5. Archive or snapshot of fork main | 10 | 357 |
| 6. Scratch | 4 | 18 |
| 7. Other: current work and tooling | 11 | 0 |
| **Total** | **132** | **566** |

All five open PR heads and all eleven branches of current work already have
no commits authored "Claude". Every "Claude"-authored commit is on a
branch in category 2, 3, 4, 5 or 6.

### Worth keeping

1. **`--repo_forbid_host_access`**: commit 55e75cdc on
   `sstriker/host-dependencies` (rebased as d465a136 on
   `sstriker/host-dependencies-69`, which is otherwise superseded). It
   lets a build declare that a repository rule may not run commands, read
   paths outside the input root or leave symlinks into the host. The other
   three commits of that branch became #87, but this one did not, and
   #87's `--repo_strategy` decides
   *where* a rule runs, not *whether* it may touch the host. Worth a
   follow-up PR on top of #87.
2. **Bloom filters for absent tags**: commit 3b40a820 on
   `upstream:sstriker/tag-bloom-filter`. It answers lookups of tags that
   don't exist without a round trip to the shards. It is not in #77 or any
   of the 20261211 PoC branches. Worth re-measuring on top of #77.
3. **Resolving tags with contents and bounded push caching**: commits
   1704f954 and c6379487 on `sstriker/resolve-with-contents`. This is the
   same read-path problem as PoC F1 and F3. Compare them before discarding.
4. **Module extensions with the same name**: the single commit on
   `claude/upstream-same-named-extensions`. rules_rust 0.69 declares two
   extensions named `i`, and main still rejects that with "colliding
   names". It is a real gap, but the commit is 268 commits behind and
   touches `module_extension_repos.go` heavily, so it will likely have to
   be reimplemented, using the commit as reference.
5. **Configurable worker synchronization timeout**: the single commit on
   `claude/pr2/scheduler-sync-timeout`. Main still hard-codes
   `WorkerWithNoSynchronizationsTimeout: time.Minute` in
   `cmd/bonanza_scheduler`. A small PR, useful for loaded demo deployments.
6. **Graphlet record and replay harness**: 1ce208eb on
   `claude/graphlet-replay-harness-92`, already authored by Sander Striker. It is a
   tool for evaluating hoisting changes such as #92, and it is not in the
   perf or PoC branches. Keep it as is.
7. **`ctx.actions.compose()` (composed files)**: the five commits on
   `claude/composed-files`. A Bonanza-specific feature for relink-style
   segment lists, not in main. Keep it only if the relink work continues.
8. **Reference material in the July archive.** `claude/gifted-heisenberg-oerwft`
   contains:
   - 13 `CLAUDE.md` commits from 4 to 6 December with upstream review
     guidelines (lessons from Ed's reviews, lint checks, comment style).
     These are worth saving as notes.
   - The July fork main (`archive/fork-main-2026-07`), whose features are
     still missing from main: `testing.analysis_test()` and
     `rule(analysis_test = True)`, `ctx.actions.template_dict()`,
     `ctx.runfiles(skip_conflict_checking = ...)`, a semantics version in
     cache tag keys, `CcSharedLibraryHintInfo`, and the e2e smoke-test
     project.

   That history has no merge base with current main, so it is only good for
   reference and reimplementation.

Everything else has either landed upstream (sometimes in revised form or
by hand rather than through the PR), been replaced by a later branch or PR,
been fixed differently upstream, or become obsolete.

### Proposed action per category

| Category | Proposed action |
|---|---|
| 1. Open PR head | Keep as is. Authorship is already Sander Striker's. |
| 2. Merged upstream | Delete. Main has the change; rewriting authorship would only touch dead history. |
| 3. Superseded | Delete. |
| 4. Unmerged work, no PR | Rewrite authorship only for what is pursued (items 1 to 5 and 7; for item 1, cherry-pick 55e75cdc under Sander Striker's authorship onto the #87 branch), as part of rebasing onto main or #77, which is needed anyway. Then open PRs or keep them as branches. Delete the rest. |
| 5. Archive or snapshot | Keep at most one archive: `claude/gifted-heisenberg-oerwft` (a superset of `archive/fork-main-2026-07`), renamed under `archive/` and with authorship rewritten if needed, or saved outside the fork as a bundle. Delete the other eight archive branches. For `main` and `claude/fork-main-on-upstream`, see below. |
| 6. Scratch | Delete. |
| 7. Other: current work | Keep as is. These branches are Sander Striker's and active. |

### The fork's `main`

`main` (equal to `claude/fork-main-on-upstream`, 4eee57cf) is upstream main
as of 22 November (268 commits behind) plus three commits authored "Claude"
that add `.claude/settings.json`, `.claude/hooks/session-start.sh` and
`.claude/hooks/provision-bazel-deps.sh`. The hook's assumptions are out of
date:

- It says `releases.bazel.build` and `dl.google.com` are blocked, and works
  around that by fetching Bazel from the GCS bucket and setting
  `BAZELISK_FORMAT_URL`. Both hosts are reachable now.
- `provision-bazel-deps.sh` applies root-module patches and fixes bazel_lib.
  Main now handles both itself (`patches/`, #67, and #86 for `to_label()`).

**Proposed action:** reset the fork's `main` to upstream `main`, dropping
the three commits, and delete `claude/fork-main-on-upstream`. If
development environments still need provisioning, that belongs in the
environment's setup script rather than in the repository. If it is wanted
in the repository, a new, minimal hook under Sander Striker's authorship
replaces it. Neither path needs the old commits.

## How this was determined

- **Ahead / behind:** `git rev-list --count` against upstream `main`.
- **"Claude":** the number of commits in `main..branch` whose author name
  is `Claude`.
- **PR:** matched by head SHA (`refs/pull/N/head`), otherwise by patch-id
  overlap with the PR's commits. PR states come from the GitHub search API.
  "closed" means closed unmerged. Three closed PRs (#38, #49 and #52) did
  land, by hand or through #66.
- **In main:** whether `git merge-tree upstream/main branch` produces
  upstream main's tree unchanged. "no, conflicts" is common for PRs that
  were squash-merged with review edits and then built on.
- **Patch-eq.:** the number of commits that `git cherry` finds
  patch-equivalent in main, out of the branch's non-merge commits.
- **Superseded or obsolete:** checked against main's code. For example,
  `cc_internal.freeze()`, `leasesMapLeaseCompletenessDuration` and the
  `patches/grpc` and `patches/rules_python` patches.

## All branches

### 1. Open PR head (5)

| Branch | Last commit | Ahead / behind | "Claude" | PR | In main | Patch-eq. | Description and notes |
|---|---|---|---:|---|---|---|---|
| `claude/bazel-lib-to-label` | 2026-12-08 | 1 / 34 | 0 | #86 open | no | 0/1 | Patch bazel_lib's to_label() to resolve labels in the caller's repo. Head of the open PR. |
| `claude/config-feature-flag` | 2026-12-06 | 1 / 55 | 0 | #59 open | no | 0/1 | Add config_feature_flag(). Head of the open PR. |
| `claude/test-command` | 2026-12-09 | 11 / 27 | 0 | #53 open | no, conflicts | 0/6 | Add support for "bazel test". Head of the open PR. |
| `sstriker/object-kind-metrics` | 2026-12-10 | 2 / 11 | 0 | #78 open | no | 0/2 | Write objects through typed MessageObjectWriters, and report object pool metrics by kind. Head of the open PR. |
| `sstriker/storage-batching` | 2026-12-10 | 6 / 13 | 0 | #77 open | no | 0/6 | Reduce the CPU usage of storage during cold builds. Head of the open PR. |

### 2. Merged upstream (33)

| Branch | Last commit | Ahead / behind | "Claude" | PR | In main | Patch-eq. | Description and notes |
|---|---|---|---:|---|---|---|---|
| `claude/archive-formats` | 2026-12-06 | 2 / 55 | 2 | #50 merged | no, conflicts | 0/2 | Support all tarball formats recognized by Bazel. Squash-merged with review edits. |
| `claude/aspect-ctx-features` | 2026-12-06 | 1 / 55 | 1 | #60 merged | yes | 1/1 | Add ctx.features and ctx.disabled_features to aspects. |
| `claude/cache-lookup-queue` | 2026-12-05 | 3 / 77 | 3 | #44 merged | no, conflicts | 0/3 | Process cache lookups in a separate evaluation queue. Squash-merged with review edits. |
| `claude/cc-objs-dir` | 2026-12-06 | 1 / 55 | 1 | #56 merged | yes | 1/1 | Place C++ compilation outputs in the target's _objs directory. |
| `claude/cc-tool-with-features` | 2026-12-05 | 1 / 64 | 1 | #51 merged | yes | 1/1 | Match the with_features of tools of C++ action configs. |
| `claude/command-string-templates` | 2026-12-06 | 3 / 46 | 0 | #64 merged | no, conflicts | 0/3 | Add string templates to arguments and environment variables of commands. Squash-merged with review edits. |
| `claude/exec-starlark-flags` | 2026-12-05 | 2 / 64 | 2 | #45 merged | yes | 0/2 | Propagate universally scoped build settings into exec configurations. |
| `claude/merged-directory-leak` | 2026-12-06 | 1 / 55 | 1 | #57 merged | yes | 1/1 | Discard directory nodes when creating a merged directory fails. |
| `claude/module-extension-repos-leak` | 2026-12-06 | 1 / 55 | 1 | #61 merged | yes | 1/1 | Discard repos declared by module extensions that fail. |
| `claude/module-source-symlink-check` | 2026-12-10 | 4 / 13 | 4 | #66 merged | yes | 4/4 | Implement repository_ctx.extract() and rename_files on top of a separate ArchiveContents function. |
| `claude/pr-import-path` | 2026-12-06 | 1 / 55 | 1 | #62 merged | yes | 1/1 | Don't derive import paths of .pr files from File.short_path. |
| `claude/pr2/bazel-tools-mvs` | 2026-12-03 | 2 / 117 | 2 | #37 merged | yes | 0/2 | Let the dependencies of bazel_tools take part in version selection. |
| `claude/pr2/cli-commands` | 2026-12-03 | 1 / 117 | 1 | #41 merged | yes | 1/1 | Stop bonanza_bazel from crashing on the help, clean and run commands. |
| `claude/pr2/cli-native-flags` | 2026-12-04 | 3 / 117 | 3 | #40 merged | no, conflicts | 0/3 | Accept native build flags on the command line and in bazelrc files. Squash-merged with review edits. |
| `claude/pr2/existing-rule-module-extensions` | 2026-12-05 | 3 / 117 | 3 | #38 closed | no, conflicts | 0/3 | Let native.existing_rule() and existing_rules() work in module extensions. PR shows closed, but landed directly (166914df and related commits). |
| `claude/pr2/option-defaults` | 2026-12-03 | 1 / 117 | 1 | #34 merged | no, conflicts | 1/1 | Use Bazel 9's defaults for several command line options. |
| `claude/pr2/persistent-epoch-list` | 2026-12-03 | 2 / 117 | 2 | #30 merged | yes | 0/2 | Fix crashes in PersistentEpochList when all epochs disappear. |
| `claude/pr2/pickqueue-remote` | 2026-12-03 | 1 / 117 | 1 | #31 merged | no, conflicts | 1/1 | Fix HTTP fetches being run on the local evaluation queue. |
| `claude/pr2/repo-ctx-bazel9` | 2026-12-03 | 2 / 117 | 2 | #36 merged | no, conflicts | 0/2 | Add Bazel 9's repository_ctx and module_ctx APIs. Squash-merged with review edits. |
| `claude/pr2/retire-options` | 2026-12-03 | 3 / 117 | 3 | #33 merged | no, conflicts | 3/3 | Remove command line options and stubs that Bazel no longer has. |
| `claude/pr2/settings-bzl-format` | 2026-12-03 | 1 / 117 | 1 | #32 merged | yes | 1/1 | Fix the error message of string command line option settings. |
| `claude/repo-env` | 2026-12-06 | 7 / 44 | 7 | #49 closed | no, conflicts | 0/5 | Add --repo_env and implement getenv() on top of it. PR shows closed, but landed directly as e245341b. |
| `claude/rules-cc-0.2.22` | 2026-12-06 | 1 / 55 | 1 | #63 merged | yes | 1/1 | Add cc_common.empty_variables(). |
| `claude/rules-cc-patch` | 2026-12-08 | 1 / 34 | 1 | #85 merged | yes | 1/1 | Regenerate the rules_cc patch against the version that is selected. |
| `claude/single-version-override` | 2026-12-05 | 2 / 64 | 2 | #46 merged | no, conflicts | 0/2 | Support single_version_override(version = ..., registry = ...). Squash-merged with review edits. |
| `claude/storage-watermark-free-space` | 2026-12-05 | 3 / 79 | 3 | #43 merged | no, conflicts | 0/3 | Account for free space when computing the watermark lookahead. Squash-merged with review edits. |
| `sstriker/lease-record-offset` | 2026-12-09 | 2 / 34 | 2 | #84 merged | yes | 0/2 | Read leases from the right offset in block device backed lease records. |
| `sstriker/proto-toolchain-resolution` | 2026-12-09 | 1 / 34 | 1 | #75 merged | yes | 1/1 | Enable proto toolchain resolution, like Bazel 9 does. |
| `sstriker/registered-toolchains-btree` | 2026-12-09 | 2 / 34 | 2 | #70 merged | no, conflicts | 0/2 | Store registered toolchains as B-trees. Squash-merged with review edits. |
| `sstriker/renewal-cutoff` | 2026-12-09 | 1 / 32 | 1 | #95 merged | yes | 1/1 | Only renew leases of objects that are about to be overwritten. |
| `sstriker/tag-key-encoding` | 2026-12-09 | 2 / 34 | 2 | #79 merged | yes | 0/2 | Encode and parse tag signature public keys without ASN.1. |
| `sstriker/worker-removal-race` | 2026-12-09 | 3 / 34 | 3 | #76 merged | yes | 0/3 | Invalidate worker build directory names before they are reused. |
| `upstream:sstriker/20261210-contributing` | 2026-12-10 | 1 / 13 | 1 | #88 merged | yes | 1/1 | Add CONTRIBUTING.md. |

### 3. Superseded (63)

| Branch | Last commit | Ahead / behind | "Claude" | PR | In main | Patch-eq. | Description and notes |
|---|---|---|---:|---|---|---|---|
| `claude/action-cache-proto` | 2026-12-11 | 6 / 7 | 0 | - | no, conflicts | 1/6 | Panic if a function returns a value despite missing dependencies. Its last commit is patch-equivalent to the tip of sstriker/20261211-proto-actioncache; the rest is #92. |
| `claude/archive-contents-rework` | 2026-12-08 | 4 / 34 | 4 | - | no, conflicts | 0/4 | Check symlink escapement of module source archives, not of all HTTP archives. Earlier version of #66 (merged). |
| `claude/archive-contents-rework-main` | 2026-12-09 | 4 / 29 | 4 | - | no, conflicts | 0/4 | Check symlink escapement of module source archives, not of all HTTP archives. Earlier version of #66 (merged). |
| `claude/graphlet-hoist-large` | 2026-12-05 | 1 / 64 | 0 | #47 closed | no, conflicts | 0/1 | Hoist dependencies that have a large hoisted closure. #47 closed in favour of #92 (hoisting by value height and size). Only the first commit of #92 is in main. |
| `claude/graphlet-replay-harness` | 2026-12-10 | 1 / 7 | 1 | - | no | 0/1 | Add a graphlet record/replay harness for RecursiveComputer. Replaced by graphlet-replay-harness-92, the same harness ported onto #92 and authored by Sander Striker. |
| `claude/host-path-capture` | 2026-12-06 | 4 / 55 | 4 | #55 closed | no, conflicts | 0/4 | Capture targets of symlinks that ascend above a captured directory. #55 closed; replaced by the symlink-following resolver and copied_from_repo_platform (Ed, #69). |
| `claude/output-to-genfiles` | 2026-12-06 | 1 / 55 | 1 | #58 closed | no | 0/1 | Accept output_to_genfiles in rule(). #58 closed; solved by patches/grpc/output-to-genfiles.diff (#67). |
| `claude/pr/archive-formats` | 2026-11-23 | 1 / 263 | 1 | #50 merged | no, conflicts | 0/1 | Support all tarball formats recognized by Bazel. Draft of 23 Nov, replaced by claude/pr2/archive-formats. The change went to #50 (merged). |
| `claude/pr/bazel-tools-mvs` | 2026-11-23 | 1 / 263 | 1 | #37 merged | no | 0/1 | Let the dependencies of bazel_tools take part in version selection. Draft of 23 Nov, replaced by claude/pr2/bazel-tools-mvs. The change went to #37 (merged). |
| `claude/pr/cli-commands` | 2026-11-23 | 1 / 263 | 1 | #41 merged | yes | 1/1 | Stop bonanza_bazel from crashing on the help, clean and run commands. Draft of 23 Nov, replaced by claude/pr2/cli-commands. The change went to #41 (merged). |
| `claude/pr/cli-native-flags` | 2026-11-23 | 1 / 263 | 1 | #40 merged | no, conflicts | 0/1 | Accept native build flags on the command line and in bazelrc files. Draft of 23 Nov, replaced by claude/pr2/cli-native-flags. The change went to #40 (merged). |
| `claude/pr/composed-files` | 2026-11-23 | 3 / 263 | 3 | - | no, conflicts | 0/3 | Add composed files and ctx.actions.compose(). Earlier version of claude/composed-files. |
| `claude/pr/demo-lease-duration` | 2026-11-23 | 1 / 263 | 1 | - | no, conflicts | 0/1 | Increase lease completeness duration in the demo deployment. Never opened. Obsolete: the leasesMapLeaseCompletenessDuration setting no longer exists. |
| `claude/pr/exec-starlark-flags` | 2026-11-23 | 1 / 263 | 1 | #45 merged | no, conflicts | 0/1 | Propagate universally scoped build settings into exec configurations. Draft of 23 Nov, replaced by claude/pr2/exec-starlark-flags. The change went to #45 (merged). |
| `claude/pr/existing-rule-module-extensions` | 2026-11-23 | 1 / 263 | 1 | #38 closed | no | 0/1 | Let native.existing_rule() and existing_rules() work in module extensions. Draft of 23 Nov, replaced by claude/pr2/existing-rule-module-extensions. The change went to #38 (closed). |
| `claude/pr/host-path-capture` | 2026-11-23 | 3 / 263 | 3 | #55 closed | no, conflicts | 0/3 | Capture targets of symlinks that ascend above a captured directory. Draft of 23 Nov, replaced by claude/pr2/host-path-capture. The change went to #55 (closed). |
| `claude/pr/label-workspace-name` | 2026-11-23 | 1 / 263 | 1 | #39 closed | no | 0/1 | Add Label.workspace_name. Draft of 23 Nov, replaced by claude/pr2/label-workspace-name. The change went to #39 (closed). |
| `claude/pr/option-defaults` | 2026-11-23 | 1 / 263 | 1 | #34 merged | no, conflicts | 1/1 | Use Bazel 9's defaults for several command line options. Draft of 23 Nov, replaced by claude/pr2/option-defaults. The change went to #34 (merged). |
| `claude/pr/persistent-epoch-list` | 2026-11-23 | 1 / 263 | 1 | #30 merged | no, conflicts | 0/1 | Fix crashes in PersistentEpochList when all epochs disappear. Draft of 23 Nov, replaced by claude/pr2/persistent-epoch-list. The change went to #30 (merged). |
| `claude/pr/pickqueue-remote` | 2026-11-23 | 1 / 263 | 1 | #31 merged | no, conflicts | 0/1 | Fix HTTP fetches being run on the local evaluation queue. Draft of 23 Nov, replaced by claude/pr2/pickqueue-remote. The change went to #31 (merged). |
| `claude/pr/recursive-values` | 2026-11-23 | 1 / 263 | 1 | #48 closed | no, conflicts | 0/1 | Support recursively defined Starlark values in .bzl files. Draft of 23 Nov, replaced by claude/pr2/recursive-values. The change went to #48 (closed). |
| `claude/pr/repo-ctx-bazel9` | 2026-11-23 | 1 / 263 | 1 | #36 merged | no, conflicts | 0/1 | Add Bazel 9's repository_ctx and module_ctx APIs. Draft of 23 Nov, replaced by claude/pr2/repo-ctx-bazel9. The change went to #36 (merged). |
| `claude/pr/repo-extract` | 2026-11-23 | 2 / 263 | 2 | #66 merged | no, conflicts | 0/2 | Implement repository_ctx.extract() and rename_files on top of a separate ArchiveContents function. Draft of 23 Nov, replaced by claude/pr2/repo-extract. The change went to #66 (merged). |
| `claude/pr/repo-getenv` | 2026-11-23 | 1 / 263 | 1 | #49 closed | no, conflicts | 0/1 | Add --repo_env and implement getenv() on top of it. Draft of 23 Nov, replaced by claude/pr2/repo-getenv. The change went to #49 (closed). |
| `claude/pr/repo-path-symlinks` | 2026-11-23 | 1 / 263 | 1 | - | no, conflicts | 0/1 | Follow symbolic links in repository rule file operations. Draft of 23 Nov, replaced by claude/pr2/repo-path-symlinks. The latest version is claude/pr2/repo-path-symlinks. |
| `claude/pr/retire-options` | 2026-11-23 | 3 / 263 | 3 | #33 merged | no, conflicts | 3/3 | Remove command line options and stubs that Bazel no longer has. Draft of 23 Nov, replaced by claude/pr2/retire-options. The change went to #33 (merged). |
| `claude/pr/scheduler-sync-timeout` | 2026-11-23 | 1 / 263 | 1 | - | no, conflicts | 0/1 | Make the worker synchronization timeout configurable. Draft of 23 Nov, replaced by claude/pr2/scheduler-sync-timeout. The latest version is claude/pr2/scheduler-sync-timeout. |
| `claude/pr/settings-bzl-format` | 2026-11-23 | 1 / 263 | 1 | #32 merged | yes | 1/1 | Fix the error message of string command line option settings. Draft of 23 Nov, replaced by claude/pr2/settings-bzl-format. The change went to #32 (merged). |
| `claude/pr/single-version-override` | 2026-11-23 | 1 / 263 | 1 | #46 merged | no, conflicts | 0/1 | Support single_version_override(version = ..., registry = ...). Draft of 23 Nov, replaced by claude/pr2/single-version-override. The change went to #46 (merged). |
| `claude/pr/test-command` | 2026-11-23 | 2 / 263 | 2 | #53 open | no, conflicts | 1/2 | Add support for "bazel test". Draft of 23 Nov, replaced by claude/pr2/test-command. The change went to #53 (open). |
| `claude/pr2/exec-starlark-flags` | 2026-12-03 | 1 / 112 | 1 | - | no, conflicts | 0/1 | Propagate Starlark build settings into exec configurations. Earlier version of #45 (merged). |
| `claude/pr2/host-path-capture` | 2026-12-03 | 3 / 112 | 3 | - | no, conflicts | 0/3 | Fix crash in changeTrackingDirectoryNormalizingPathResolver.OnUp(). Earlier version of #55 (closed; superseded by #69). |
| `claude/pr2/label-workspace-name` | 2026-12-03 | 1 / 117 | 1 | #39 closed | no | 0/1 | Add Label.workspace_name. #39 closed; replaced by the repo_name.diff patches of rules_cc, protobuf and bazel_lib. |
| `claude/pr2/repo-getenv` | 2026-12-05 | 6 / 64 | 6 | #35 closed | no, conflicts | 0/5 | Implement repository_ctx.getenv() and module_ctx.getenv(). #35 closed; replaced by #49 (--repo_env, landed). |
| `claude/pr2/repo-path-symlinks` | 2026-12-03 | 1 / 112 | 1 | - | no, conflicts | 0/1 | Follow symbolic links in repository rule file operations. Never opened. Likely made redundant by the SourceTree and symlink-resolver rework in main (#69); check before porting. |
| `claude/pr2/single-version-override` | 2026-12-03 | 1 / 112 | 1 | - | no, conflicts | 0/1 | Support single_version_override(version = ..., registry = ...). Earlier version of #46 (merged). |
| `claude/recursive-values` | 2026-12-05 | 1 / 64 | 1 | #48 closed | no | 0/1 | Support recursively defined Starlark values in .bzl files. #48 closed; solved by patches/rules_python/recursive-enum.diff (#67). |
| `claude/repo-extract` | 2026-12-07 | 7 / 36 | 7 | #52 closed | no, conflicts | 0/4 | Implement repository_ctx.extract(). #52 closed; replaced by #66 (merged). |
| `claude/self-build-patches` | 2026-12-08 | 4 / 35 | 4 | - | no, conflicts | 0/4 | Patch dependencies that don't build with Bonanza yet. Split into #67 (merged) and #86 (open). |
| `claude/upstream-archive-formats` | 2026-11-22 | 1 / 268 | 1 | #50 merged | no, conflicts | 0/1 | Support all tarball formats recognized by Bazel. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/archive-formats. The change went to #50 (merged). |
| `claude/upstream-bazel-tools-mvs` | 2026-11-23 | 1 / 268 | 1 | #37 merged | no, conflicts | 0/1 | Let the dependencies of bazel_tools take part in version selection. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/bazel-tools-mvs. The change went to #37 (merged). |
| `claude/upstream-cc-freeze-dict` | 2026-11-23 | 1 / 268 | 1 | - | no, conflicts | 0/1 | Let cc_internal.freeze() return a dict for dicts. Never opened. Main now has a newer builtins_bzl in which cc_internal.freeze() returns its argument as is. |
| `claude/upstream-cli-commands` | 2026-11-22 | 1 / 268 | 1 | #41 merged | yes | 1/1 | Stop bonanza_bazel from crashing on the help, clean and run commands. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/cli-commands. The change went to #41 (merged). |
| `claude/upstream-cli-native-flags` | 2026-11-22 | 1 / 268 | 1 | #40 merged | no, conflicts | 0/1 | Accept native build flags on the command line and in bazelrc files. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/cli-native-flags. The change went to #40 (merged). |
| `claude/upstream-demo-lease-duration` | 2026-11-22 | 1 / 268 | 1 | - | no, conflicts | 0/1 | Increase lease completeness duration in the demo deployment. Never opened. Obsolete: the leasesMapLeaseCompletenessDuration setting no longer exists. |
| `claude/upstream-exec-starlark-flags` | 2026-11-23 | 1 / 268 | 1 | #45 merged | no, conflicts | 0/1 | Propagate universally scoped build settings into exec configurations. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/exec-starlark-flags. The change went to #45 (merged). |
| `claude/upstream-existing-rule-module-extensions` | 2026-11-23 | 1 / 268 | 1 | #38 closed | no | 0/1 | Let native.existing_rule() and existing_rules() work in module extensions. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/existing-rule-module-extensions. The change went to #38 (closed). |
| `claude/upstream-host-path-capture` | 2026-11-23 | 3 / 268 | 3 | #55 closed | no, conflicts | 0/3 | Capture targets of symlinks that ascend above a captured directory. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/host-path-capture. The change went to #55 (closed). |
| `claude/upstream-label-workspace-name` | 2026-11-23 | 1 / 268 | 1 | #39 closed | no | 0/1 | Add Label.workspace_name. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/label-workspace-name. The change went to #39 (closed). |
| `claude/upstream-option-defaults` | 2026-11-22 | 1 / 268 | 1 | #34 merged | no, conflicts | 0/1 | Use Bazel 9's defaults for several command line options. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/option-defaults. The change went to #34 (merged). |
| `claude/upstream-persistent-epoch-list` | 2026-11-22 | 1 / 268 | 1 | #30 merged | no, conflicts | 0/1 | Fix crashes in PersistentEpochList when all epochs disappear. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/persistent-epoch-list. The change went to #30 (merged). |
| `claude/upstream-pickqueue-remote` | 2026-11-22 | 1 / 268 | 1 | #31 merged | no, conflicts | 0/1 | Fix HTTP fetches being run on the local evaluation queue. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/pickqueue-remote. The change went to #31 (merged). |
| `claude/upstream-recursive-values` | 2026-11-23 | 1 / 268 | 1 | #48 closed | no, conflicts | 0/1 | Support recursively defined Starlark values in .bzl files. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/recursive-values. The change went to #48 (closed). |
| `claude/upstream-repo-ctx-bazel9` | 2026-11-22 | 1 / 268 | 1 | #36 merged | no, conflicts | 0/1 | Add Bazel 9's repository_ctx and module_ctx APIs. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/repo-ctx-bazel9. The change went to #36 (merged). |
| `claude/upstream-repo-extract` | 2026-11-22 | 2 / 268 | 2 | #66 merged | no, conflicts | 0/2 | Implement repository_ctx.extract() and rename_files on top of a separate ArchiveContents function. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/repo-extract. The change went to #66 (merged). |
| `claude/upstream-repo-getenv` | 2026-11-22 | 1 / 268 | 1 | #49 closed | no, conflicts | 0/1 | Add --repo_env and implement getenv() on top of it. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/repo-getenv. The change went to #49 (closed). |
| `claude/upstream-repo-path-symlinks` | 2026-11-22 | 1 / 268 | 1 | - | no, conflicts | 0/1 | Follow symbolic links in repository rule file operations. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/repo-path-symlinks. The latest version is claude/pr2/repo-path-symlinks. |
| `claude/upstream-retire-options` | 2026-11-22 | 3 / 268 | 3 | #33 merged | no, conflicts | 1/3 | Remove command line options and stubs that Bazel no longer has. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/retire-options. The change went to #33 (merged). |
| `claude/upstream-scheduler-sync-timeout` | 2026-11-22 | 1 / 268 | 1 | - | no, conflicts | 0/1 | Make the worker synchronization timeout configurable. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/scheduler-sync-timeout. The latest version is claude/pr2/scheduler-sync-timeout. |
| `claude/upstream-settings-bzl-format` | 2026-11-22 | 1 / 268 | 1 | #32 merged | yes | 0/1 | Fix the error message of string command line option settings. Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/settings-bzl-format. The change went to #32 (merged). |
| `claude/upstream-single-version-override` | 2026-11-22 | 1 / 268 | 1 | #46 merged | no, conflicts | 0/1 | Support single_version_override(version = ..., registry = ...). Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/single-version-override. The change went to #46 (merged). |
| `claude/upstream-test-command` | 2026-11-22 | 2 / 268 | 2 | #53 open | no, conflicts | 1/2 | Add support for "bazel test". Draft of 22 Nov, replaced by claude/pr/ and claude/pr2/test-command. The change went to #53 (open). |
| `sstriker/host-dependencies-69` | 2026-12-09 | 19 / 32 | 6 | - | no, conflicts | 3/19 | Update bb-storage. Same as sstriker/host-dependencies, rebased onto #69 before #69 merged. Its extra commits are #69 (merged) and 66ee61d0, the GotSymlink fix that is in #87. Its copy of the --repo_forbid_host_access commit (d465a136) is redundant with sstriker/host-dependencies. |

### 4. Unmerged work, no PR (6)

| Branch | Last commit | Ahead / behind | "Claude" | PR | In main | Patch-eq. | Description and notes |
|---|---|---|---:|---|---|---|---|
| `claude/composed-files` | 2026-12-07 | 5 / 36 | 5 | - | no, conflicts | 0/5 |  ctx.actions.compose(): an output file whose contents are a segment list of byte ranges of other files (for relink). Not in main. |
| `claude/pr2/scheduler-sync-timeout` | 2026-12-03 | 1 / 112 | 1 | - | no | 0/1 |  Makes the worker synchronization timeout configurable. Main still hard-codes WorkerWithNoSynchronizationsTimeout to one minute. |
| `claude/upstream-same-named-extensions` | 2026-11-22 | 1 / 268 | 1 | - | no, conflicts | 0/1 |  Allows a module to use two module extensions with the same name (rules_rust 0.69). Main still rejects these with "colliding names". |
| `sstriker/host-dependencies` | 2026-12-09 | 4 / 34 | 4 | - | no, conflicts | 0/4 | Three of its four commits became #87 (open). The fourth, 55e75cdc (--repo_forbid_host_access), is not in #87 or anywhere else: see the list of what is worth keeping. |
| `sstriker/resolve-with-contents` | 2026-12-09 | 7 / 34 | 7 | - | no, conflicts | 0/7 |  Five base commits went to #77. Its two own commits, 1704f954 (return object contents when resolving tags) and c6379487 (bound pushed objects by size and cache them locally), are not in #77 or the PoC branches. |
| `upstream:sstriker/tag-bloom-filter` | 2026-12-09 | 6 / 34 | 6 | - | no, conflicts | 0/6 |  Five base commits went to #77. Its own commit, 3b40a820 (answer lookups of absent tags using Bloom filters of shard keys), is not in #77 or the PoC branches. |

### 5. Archive or snapshot of fork main (10)

| Branch | Last commit | Ahead / behind | "Claude" | PR | In main | Patch-eq. | Description and notes |
|---|---|---|---:|---|---|---|---|
| `archive/fork-main-2026-07` | 2026-07-07 | 72 / 498 | 72 | - | no, conflicts | 0/72 |  Fork main as of July 2026: 72 commits that have no merge base with current upstream main. Identical to claude/cyclic-value-complete-o1f7rv. |
| `claude/bonanza-bazel-gap-analysis-ud0nuw` | 2026-07-06 | 44 / 498 | 44 | - | no, conflicts | 0/44 |  July work. All 44 commits are patch-equivalent to commits in archive/fork-main-2026-07. |
| `claude/bonanza-bazel-session-hook` | 2026-07-03 | 1 / 498 | 1 | - | no | 0/1 |  July version of the start-up hook. Patch-equivalent to a commit in archive/fork-main-2026-07. |
| `claude/bonanza-e2e-harness` | 2026-07-06 | 7 / 498 | 7 | - | no, conflicts | 0/7 |  July work. Patch-equivalent to commits in archive/fork-main-2026-07. |
| `claude/bonanza-semantics-version` | 2026-07-03 | 1 / 498 | 1 | - | no, conflicts | 0/1 |  July work. Patch-equivalent to a commit in archive/fork-main-2026-07. |
| `claude/cyclic-value-complete-o1f7rv` | 2026-07-07 | 72 / 498 | 72 | - | no, conflicts | 0/72 |  Identical to archive/fork-main-2026-07. |
| `claude/final-ultracode-push-5v0avo` | 2026-07-07 | 69 / 498 | 69 | - | no, conflicts | 0/69 |  Ancestor of archive/fork-main-2026-07. |
| `claude/fork-main-on-upstream` | 2026-11-22 | 3 / 268 | 3 | - | no | 0/3 |  Same commit as main (4eee57cf). |
| `claude/gifted-heisenberg-oerwft` | 2026-12-06 | 85 / 498 | 85 | - | no, conflicts | 0/85 |  archive/fork-main-2026-07 plus 13 CLAUDE.md commits (4 to 6 Dec) with upstream review guidelines. |
| `main` | 2026-11-22 | 3 / 268 | 3 | - | no | 0/3 |  Fork main: upstream main as of 22 Nov plus three start-up hook commits. See the section on the fork's main. |

### 6. Scratch (4)

| Branch | Last commit | Ahead / behind | "Claude" | PR | In main | Patch-eq. | Description and notes |
|---|---|---|---:|---|---|---|---|
| `ccr-de6bcd50-r06lk5` | 2026-12-09 | 19 / 34 | 11 | - | no, conflicts | 3/19 |  Scratch branch from 9 Dec, a self-hosting run on top of #69, #87 and #70. Its useful commits went to #69, #70, #86 and #87 and to the "Register the demo worker" commits in 20261211_perf_int. The local diagnostic commit is scratch. |
| `claude/arrow-flight-evaluation-kcSIe` | 2026-01-31 | 1 / 555 | 1 | - | no | 0/1 |  January experiment evaluating Apache Arrow Flight (doc plus benchmark). No merge base with current main. |
| `claude/compose-tree-poc-5O6BZ` | 2026-01-31 | 1 / 555 | 1 | - | no, conflicts | 0/1 |  January proof of concept of compose_tree in repository_ctx and module_ctx. Its idea was carried on in claude/composed-files. |
| `claude/debug/slow-graphlets` | 2026-11-23 | 5 / 263 | 5 | - | no, conflicts | 0/5 |  DEBUG logging of slow graphlet construction on top of the November composed-files draft. |

### 7. Other: current work and tooling (11)

| Branch | Last commit | Ahead / behind | "Claude" | PR | In main | Patch-eq. | Description and notes |
|---|---|---|---:|---|---|---|---|
| `claude/graphlet-replay-harness-92` | 2026-12-11 | 6 / 7 | 0 | - | no, conflicts | 1/6 |  Record and replay harness for RecursiveComputer graphlets, ported onto #92 (1ce208eb). Not in the PoC or perf branches. |
| `claude/refgraph-envoy-llvm` | 2026-12-11 | 7 / 1359 | 0 | - | no, conflicts | 0/6 |  Current work: refgraph-tools plus the Envoy and LLVM extraction results and report. |
| `claude/refgraph-tools` | 2026-12-11 | 4 / 1359 | 0 | - | no, conflicts | 0/4 |  Current work, and the base of this audit. Tooling and docs for the read-path and reference-graph work. |
| `sstriker/20261211-perf-base` | 2026-12-11 | 30 / 4 | 0 | - | no | 1/25 |  Current work: the base the PoC branches build on. |
| `sstriker/20261211-proto-actioncache` | 2026-12-11 | 31 / 4 | 0 | - | no | 1/26 |  Current work: one PoC on top of 20261211-perf-base, merged into 20261211_perf_int. |
| `sstriker/20261211-proto-c3` | 2026-12-11 | 31 / 4 | 0 | - | no | 1/26 |  Current work: one PoC on top of 20261211-perf-base, merged into 20261211_perf_int. |
| `sstriker/20261211-proto-c4` | 2026-12-11 | 31 / 4 | 0 | - | no | 1/26 |  Current work: one PoC on top of 20261211-perf-base, merged into 20261211_perf_int. |
| `sstriker/20261211-proto-f1` | 2026-12-11 | 31 / 4 | 0 | - | no | 1/26 |  Current work: one PoC on top of 20261211-perf-base, merged into 20261211_perf_int. |
| `sstriker/20261211-proto-f3` | 2026-12-11 | 31 / 4 | 0 | - | no | 1/26 |  Current work: one PoC on top of 20261211-perf-base, merged into 20261211_perf_int. |
| `sstriker/20261211-proto-frontier` | 2026-12-11 | 32 / 4 | 0 | - | no | 1/27 |  Current work: one PoC on top of 20261211-perf-base, merged into 20261211_perf_int. |
| `sstriker/20261211_perf_int` | 2026-12-11 | 44 / 4 | 0 | - | no | 1/33 |  Current work: integration of #77, #86, #87, #92 and #95 with all the PoCs. |
