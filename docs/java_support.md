# Design: Java support (rules_java) for Bonanza

Status: proposal

## Motivation

Bonanza can load `rules_java`, but cannot analyze or build anything that
compiles Java. The functions of `java_common.internal_DO_NOT_USE()` that
`rules_java` depends on are placeholders in
`pkg/bazelclient/embeddedmodules/builtins_core/exports.bzl`: seven take
no parameters and return the string `"TODO"` (so every real call fails
on arity), two flag accessors return `"TODO"` (which is truthy, so the
wrong branch is taken), `check_provider_instances()` does nothing, the
top-level `JavaInfo` accepts its arguments and stores none of them, and
`java_plugins_flag_alias` returns an empty instance of a provider that
`rules_java` does not know.

The immediate driver is TensorFlow. The longer term goal is that Java
projects converted from Maven or Gradle build well on Bonanza.

This note covers what `rules_java` needs from the build system, how each
part is provided, what running `javac` without persistent workers costs,
and a plan in three stages.

### Which versions apply

TensorFlow at 1be6c903 pins Bazel 8.8.2, rules_java 8.16.1,
rules_jvm_external 6.8 and protobuf 33.6. Bonanza does not behave like
Bazel 8. Its embedded `bazel_tools` module states that its versions
match Bazel 9.3.3 and depends on rules_java 9.1.0, and
`native.bazel_version` is `10.0.0`. Version selection therefore gives
TensorFlow rules_java 9.1.0 or later, whose `compatibility_proxy`
selects the Starlark rule implementations, and whose java_tools are
v17.0. The design targets rules_java 9.1.0 on Bazel 9.3.3 semantics.
Differences from 8.16.1 that matter are called out.

### How the claims below were checked

Read from source: rules_java 8.16.1 in full and 9.1.0 for every call
into the native side; Bazel 8.8.2 (`lib/rules/java`,
`lib/starlarkbuildapi/java`, `lib/bazel/rules/java`, `buildjar`) and
the Bazel 9.3.3 versions of `JavaOptions`, `JavaConfiguration`,
`JavaStarlarkCommon` and `JavaCompilationHelper`;
rules_jvm_external 6.8; protobuf v33.6 (`bazel/private`); TensorFlow
at 1be6c903 (all `BUILD`, `.bzl`, `MODULE.bazel`, `.bazelrc`); Bonanza
at 9ca3fef. Measured: java_tools v16.0 on OpenJDK 21 (v17.0 was not
measured). The note was reviewed by two independent readers, one
checking claims against the sources and one re-running the
measurements; their corrections are incorporated. Not done: nothing in
this note was built or run with Bonanza. Statements about Bonanza come
from reading its code and are marked "to verify" where a test has to
confirm them.

## What rules_java needs from the build system

rules_java is almost entirely Starlark. `JavaInfo`, `JavaPluginInfo`,
`java_common.compile()`, `merge()`, `run_ijar()`, `pack_sources()`,
the launcher stub, deploy jars, `java_import`, `java_toolchain`,
`java_runtime` and `java_package_configuration` are Starlark inside
rules_java. Nothing of this has to be reimplemented.

### The native functions

`java/private/native.bzl` obtains the native side with
`java_common.internal_DO_NOT_USE()`. These are all the members
rules_java calls; the set is the same in 8.16.1 and 9.1.0.

| Member | Callers | What Bazel does (`JavaStarlarkCommon.java`) |
|---|---|---|
| `create_compilation_action` (28 positional parameters; Bazel 9.3.3 accepts a 29th, `extra_args`) | `compile()` | Registers the `Javac` action, and where needed the resource jar and gen-class actions |
| `create_header_compilation_action` (19 positional parameters; 8.16.1 passes the last two by name) | `compile()` | Registers the `Turbine` or `JavacTurbine` action |
| `expand_java_opts(ctx, attr, tokenize, exec_paths)` | `java_toolchain` (3x), `java_package_configuration` | Location and make variable expansion of a string list attribute against all label attributes of the rule, optionally followed by shell tokenization |
| `check_provider_instances(list, what, provider)` | `compile()`, `JavaInfo` init, `java_toolchain_label` | Fails unless every element is an instance of the provider |
| `check_java_toolchain_is_declared_on_rule(actions)` | `run_ijar`, `stamp_jar`, `pack_sources` | Fails unless the rule declares `@bazel_tools//tools/jdk:toolchain_type`. Bazel runs the same check inside both compile functions |
| `target_kind(target)` | `basic_java_library`, for every element of `deps` | Rule class name of a dependency, to treat `java_binary` and `java_test` in `deps` as plain jars |
| `collect_native_deps_dirs(depset[LibraryToLink])` | `java_binary` | Distinct runfiles directories of the shared libraries, for `-Djava.library.path` |
| `get_runtime_classpath_for_archive(jars, excluded)` | `java_binary` deploy jar | Classpath with the `deploy_env` jars removed |
| `google_legacy_api_enabled()` | `JavaInfo`, `java_common` | `--experimental_google_legacy_api`, default false |
| `incompatible_java_info_merge_runtime_module_flags()` | `JavaInfo` | Flag of the same name, default false |

### The rest of the API surface

Counted over the non-test `.bzl` files of rules_java, compared with
Bonanza at 9ca3fef:

- **`ctx.fragments.java`**: fifteen members are read
  (`default_javac_flags_depset`, `default_jvm_opts`,
  `strict_java_deps`, `reduce_java_classpath()`,
  `use_header_compilation()`,
  `use_header_compilation_direct_deps()`, `generate_java_deps()`,
  `use_ijars()`, `enforce_explicit_java_test_deps()`,
  `auto_create_java_test_deploy_jars()`,
  `multi_release_deploy_jars`, `one_version_enforcement_level`,
  `one_version_enforcement_on_java_tests`,
  `disallow_java_import_exports()`, `run_android_lint`). Bonanza's
  `java_fragment` has three, two of which are among these.
- **`ctx.tokenize()`**: five call sites. Missing in Bonanza.
- **`ctx.configuration`**: `coverage_enabled`, `stamp_binaries()`,
  `is_tool_configuration()` exist; `runfiles_enabled()` is missing.
- **`ctx.actions`**: `run` (with a string `executable`, `env`,
  `exec_group`, `tools`), `args` (with `use_param_file` and
  `set_param_file_format`), `declare_file`, `declare_directory`,
  `write`, `expand_template(computed_substitutions = ...)` and
  `template_dict()` all exist.
- **Rule features**: `initializer`, `subrules`, `exec_groups`,
  implicit `outputs`, `config.exec(exec_group = ...)`,
  `configuration_field()`, and one computed default
  (`"_test_support": attr.label(default = _compute_test_support)`).
  All are present in Bonanza's code. A note of 23 December says
  function-valued defaults did not work; that is unverified and is a
  test of stage 1.
- **`testing`**: `ExecutionInfo` exists, `TestEnvironment` does not.
- **`cc_common`**: `merge_cc_infos` and `launcher_provider` only.
- **Labels in `@bazel_tools`** that rules_java refers to
  (`//tools/jdk:{toolchain_type, runtime_toolchain_type,
  bootstrap_runtime_toolchain_type, java_plugins_flag_alias,
  launcher_flag_alias, TestRunner}`,
  `//tools/build_defs/build_info:java_build_info`,
  `//tools/launcher:launcher_maker_toolchain_type`) all exist.

### Per feature

**Loading and toolchains.** `@rules_java//toolchains:all` is registered
by rules_java's `MODULE.bazel`. Analyzing a `java_toolchain` calls
`expand_java_opts` three times and evaluates an initializer. Its
`bootclasspath` comes from `toolchains/bootclasspath.bzl`, a Starlark
rule with a transition that runs `javac` and `java` to dump the
platform classes: one JVM action per configuration, cached afterwards.
`local_jdk` is a repository rule that looks for `JAVA_HOME`, `javac` on
`PATH`, and runs `java -XshowSettings:properties`; when it finds no JDK
it writes a repository whose targets fail when used, so a worker
without a JDK is fine as long as `--java_runtime_version` names a
remote JDK.

**Compilation.** `compile()` in `java_common_internal.bzl` decides
everything that can be decided in Starlark: javac options, plugin
merging, classpaths, output names, source jar (a `singlejar` action),
and the returned `JavaInfo`. It then makes at most two native calls:

1. `create_header_compilation_action`, if there are sources,
   `--java_header_compilation` is on (default) and the toolchain has
   both header compilers. It produces `lib<name>-hjar.jar`,
   `-hjar.jdeps` and, when
   `use_header_compilation_direct_deps()` is true (always, in Bazel
   9.3.3), `lib<name>-tjar.jar`. Otherwise `run_ijar()` (Starlark)
   derives the compile jar from the class jar.
2. `create_compilation_action`, always. It produces the class jar, the
   `_manifest_proto`, `-native-header.jar`, `.jdeps`, and with
   annotation processing `-gensrc.jar` and `-gen.jar`.

What Bazel does inside these two calls is the part to port; see
[The two compile actions](#the-two-compile-actions).

**Launcher and runtime classpath.** `bazel_java_binary.bzl` writes the
launcher in Starlark from `java_stub_template.txt` with
`expand_template(computed_substitutions = template_dict)`; the
classpath is a `template_dict.add_joined()` over the runtime jars. The
JDK is added to the runfiles. Deploy jars are `singlejar` actions.
Native: `collect_native_deps_dirs` and
`get_runtime_classpath_for_archive`.

**java_test.** `java_test` is `java_binary` with `use_testrunner`,
main class `com.google.testing.junit.runner.BazelTestRunner`, the
`_test_support` computed default (`@bazel_tools//tools/jdk:TestRunner`),
an initializer, an exec group `test`, and the test providers. No
additional native function.

**java_proto_library.** protobuf implements it as an aspect
(`bazel/private/java_proto_library.bzl`) that runs `protoc` through
`proto_common.compile()` and then calls rules_java's private
`compile()` with `source_jars = [srcjar]`,
`enable_jspecify = False`, `include_compilation_info = False`. It
needs the same two native functions and nothing else.

**Annotation processors and `--plugin`.** `java_plugin` is Starlark.
Processor classpath, classes and data travel in `JavaPluginInfo` and
end up as `--processorpath` and `--processors` of the compile action.
Processors with `generates_api = True` also run in header compilation,
which then cannot use the native-image turbine (below). Every Java
rule has an implicit `_java_plugins` attribute pointing at
`@bazel_tools//tools/jdk:java_plugins_flag_alias`, declared with
`providers = [JavaPluginInfo]` of rules_java. Bonanza's alias returns
a different provider, so every `java_library` fails on this attribute
today, with or without `--plugin`.

**java_import and Maven artifacts.** `java_import` is Starlark: one
`ijar` action per jar (a native C++ tool), and optionally the import
deps checker (a JVM tool, off by default). rules_jvm_external does not
use `java_import`: its `jvm_import` rule constructs `JavaInfo` directly
and runs `AddJarManifestEntry` once per artifact, twice with manifest
stamping. That tool is a `java_binary` built from source for the exec
platform, so every Maven artifact costs at least one JVM action, and
building the tool is itself the first Java compilation of any build
that uses Maven artifacts. Resolution happens in a repository rule:
with a lock file (`maven_install.json`) it is plain downloads; without
one it runs coursier, a JVM program, using `JAVA_HOME` or `java` from
`PATH` of the machine running the repository rule (read from
`coursier.bzl`; not exercised).

## Design

### Principles

- Everything that can be written in Starlark goes into
  `builtins_core`. Go is used only where Starlark cannot observe what
  is needed, or where rules_java relies on a native function for
  speed.
- `builtins_bzl` stays a copy of Bazel's files and is not edited.
- `JavaBuilder`, turbine, `ijar` and `singlejar` run as ordinary
  actions created through `ctx.actions.run()`. No new action type, no
  new scheduler or worker concept.
- A function that is not implemented calls `fail()` with a message
  that names it. No function returns a placeholder. A flag whose
  feature is left out is either removed, so that setting it is an
  error, or checked, so that a non-default value fails.

### Native functions that are not actions

| Function | Implementation |
|---|---|
| `_google_legacy_api_enabled`, `_incompatible_java_info_merge_runtime_module_flags` | Starlark, return `False`. The flags are not offered. |
| `get_runtime_classpath_for_archive` | Starlark. Returns `jars` when `excluded` is empty, otherwise a default-order depset of the entries not in `excluded`. |
| `collect_native_deps_dirs` | Starlark over `LibraryToLink`: take `interface_library` if set, else `dynamic_library`; drop interface libraries; fail on anything that is not a shared library; return the distinct directories of `short_path`. |
| `ctx.tokenize` (new) | Go, next to the other `ctx` members. rules_java's own comment says the native tokenizer is up to 100 times faster than its Starlark fallback, and it runs per javac option per target. Semantics of Bazel's `ShellUtils.tokenize()`. |
| `expand_java_opts` | Starlark. The location expander is a closure inside `_wrap_rule_ctx()` in `wrappers.bzl`, which `exports.bzl` cannot load, so the wrapper exposes one private function on the wrapped `ctx` and the builtin delegates to it. It resolves labels against all label attributes of the rule and expands make variables. With `exec_paths = False`, `$(location)` must expand to the root-relative path; Bonanza's `location` always gives the exec path, so the helper takes the path function as a parameter. Tokenization errors fail, as in Bazel. |
| `_check_java_toolchain_is_declared_on_rule` | Starlark. `_wrap_rule_ctx()` and `_wrap_aspect_ctx()` pass to `_wrap_actions()` whether the default exec group declares the Java toolchain type, and the check fails with Bazel's message if not. Subrule contexts have no toolchains in Bonanza yet (a TODO in `configured_rule_target.go`); there the check fails, saying so. rules_java's only subrule does not reach it. The same check runs at the start of both compile functions. |
| `check_provider_instances` | Go (about 30 lines). Starlark has no way to ask whether a struct is an instance of a given provider; `Struct.GetProviderIdentifier()` already exists. |
| `target_kind` | Go. See below. |

The two Go functions are reachable only through
`_builtins.internal`, not through `native`, which every `.bzl` file
sees. Today the only Go hook of `builtins_core` is
`native.current_ctx`; a second, internal one is added.

**`target_kind`.** The rule class name of a dependency is not visible
on a Starlark `Target`. It is called for every dependency of every
Java library, so it cannot be a failing stub, although its only effect
is the rare case of a `java_binary` or `java_test` in `deps`. Two ways
to provide it:

1. Store the kind in the `Target`. A `Target` is encoded as
   `TargetReference.Configured { label, providers }`, so the field has
   to be added there and carried through every place that creates
   one, as well as into the value of the configured target.
2. Look the kind up from the definition of the target in its package,
   where the rule identifier is already recorded. No stored value
   changes, but the analysis of a target gains a dependency on the
   definitions of its Java dependencies.

The proposal is the first: it is the same information `ctx.rule.kind`
gives aspects, and it adds no new dependency edges. It is the only
schema change of this design.

### The two compile actions

Both are Starlark functions in a new file
`builtins_core/java_compile.bzl`, a port of
`JavaCompilationHelper`, `JavaCompileActionBuilder`,
`JavaHeaderCompileAction.Builder`, `ResourceJarActionBuilder`,
`JavaToolchainTool` and the path rules of `JavaUtil` (about 1,300
lines of Java, of which the setters and Bazel-only modes fall away;
the estimate is 450 to 550 lines of Starlark). The toolchain's tools
are plain fields of rules_java's `JavaToolchainInfo` (`_javabuilder`,
`_header_compiler`, `_header_compiler_direct`), which Starlark reads
directly.

Common to both:

- Command prefix, from `JavaToolchainTool`: if the tool's executable
  is not a `.jar`, run it directly followed by its JVM options;
  otherwise
  `<java_runtime>/bin/java <toolchain jvm_opts> <tool jvm_opts> -jar <tool>`,
  with the runtime's files as inputs.
- `env = {"LC_CTYPE": "C.UTF-8"}`. Bazel adds this on top of
  `--action_env`, and Bazel 9.3.3 uses a different value on macOS
  exec platforms. Bonanza applies neither `--action_env` nor
  `use_default_shell_env` to any action today.
- javac options arrive as a depset that `compile()` built in reverse;
  they are flattened, reversed and shell-tokenized. Unlike
  `ctx.tokenize`, an option that cannot be tokenized is passed through
  unchanged (`JavaHelper.tokenizeJavaOptions`).
- `--target_label` and `--injecting_rule_kind`. JavaBuilder and
  turbine treat an argument starting with `@` as a parameter file and
  `@@` as an escaped `@`, so a label that starts with `@` is written
  with one more `@` in front, as Bazel does.

`create_compilation_action`:

- Arguments as in `JavaCompileActionBuilder.buildParamFileContents()`:
  `--output`, `--native_header_output`, `--generated_sources_output`,
  `--output_manifest_proto`, `--compress_jar`, `--output_deps_proto`,
  `--bootclasspath`, `--system`, `--sourcepath`, `--processorpath`,
  `--processors`, `--source_jars`, `--sources`, `--javacopts ... --`,
  `--strict_java_deps`, `--direct_dependencies`,
  `--experimental_fix_deps_tool`; then `--classpath` and the classpath
  mode. Bazel writes two parameter files, always (flags, then
  classpath); the port does the same with two `Args`, unquoted, one
  argument per line.
- Classpath reduction. Bazel has three modes. In `bazel`, the default
  of Bazel 9, Bazel itself reads the `.jdeps` files of the
  dependencies when the action executes, runs a spawn with only the
  needed jars, and runs a second spawn with the full classpath if that
  fails. This cannot be expressed as an action whose inputs are fixed
  during analysis. In `javabuilder`, the default of Bazel 8, the
  action is static: it gets the full classpath,
  `--reduce_classpath_mode JAVABUILDER_REDUCED` and `--deps_artifacts`
  with the `.jdeps` files, and JavaBuilder first compiles against the
  reduced classpath and falls back in the same process. The port
  implements `javabuilder` and `off`. Reduction is switched off, as in
  Bazel, when strict deps are off, no `.jdeps` is produced, or a
  processor is listed in the toolchain's
  `reduced_classpath_incompatible_processors`.
- Inputs: sources, source jars, classpath, bootclasspath and system
  files, processor classpath and data, sourcepath, additional inputs,
  the `data` of the package configurations that match the label, the
  tool and the toolchain's `tools`.
- Resources: when there are resources, resource jars or classpath
  resources, javac writes `lib<name>-class.jar` and a `singlejar`
  action (`--normalize --dont_change_compression --exclude_build_data
  --no_strip_module_info`) merges it with the resources into the
  output. The path of a resource inside the jar follows
  `JavaHelper.getJavaResourcePath()`,
  `BazelJavaSemantics.getDefaultJavaResourcePath()` and
  `JavaUtil.getJavaPath()`, ported literally, including the Maven
  `src/*/resources` rule and the rule for nested Java roots.
- Gen-class jar: when requested, one more action running
  `java <toolchain jvm_opts> -jar GenClass_deploy.jar --manifest_proto
  --class_jar --output_jar`.

`create_header_compilation_action`:

- Arguments: `--output`, `--header_compilation_output` (the `-tjar`),
  `--output_deps`, `--bootclasspath`, `--sources`, `--source_jars`,
  `--injecting_rule_kind`, `--javacopts ... --`, `--target_label`.
- Only the processors with `generates_api` take part.
- If direct classpath is enabled and there are no such processors:
  mnemonic `Turbine`; the classpath is
  `header_compilation_direct_deps` (the full classpath if that is
  empty and the full one is not); `--reduce_classpath_mode NONE`; one
  parameter file, used only when the command line is long. The tool
  is `header_compiler_direct` when the toolchain has one. In the
  default toolchain this is a GraalVM native image of turbine for
  Linux x86-64, macOS and Windows.
- Otherwise: mnemonic `JavacTurbine`, full classpath with the same
  classpath modes and parameter files as `Javac`, `--processors`,
  `--builtin_processors`, `--processorpath`, `--direct_dependencies`,
  run with `header_compiler` on the JVM.
- `-Aexperimental_turbine_hjar` is added when
  `dagger.internal.codegen.ComponentProcessor` is among the
  processors, as Bazel does.

Bonanza's `ctx.actions.run()` accepts `mnemonic`, `toolchain`,
`execution_requirements`, `progress_message` and `resource_set` and
does not use them; the actions run in the rule's default exec group,
where Bazel uses the automatic exec group of the Java toolchain. For
the default toolchains these resolve to the same platform.

### Fragment, flags and other pieces

- `java_fragment` gains the missing members, each backed by the build
  setting that already exists in `@bazel_tools//command_line_option`.
  `reduce_java_classpath()` returns the upper-case name (`"OFF"`,
  `"JAVABUILDER"`), which is what `compile()` compares against.
  `use_header_compilation_direct_deps()` returns `True` and has no
  flag, as in Bazel 9.3.3. `default_javac_flags_depset` and
  `default_jvm_opts` come from `--javacopt` and `--jvmopt`.
- `experimental_java_classpath` exists in Bonanza with default
  `bazel`. Its default becomes `javabuilder` and the value `bazel` is
  removed.
- Settings that exist in Bonanza for features this design leaves out
  (`experimental_turbine_annotation_processing`,
  `experimental_inmemory_jdeps_files`,
  `experimental_java_header_input_pruning`,
  `experimental_local_java_optimization_configuration`) are checked by
  the compile functions: a non-default value fails.
- `java_plugins_flag_alias` becomes an ordinary Starlark rule in the
  embedded `bazel_tools` (which already loads from rules_java) and
  returns an empty `JavaPluginInfo` built with rules_java's public
  constructor. The native rule is removed from `builtins_core`.
  `--plugin` is not offered: Bonanza has no such flag today, and
  implementing it needs a label-list setting whose values become
  dependencies in the exec configuration, which `label_list_flag`
  does not do (it yields labels, not targets).
- The top-level `JavaInfo` and `JavaPluginInfo` stay defined, because
  `.bzl` files test `JavaInfo in target` without loading it, and in
  Bonanza no target provides them, so `False` is correct. Calling them
  fails with a message asking for a `load()` from rules_java. Today
  calling `JavaInfo(...)` silently returns an empty instance.
- `ctx.configuration.runfiles_enabled()` reads the existing
  `enable_runfiles` setting.
- `testing.TestEnvironment` is added as an alias of
  `RunEnvironmentInfo`.

## Running javac without persistent workers

### What Bazel does

`java_toolchain.javac_supports_workers` is true in the default
toolchain, and local Bazel runs `Javac` actions in persistent workers
by default. With the standard remote execution protocol Bazel does not
use workers: every `Javac` action is a fresh JVM. Running JavaBuilder
as an ordinary action on Bonanza's cluster therefore matches Bazel
with remote execution, and is slower only than Bazel on a developer
machine.

### Measurements

java_tools v16.0, OpenJDK 21.0.13, a 4 vCPU machine, inputs on local
disk with a warm page cache, the JVM options of the default toolchain
and approximately its javac options. The sources are synthetic
(generics, lambdas, streams; 12 methods per file), with no
dependencies and no annotation processors. "Warm" is the same
`BazelJavaBuilder.parseAndBuild()` called repeatedly in one JVM, after
about ten iterations. The second reader reproduced the first three
rows and contributed the others.

Wall time, seconds:

| | 1 file | 20 files | 200 files |
|---|---|---|---|
| Fresh JVM, 4 cores available | 1.5 | 3.3 | 8.8 |
| Fresh JVM, pinned to 1 core | 3.3 | 8.7 | 21.5 |
| Warm JVM, 4 cores available | 0.10 | 0.46 | 3.7 |
| Warm JVM, pinned to 1 core | 0.3 | 1.1 | 4.9 |
| Fresh, AppCDS + C1 only + serial GC, 4 cores | 0.75 | 2.2 | 12.4 |
| Same, pinned to 1 core | 1.3 | 3.3 | 13.1 |
| Fresh, Error Prone checks disabled, 4 cores | | | 5.1 |
| Warm, Error Prone checks disabled, 4 cores | | | 1.8 |
| Plain `javac`, fresh, 4 cores | 0.65 | 1.5 | 4.4 |

CPU time of a fresh JVM: 3.9 s, 10.2 s and 25.6 s. With the tuned
flags: 1.4 s, 3.6 s and 14 s.

What the numbers say:

- `java -version` takes 0.04 s. Starting a process and a JVM is not
  the cost. Loading and JIT-compiling javac and Error Prone is.
- Because the cost is warm-up, it does not go away for large targets:
  200 files take 2.4 times as long in a fresh JVM.
- A fresh JavaBuilder uses about three cores for JIT compilation and
  garbage collection. Without spare cores the wall time more than
  doubles. Bonanza's worker limits the number of concurrent actions,
  not their CPU, so on a busy worker the one-core row is the relevant
  one.
- A fresh action costs 4 to 10 times the CPU of a warm one, and more
  for very small targets.
- About half of the time for a large target, fresh or warm, is Error
  Prone, which the default toolchain enables and Maven and Gradle do
  not run unless asked.
- An AppCDS archive with C1-only compilation and serial GC roughly
  halves CPU at every size. On idle cores it helps small targets and
  hurts large ones; on one core it wins at every size. The default
  toolchain passes `-XX:-CompactStrings`, which disables even the
  JDK's built-in class data sharing; the archive has to be created
  without that flag.
- Header compilation with the native-image turbine takes 0.02 to
  0.05 s, against 0.3 to 0.4 s for turbine on the JVM.
- The warm rows are a ceiling for what a persistent worker gives. The
  first requests of a worker cost as much as a fresh JVM, warmth
  carries over only partly between different targets, and a worker
  cannot keep reading of the classpath or the work of annotation
  processors warm. The synthetic sources have neither, so real
  targets will show a smaller difference between fresh and warm.

Not measured: anything on Bonanza's workers. There the JDK, the 18 MB
JavaBuilder jar and the classpath are read through the virtual file
system. Whether the kernel page cache survives from one action to the
next for the same file decides whether these numbers carry over; this
has to be measured in stage 2.

### What this means for Maven and Gradle

Comparative numbers for Maven and Gradle were not measured; this
section is reasoning from how they work.

A Maven or Gradle build compiles all modules in one JVM that stays
warm, and Gradle keeps a daemon between builds and recompiles only the
classes affected by a change. A build on Bonanza pays the warm-up once
per target and always recompiles whole targets. Against that:

- With header compilation, a target's dependents only wait for its
  header jar, which native turbine produces in tens of milliseconds.
  All `Javac` actions of a build become runnable almost at once. Given
  enough cores (about three per concurrent `Javac`), the wall time of
  a clean build approaches that of the slowest single target rather
  than the sum over a chain of modules.
- Results are cached per target, and a change that leaves a header jar
  unchanged does not recompile dependents.

For clean and CI builds the warm-up costs CPU, and Bonanza can still
be ahead on wall time through parallelism and caching. For the
edit-compile loop on one target it is behind, and warm compilers would
not change that for large targets: a one-file change in a 200-file
target costs about 9 s fresh and still almost 4 s warm, where an
incremental compiler touches a few classes. The lever there is target
size. A conversion that makes one target per Maven module gets the
worst case; smaller targets get both faster actions and better
caching.

### Options

1. **Accept it.** No work. Parity with Bazel on standard remote
   execution.
2. **Tune the toolchain.** Everything here is configuration of
   `java_toolchain` in the repository being built, with no change to
   Bonanza, and stays hermetic: an AppCDS archive produced by an
   action and passed through `javabuilder_data` and
   `javabuilder_jvm_opts`; fewer JIT tiers and serial GC; Error Prone
   switched off or reduced where a project does not want it. JDK 24
   and later add an ahead-of-time cache with method profiles (JEP
   483, JEP 515) that fits the same mechanism; not measured.
3. **Long-lived compiler processes in `bonanza_worker`.** JavaBuilder
   speaks Bazel's worker protocol and accepts a working directory per
   request, so one process could serve actions with different input
   roots. It would need a way for an action to ask for a worker of a
   kind, a pool keyed by tool, JVM flags and tenant, limits on memory
   and lifetime, and a position on the fact that results are then no
   longer a function of the action alone: a compiler that keeps state
   between requests can leak it into outputs that are cached and
   shared. This is a design of its own.
4. **A native-image javac.** Rejected. JavaBuilder loads annotation
   processors and Error Prone checks at run time, which a closed-world
   native image cannot do.
5. **Checkpoint and restore of a warm JVM (CRaC).** Rejected for now:
   it needs a CRaC-enabled JDK and CRIU privileges in the worker
   containers.

### Recommendation

Implement stage 2 with option 1: JavaBuilder and turbine as ordinary
actions, with the native turbine wherever the toolchain provides it.
Do not build worker support as part of Java support. After stage 2,
measure real builds on the cluster: the share of `Javac` time, with
and without spare cores, with and without Error Prone, and the
overhead of the virtual file system. Then document option 2, which is
the cheapest improvement and the one that helps cluster throughput
most, and decide on option 3 with those numbers. Option 3 mainly
serves small targets built often on busy pools; it does not make
large targets competitive in the edit loop.

## Staged plan

### Stage 1: analysis, and stubs that fail

**Scope.** Every placeholder is replaced. The non-action functions are
implemented as described; `create_compilation_action` and
`create_header_compilation_action` get their real signatures and
`fail("... is not implemented")`. Java fragment, `ctx.tokenize`,
`runfiles_enabled`, `java_plugins_flag_alias`, top-level
`JavaInfo`/`JavaPluginInfo` that fail when called,
`testing.TestEnvironment`, the `experimental_java_classpath` default.
Result: packages with Java rules load; `java_toolchain`,
`java_runtime`, `java_package_configuration`, `java_import` and
toolchain resolution analyze; targets that compile Java fail in
analysis with a message naming the missing function.

**Schema changes.** The rule class name in `TargetReference.Configured`
and in the value of a configured target, for `target_kind`.

**Tests.** Go tests for `tokenize` (cases from Bazel's
`ShellUtilsTest`), `check_provider_instances` and `target_kind`.
Tests in `pkg/bazelclient/embeddedmodules/tests/` for
`expand_java_opts`, `collect_native_deps_dirs`, and a rule with a
computed default, to settle the note of 23 December. Analysis of
`@rules_java//toolchains:all` and of a `java_import`.

**Unlike Bazel.** `--plugin`, `--experimental_google_legacy_api` and
`--incompatible_java_info_merge_runtime_module_flags` do not exist.
`--experimental_java_classpath` defaults to `javabuilder` and has no
value `bazel`.

**Risks.** rules_java may use more of the rule API than the list
above on paths not read closely (`bootclasspath.bzl` and its
transition, `java_runtime`'s `hermetic_srcs`). Each gap found is a
loud failure. The `target_kind` field touches every place that creates
a target reference.

**Size.** About 300 lines of Starlark, 250 of Go, plus tests.

### Stage 2: compile and run java_library and java_binary

**Scope.** `java_compile.bzl` with both compile functions complete,
including the processor and `JavacTurbine` branches, resource jar and
gen-class: these are branches of the same two functions and are not
worth stubbing separately. Whatever the launcher, runfiles and deploy
jar of `java_binary` turn out to need. Targets: `java_library` with
sources, resources and dependencies; `java_binary` that builds and
whose launcher runs; `name_deploy.jar`; the source jar.

**Schema changes.** None expected: the actions use `ctx.actions.run()`
as it is.

**Tests.** End-to-end builds of a small workspace: library, binary,
resources with and without `resource_strip_prefix`, a strict deps
violation that must fail, a change in a method body that must leave
the header jar unchanged, a target in another repository (for the
label escaping). Comparison of the contents of the parameter files
with those Bazel 9.3.3 writes for the same targets under
`--experimental_java_classpath=javabuilder` (`bazel aquery`), which is
the strongest check of the port. The measurements listed under
"Recommendation".

**Unlike Bazel.**

- No persistent workers; `javac_supports_workers` and the related
  toolchain attributes are ignored.
- No `bazel` classpath mode. Apart from the default, the cost is in
  caching: the compile action's inputs are the full transitive
  classpath, so a change to any transitive header jar re-runs the
  action even when the target does not use it. Bazel's reduced spawn
  would be a cache hit in that case.
- No coverage instrumentation. `coverage_enabled` is already
  hard-coded to false in Bonanza while `--collect_code_coverage` is
  accepted; that existing gap is not addressed here.
- Turbine annotation processing, local Java optimizations, in-memory
  `.jdeps` rewriting, header input pruning and path mapping are left
  out; their flags fail on a non-default value. A toolchain that sets
  `jspecify_processor` fails in analysis for the packages it applies
  to.
- `--target_label` for targets outside the main repository is the
  canonical label; Bazel prints the apparent name as seen from the
  main repository. This changes the text of strict deps messages and
  the `Target-Label` manifest entry.
- A `resource_strip_prefix` explicitly set to the empty string behaves
  like an unset one.
- `--action_env` and the macOS variant of the UTF-8 environment are
  not applied.

**Risks.** Fidelity of the port: a wrong argument usually fails the
build, but a wrong classpath order or resource path changes outputs
silently, hence the comparison with `aquery`. Cost of reading the JDK
and large classpaths through the virtual file system. Exec platforms
without a native turbine (Linux arm64) run turbine on the JVM.

**Size.** 450 to 550 lines of Starlark, plus tests.

### Stage 3: tests, protos, plugins, Maven artifacts

**Scope.**

- `java_test`: the executable and its runfiles build. Bonanza has no
  `test` command, so running tests is outside this plan, and with it
  a large part of what "builds well" means for a converted project.
- `java_proto_library` and `java_lite_proto_library` from protobuf.
  Expected to need no new builtins.
- Plugins, end to end: a processor that generates sources, one that
  generates API, one listed in
  `reduced_classpath_incompatible_processors`, and the
  `AutoBazelRepositoryProcessor` option. The code is in stage 2; this
  is where it meets real processors.
- rules_jvm_external: the `maven` module extension and its repository
  rules with a lock file, `jvm_import`, and the `AddJarManifestEntry`
  tool. `jvm_import` itself is small; the extension and repository
  rules are the uncertain part, which is why this is not in stage 2.
  Unpinned installs run coursier and need a JDK where repository
  rules execute.

**Schema changes.** None expected.

**Tests.** A workspace with a JUnit test whose launcher is built and
executed as an action; a `java_proto_library`; the three plugin cases;
a pinned `maven.install` with a few artifacts and a target compiled
against them.

**Unlike Bazel.** Tests are built, not run. One-version enforcement
and import deps checking only as far as rules_java implements them in
Starlark actions.

**Risks.** rules_jvm_external uses a wide part of the repository API.
One JVM action per Maven artifact is where per-action warm-up adds up
most visibly: a project with 500 artifacts runs at least 500 of them,
each well under a second of real work.

**Size.** Mostly fixes of gaps found; estimated at 300 lines plus
tests. The least certain of the three.

## What TensorFlow is likely to hit

From `MODULE.bazel`, `.bazelrc` and the `BUILD` files at 1be6c903.
TensorFlow's own Java is small: about 15 `java_library`, about 35 Java
tests, 2 `java_binary`, 2 `java_proto_library`, 2
`java_lite_proto_library`, one `java_plugin`; the rest is Android.

- TensorFlow is written for Bazel 8 and gets Bazel 9 behaviour and
  rules_java 9.1.0 or later from Bonanza.
- `third_party/flatbuffers/flatbuffers.BUILD` calls `java_library`
  without loading it, relying on Bazel 8's autoloading. It is the
  only such file in TensorFlow. On Bonanza the name is undefined, so
  the whole package fails to load, including its C++ targets; it
  needs a one-line patch. Whether Bonanza reports this today was not
  tested.
- `tensorflow/tools/toolchains/java/BUILD` and one other package load
  `@bazel_tools//tools/jdk:default_java_toolchain.bzl`, which
  Bonanza's `bazel_tools` does not have. Either those loads are
  patched to `@rules_java//toolchains:default_java_toolchain.bzl` or
  a file that re-exports it is added.
- `maven.install` has no lock file, so resolution runs coursier with
  the JDK of the machine executing repository rules.
- `//tensorflow/java:tensorflow` uses a `java_plugin` with
  `generates_api = True`, so its header compilation runs on the JVM.
- `tf_java_test` puts a `cc_library` into `deps` of `java_test` and
  JNI libraries into `data`: the `CcInfo` path of `JavaInfo`
  (`cc_common.merge_cc_infos`, `transitive_native_libraries`) and
  `collect_native_deps_dirs` are exercised.
- `--java_runtime_version=remotejdk_21` in `.bazelrc`: the remote JDK
  repositories and their toolchain configuration repositories are
  used, not `local_jdk`.
- `rules_android` 0.6.6 (patched), `rules_android_ndk`,
  `android_library` and `android_binary` targets under
  `tensorflow/lite`: out of scope here.
- `grpc-java` 1.75.0 is a dependency of the module graph.
- Flags in `.bazelrc` that may not exist in Bonanza:
  `--experimental_repo_remote_exec`,
  `--experimental_downloader_config`,
  `--experimental_repository_downloader_retries`,
  `--experimental_guard_against_concurrent_changes`,
  `--experimental_link_static_libraries_once=false`,
  `--noincompatible_remove_legacy_whole_archive`,
  `--incompatible_disallow_empty_glob=false`,
  `--incompatible_default_to_explicit_init_py`.

## Open questions

1. Classpath mode. The proposal removes the `bazel` value and changes
   the default of an existing flag. The alternative is to keep
   accepting `bazel` and give it the `javabuilder` behaviour, which is
   friendlier to existing `.bazelrc` files and is a silent
   substitution.
2. `target_kind`: a field in every target reference, or a lookup in
   the package of the dependency.
3. Is a long-lived compiler process in the worker acceptable in
   principle, given that it weakens "the result depends only on the
   action"? If not, option 2 and JDK ahead-of-time caches are the
   ceiling.
4. Should Bonanza ship or recommend a tuned Java toolchain (AppCDS,
   JIT flags, Error Prone policy), or only document how to define
   one?
5. Should workers limit the CPU of an action? Without it, the cost of
   a fresh JVM depends on what else the worker is running.
6. Running tests: is a `test` command planned? Stage 3 stops at
   building test executables.
7. Is `--plugin` wanted? It needs a new kind of flag.
8. Coverage is left out entirely. Is that acceptable for Java?
9. Unpinned `maven.install`: require a JDK on the platform running
   repository rules, or require a lock file?
