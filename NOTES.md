# TensorFlow retest branch

This branch is `integration-deployment` at 0b04625d plus the changes
listed below. It is meant for testing, not for merging.

Earlier versions of this branch were based on 4066fe5b. 0b04625d adds three
commits to that, which let labels in attributes of repository rules refer to
targets (see `docs/source_trees.md`). These don't change any schema, so
everything below that applies to 0b04625d also applies to 4066fe5b.

## Changes, in retest order

| # | Topic | Source | In this branch | Behaviour |
|---|---|---|---|---|
| 1 | `config_setting()` visibility | #195 at a75d58d8 | Yes | `config_setting()` is public unless it sets a visibility, and an empty visibility means private |
| 2 | Empty globs | none | **No**, declined | `glob()` that matches nothing remains an error. TensorFlow needs to pass `allow_empty = True`; that patch is prepared separately |
| 3 | Package licenses | #196 at 4e6d56a7 | Yes | `package(licenses = [...])` and `repo(licenses = [...])` are accepted and ignored |
| 4 | `rule_class()` and `cc_shared_library()` | #184, as merged on main at 2211a719 | Yes | `cc_library(alwayslink = True)` no longer fails on `cc_internal.rule_class()`; `cc_shared_library()` and `cc_binary(dynamic_deps = ...)` get the internals they need |
| 5 | Exec flags | #193 at 57595532 | Yes | The exec transition respects the options that control which Starlark flags and `--define` options are passed to tools |
| 6 | `config_setting(define_values)` | #198 at d43dcaa0 | Yes | `define_values` is respected, and `--define` can be repeated |
| 7 | `--define` as Make variables | #199 at a8763709 | Yes | Variables set through `--define` are available in `ctx.var` and in Make variable expansion |
| 8 | Shared libraries in runfiles | #185 at d543dcb4 | Yes | Dynamically linked C++ programs find their shared libraries when run as a tool, as a test, or from a runfiles directory |
| 9 | Labels of sibling repos in module extensions (gap A3) | #204 at 8966fc9c | Yes | Repos declared by a module extension can refer to each other using string labels, such as `"@impl//:f"` |
| 10 | Builder crash on missing parameters | #225 at 2e568939 | Yes | The builder no longer crashes with a nil pointer dereference if some of the parameters that it needs are not available yet, as seen after restarts of storage shards |

#204 fixes gap A3. Its workaround can be removed, after those of the changes
above it.

One further commit of main is included, as #185 relies on it:

- 9ca3fef6, "Implement ctx.runfiles(collect_data/collect_default)". The
  default runfiles of `cc_binary()`, `sh_binary()` and others now contain
  the files of `data`, and the runfiles of `srcs`, `deps` and `data`.

Two commits that main has before #184 are **not** included, as nothing
here needs them: 3c2fe90e ("Set ctx.files for attributes that have
allow_single_file set") and 9f60a450 (documentation only). Without
3c2fe90e, rules that read `ctx.files.foo` for an attribute that sets
`allow_single_file` still fail.

None of these changes were present on 0b04625d in an older version, so
nothing was replaced.

### Adjustments compared to the original PRs

- #193 and #198 both change `--define`. #193 filters it as a list of
  `name=value` strings, while #198 turns it into a dict. Here, the exec
  transition filters the entries of the dict by name. This is part of
  "Let --define retain the last value of every name".
- `bazel query --output=proto` only exists on the base branch. It now uses
  the attribute list of #184, and leaves out private attributes, as before.

## Behaviour changes to watch

- **An empty visibility means private.** This applies to `visibility = []`,
  `package(default_visibility = [])` and `exports_files(visibility = [])`,
  as in Bazel. Before, the first two used the default of the package or
  repo, and the last one made files public. Targets that depended on this by
  accident now fail with "is not visible from".
- **`config_setting()` without a visibility is public**, regardless of
  `default_visibility`. Before, it used the default of the package. If a
  visibility is set, it is enforced.
  `--incompatible_enforce_config_setting_visibility` and
  `--incompatible_config_setting_private_default_visibility` don't change
  this.
- **`native.config_setting` can no longer be passed to
  `macro(inherit_attrs = ...)`**, as it is now a function instead of a rule.
  Bazel does permit this.
- **Aliases used as `select()` conditions don't need to be visible**, but the
  `config_setting()` to which they refer does. A public alias therefore no
  longer gives access to a private `config_setting()`.
- **Symbolic macros can set `visibility` to a list of labels** on the targets
  they declare. Before, this was an error.
- **License declarations are not validated**, and not shown by queries.
- **String labels in attributes of extension repos are resolved when the repo
  is fetched**, as in Bazel. They can refer to other repos declared by the
  same extension. Relative ones (`":x"`) now refer to the package of the
  `.bzl` file provided to `use_extension()`, instead of to the root package.
  Labels created using `Label()` are not affected.
- **Invalid attributes of extension repos are reported later.** Unknown,
  missing and mistyped ones only cause an error if the repo is fetched.
- **Repository rules can't declare an attribute called `name`.** This is now
  an error when the rule is declared, even if it is never called.
- **`--define` keeps the last value per name.** Before, only the last
  `--define` on the command line was respected, and its value was split on
  commas. `--define=a=1 --define=b=2` now sets both, and `--define=a=1,b=2`
  sets `a` to `1,b=2`. Values that are not of the form `name=value` are
  rejected.
- **`config_setting(define_values = ...)` is respected.** Before, it was
  ignored, so a condition that only set `define_values` always matched.
  Expect different `select()` branches to be used.
- **`--define` variables take precedence** over Make variables of toolchains
  and over default ones such as `COMPILATION_MODE`.
- **`--define` is passed to exec configurations.** Before, it was reset for
  tools. Set `--experimental_exclude_defines_from_exec_config` to only keep
  names listed in `--experimental_propagate_custom_flag`.
- **Starlark flags without `scope = "universal"` are not passed to tools**
  by default. This was already the case, but can now be changed:
  - `--incompatible_exclude_starlark_flags_from_exec_config=false` passes all
    flags that don't set a scope. This is the default of Bazel 9.3.3.
  - `--experimental_propagate_custom_flag=//pkg:flag` or `=//pkg/...` passes
    individual flags. It can be repeated.

  Flags with `scope = "project"` are now always passed. Ones with
  `scope = "target"` never are. Before this branch, both options were
  accepted but ignored, which caused tools of TensorFlow to be compiled
  without libc++.
- **Attributes set to `None` are not provided to rule initializers**, as in
  Bazel.
- **Archives of `swift_library()` are named `lib<name>.lo`** instead of
  `lib<name>.a`, as it sets `alwayslink`.
- **Symlinks in `_solib` directories have different names**, and runfiles of
  many targets contain more files. Actions that use these run again.
- **Labels in attributes of extension repos can refer to targets in sibling
  repos**, by combining #204 with what 0b04625d adds. Targets that are built
  for repository rules use the default values of all build settings, so
  `--define` (#198, #199) has no effect on them.
- **The builder no longer crashes if some parameters are missing** (#225). It
  requests them, and evaluates again. Results of builds don't change.

## Data compatibility

In short:

| Question | Answer |
|---|---|
| Can stored objects be kept? | Yes. No storage format changed |
| Can cached evaluation results be reused? | **No.** Start with an empty cache, by wiping or by using a new cache signing key |
| Can the cluster roll back to 0b04625d? | Yes, but not with cached results of this branch |
| Must `bonanza_bazel` be replaced together with the servers? | **Yes**, in both directions |

Moving from 0b04625d to this branch therefore takes more than replacing the
builder and the client: start with an empty cache as well. This is needed
because of #184, #193, #195, #198 and #204.

Moving from an earlier version of this branch that includes #204 only
requires a new `bonanza_builder`, and the cache can be kept. There is one
exception, which is inferred from the code: if a repository rule accepted
that a file in one of its attributes did not exist, its old result may be
reused, even if the label refers to a target that can now be built. Failures
are not cached.

### What needs to be done

Builders find earlier results through signed tags. The key of a tag covers
the evaluation key, the values of its dependencies, and the public key that
signs the tags. It does not cover the version of the builder. A new builder
can therefore find results that were written by an old one.

Do one of the following when upgrading:

1. **Wipe the stored data** of the object and tag stores. This is the
   simplest option. CONTRIBUTING.md states that components are upgraded
   together, and that stored data may be discarded.
2. **Use a new value for `cache_tag_signature_private_key`** in the
   configuration of `bonanza_builder`. Existing objects and tags remain
   stored, but are not found. To roll back, restore the old key together with
   the old builder, which then finds its old results again, as far as they
   were not evicted. Never let both versions use the same key.

Either way, the first build starts with an empty cache.

Storage, scheduler, worker and fetcher data don't need to change for any
other reason. The statistics on earlier executions that the scheduler keeps
use a separate key, and can be retained with option 2.

### What needs to be replaced

- `bonanza_bazel` and `bonanza_builder`: at the same time.
- `bonanza_browser` and `bonanza_graph_analyzer`: also replace these, as they
  contain the changed schema. The new browser doesn't display attribute
  values of targets that were evaluated by 0b04625d correctly, and the other
  way around.
- Storage, scheduler, worker, fetcher and credential service: their code is
  identical to 0b04625d.

### Schema changes

All are in `starlark.pr` and `analysis.pr`. No `.proto` file changed.

| Message | Change | From | Effect on existing data |
|---|---|---|---|
| `RuleTarget` | Field 2 `public_attr_values` becomes `attr_values`. It has an entry for every attribute, instead of only public ones | #184 | Incompatible. The number keeps its use, but the length of the list differs for rules with private attributes |
| `RuleTarget.PublicAttrValue` | Renamed to `AttrValue`. `value_parts` moves from field 2 to field 1 | #184 | Incompatible. Old values appear to be empty, which the new builder reports as "attr ... has no select groups" or as a mismatch in the number of attributes |
| `MacroInstance.Definition` | `public_attr_values` uses `AttrValue` | #184 | Incompatible, for the same reason |
| `ConfiguredRuleUsage.Key` | Field 3 `explicit_public_attr_indices` becomes `explicit_attr_indices`. Indices count all attributes, instead of only public ones | #184 | **Same encoding, different meaning.** See below |
| `RuleUsageIncomingEdgeTransition.Key` | Same change as above | #184 | **Same encoding, different meaning** |
| `QueryTarget` | Field 3 `public_attr_names` becomes `attr_names`, and lists private attributes as well | #184 | Only used between `bonanza_bazel` and `bonanza_builder` |
| `BuildSetting` | Adds `string_dict`, field 7 | #198 | Addition. 0b04625d can't use rules that have it |
| `Repo.Definition` | Adds `label_base_package`, field 3. `attr_values` now holds labels as the strings that were provided, instead of resolved ones | #204 | Incompatible. The new builder fails on old values with `invalid label base package ""`. See below |
| `RuleTarget.BuildSetting`, `LabelSetting` | `scope` is left unset if the attribute is not set. Before, it was stored as `target` | #193 | Same encoding. Old values are read as if `scope = "target"` was set explicitly, so the new options don't apply to them |

#225 has no effect on data compatibility. It changes no schema, and no
program other than `bonanza_builder`. Results are encoded in the same way,
and have the same meaning.

#195 and #196 don't change any schema. Some values do change without a
change to the schema:

- The value of `--define` in configurations is a dict instead of a list of
  strings (#198).
- The `flag_values` field of `ConfigSettingInfo` holds a list of values per
  flag instead of a single string (#198).
- The visibility stored for targets and packages that set an empty one, and
  for `config_setting()` (#195). Results of 0b04625d can be read, but still
  contain the old visibility.

Most incompatible values cause builds to fail with an error. The changes to
`ConfiguredRuleUsage.Key` and `RuleUsageIncomingEdgeTransition.Key` are
different: the same key may refer to a different set of attributes, so an
old result may be used for the wrong set. The build would then silently use
wrong defaults or a wrong configuration for dependencies. This is why
reusing the cache is not safe, even if builds seem to work.

The change to `Repo.Definition` affects every repo that is declared by a
module extension or `use_repo_rule()`, or that is overridden using a
repository rule:

- New builder, old results: fetching such a repo fails with
  `invalid label base package ""`. This error means that results from before
  this change are still being used. It doesn't go away by building again. It
  persists until the cached results are cleared, by using one of the two
  options above.
- Old builder, new results, such as after rolling back: the old builder
  ignores the new field, and resolves string labels against the root package
  of the root module. They may silently refer to the wrong file, or fail to
  resolve.

### Why clients and servers need to match

`bonanza_bazel` uploads the built-in Starlark modules that it contains.
These need to match the builder:

- Old client, new builder: `config_setting()` provides `flag_values` in the
  old form. The new builder rejects this for every condition that uses
  `values` or `flag_values`.
- New client, old builder: the declaration of `--define` calls
  `config.string_dict()`, which the old builder does not have. As all
  built-in options are declared in the same file, builds fail. In addition,
  the new `config_setting()` sets a list as visibility, which the old
  builder rejects within symbolic macros.

### Verified and inferred

Verified by reading the code and the complete diff from 0b04625d:

- Which files changed: the changes are limited to the client, the analysis
  and Starlark packages, rendering, two `.pr` files, and rules_cc patches.
- The schema changes above, and that no storage, worker, fetcher, scheduler
  or object encoding changed.
- Which programs contain the changed packages, based on the dependencies in
  BUILD files.
- That the key of a cache tag contains the public signing key, and not the
  version of the builder.

Inferred, but not tested:

- That old results are found and misread in practice. No cluster was upgraded
  or rolled back, and no build was run against data of 0b04625d.
- That both combinations of a mismatched client and builder fail as
  described.
- That results from before #204 cause `invalid label base package ""`, and
  what the old builder does with newer ones. This follows from the code that
  reads them.
- That changing the signing key behaves as described when rolling back.

## Tests

All of these were run with all changes included. After that, only this file
was changed.

| Check | Result |
|---|---|
| `reformat` | No changes, so generated files are up to date |
| `bazel test //...` on linux_amd64 | All 75 tests pass |
| `golint` | No findings |
| linux_386, packages changed here | 11 tests pass. The 2 tests in `cc_dynamic_linking` are skipped |
| `-race`, packages changed here | All 13 tests pass |
| windows_amd64 cross-build of `//...` | Succeeds. No tests were run on Windows |

"Packages changed here" are `pkg/model/{analysis,starlark,render}` and
`pkg/bazelclient`.

These checks use Bazel. Nothing was built with Bonanza itself, so the
behaviour of this branch on a running cluster, and with TensorFlow, is not
tested yet. This includes the tests in `embeddedmodules/tests`, some of which
only test something useful when built by Bonanza.
