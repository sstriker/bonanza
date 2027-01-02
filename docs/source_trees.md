# Design: source trees and files copied from the repo platform

Status: implemented. All steps of the [migration plan](#migration-plan)
have been implemented. The motivation below describes the state of
affairs before this work started.

## Motivation

There are three problems with the way source files of repos are
currently exposed to the rest of the analysis.

### Files copied from the repo platform

Repo rules run on the repo platform, and they regularly create symbolic
links pointing to files that are part of that platform's installation
(e.g., a JDK under `/usr/lib/jvm`). Build actions may run on a
different platform, so these files need to be copied into storage.

This is currently done by `RepoPlatformHostPath`, which asks a worker
to run `cp -RH ${path} captured`. Any symbolic links in the captured
tree that point to locations outside of it cause `RepoPlatformHostPath`
to be invoked recursively, and the results are placed in the repo in
place of the symbolic link. This has a couple of downsides:

- Symbolic links on the repo platform turn into regular files and
  directories, meaning the same file may be copied many times, and
  tools that inspect their own location through symbolic links (e.g.,
  `java` resolving `/etc/alternatives/java`) see a different layout
  than they would on the host.

- Symbolic links that form a cycle across multiple captured paths cause
  `RepoPlatformHostPath` keys to depend on each other. This is a
  dependency cycle in the evaluation graph, which cannot be resolved.

### Resolving files requires multiple repos

`FileProperties` uses `reposFilePropertiesResolver` to resolve paths
within a fictive directory that contains all repos as siblings, so that
symbolic links of shape `../${other_repo}/${file}` resolve properly.
As a consequence, `FileProperties` and the source file case of
`FileRoot` may need to request any number of `Repo` values. `FileRoot`
also contains its own logic for copying a source file and the symbolic
links leading up to it (`fileAndDependenciesCopier`).

### Granularity of dependencies

`FileProperties` and `FilesInPackage` depend on the `Repo` value of the
repo containing the file or package. Any change to that repo causes
them to be recomputed for all files and packages in it, even if they
are nested deep inside a directory hierarchy that was not touched. This
is especially painful for the main repo, which changes on almost every
build.

## Overview

All files in the input root that originate from source files are placed
under `external/`, while in runfiles directories they are placed at the
top level. In both cases repos are siblings of each other. This
document calls this directory the *repos root directory*, and proposes
the following:

1. Model files copied from the repo platform as a fictive repo named
   `copied_from_repo_platform`, which uses the same pathname layout as
   the repo platform itself (e.g.,
   `external/copied_from_repo_platform/usr/lib/jvm/...` in the input
   root, and `foo.runfiles/copied_from_repo_platform/usr/lib/jvm/...`
   in runfiles directories). Symbolic links pointing into it are kept
   as symbolic links.

2. Replace `Repo` with a new function, `SourceTree`, which takes a
   path of shape `${repo}` or `${repo}/a/b/c`, referring to a file, a
   directory or a symbolic link. It produces a small repos root
   directory that contains that path, together with everything needed
   to resolve it and everything that symbolic links contained in it can
   reach, whether in the same repo, another repo or
   `copied_from_repo_platform`. Requesting `SourceTree` for a path
   consisting of just a repo name causes the repo to be fetched.

3. Remove `FileProperties`. Its callers request `SourceTree` for the
   file and look the file up in the resulting tree.

4. Only permit requesting `FileRoot` for output files (i.e., files that
   have an owner). Callers that need the root of a source file request
   `SourceTree` directly, instead of going through `FileRoot`.

## The `copied_from_repo_platform` repo

### Layout and symbolic links

A build may have multiple repo platforms, each of which has a directory
of its own in this repo. A file at absolute path `/p` on a repo platform
named `linux` is thus placed at `copied_from_repo_platform/linux/p` in
the repos root directory. For brevity, all other paths in this document
leave out the name of the repo platform.

Symbolic links are rewritten as follows:

- A symbolic link created by a repo rule whose target is an absolute
  path outside the stable input root is rewritten to a relative path
  pointing into `copied_from_repo_platform`. For example, a symbolic
  link at `${repo}/a/b/java` pointing to `/usr/lib/jvm/bin/java`
  becomes `../../../copied_from_repo_platform/usr/lib/jvm/bin/java`.
  Absolute targets inside the stable input root continue to be
  relativized as they are today.

- A symbolic link captured from the repo platform with an absolute
  target is rewritten to a relative path that stays within
  `copied_from_repo_platform`. For example,
  `/usr/lib/jvm/java -> /etc/alternatives/java` becomes
  `copied_from_repo_platform/usr/lib/jvm/java -> ../../../etc/alternatives/java`.
  As `/..` resolves to `/` on the host, leading `..` components that
  would escape `copied_from_repo_platform` must be dropped.

- Relative symbolic links captured from the repo platform are kept
  verbatim, except for leading `..` components that would escape
  `copied_from_repo_platform`, which are dropped for the same reason.
  Their targets may need to be captured as well.

- `..` components following other components (e.g.,
  `/opt/foo -> a/../../../etc/x`) may also escape
  `copied_from_repo_platform`, depending on what the preceding
  components resolve to. Whether this happens can only be determined
  once everything the symbolic link refers to has been captured. These
  symbolic links are resolved physically within the captured tree,
  treating `..` in the root directory like the host does. If that
  happens, the target is replaced with the relative path of the
  location it resolves to (`../etc/x` in the example above).

Because symbolic links are preserved, a cycle of symbolic links on the
host becomes a cycle of symbolic links in storage. That is harmless:
path resolution already uses `path.NewLoopDetectingScopeWalker()`.

### Capturing

Paths on the repo platform are exposed through `SourceTree` as well:
`SourceTree(copied_from_repo_platform/usr/lib/jvm)` yields a repos root
directory containing `copied_from_repo_platform/usr/lib/jvm`, together
with everything its symbolic links can reach on the repo platform. For
example, on a system with a merged `/usr`,
`SourceTree(copied_from_repo_platform/bin/ls)` yields a symbolic link
`copied_from_repo_platform/bin -> usr/bin` and a regular file at
`copied_from_repo_platform/usr/bin/ls`.

Unlike paths inside repos, these values are not computed by narrowing
the value of the parent directory: that would require capturing all of
`/usr` just to obtain a single JDK. Instead, the value is computed as
follows:

- `RepoPlatformHostPath` captures a single path on a worker. Instead
  of letting the operating system resolve the path, a shell script
  resolves it one component at a time using `test -L` and `readlink`.
  Every symbolic link it encounters is recreated at its original
  location, every directory it passes through is created, and the file
  or directory the path resolves to is copied
  using `cp -RP`, meaning symbolic links contained in it are not
  followed. On systems with a merged `/usr`, `/lib` is a symbolic link
  to `usr/lib`. Capturing `/lib/x86_64-linux-gnu/libc.so.6` therefore
  yields a symbolic link `copied_from_repo_platform/lib -> usr/lib` and
  a regular file at
  `copied_from_repo_platform/usr/lib/x86_64-linux-gnu/libc.so.6`.
  Creating a real directory named `lib` would conflict with any later
  capture that observes `lib` as a symbolic link. Physical resolution
  also ensures `..` components following a symbolic link are
  interpreted the same way as on the host.

- The value of `RepoPlatformHostPath` contains the captured tree with
  all absolute symbolic links rewritten, plus the absolute paths of
  symbolic links contained in the captured directory whose targets may
  lie outside of it (as determined using
  `EscapementCountingScopeWalker`), or whose targets contain `..`
  components following other components. Listing the paths of these
  symbolic links instead of their targets means that `SourceTree` only
  requests `RepoPlatformHostPath` for normalized paths, even if the
  targets contain `..` components that need to be resolved physically.
  `RepoPlatformHostPath` no longer invokes itself.

- `SourceTree(copied_from_repo_platform/p)` requests
  `RepoPlatformHostPath(/p)`, and then requests `RepoPlatformHostPath`
  for each of the symbolic links that remain to be captured, merging
  the results. It keeps track of the set of paths that have already
  been requested, so that cycles of symbolic links on the host
  terminate. All paths discovered in one round are requested before
  reporting missing dependencies, so that they are captured in
  parallel. Symbolic links whose targets contain `..` components
  following other components are then resolved as described above.
  Finally, `p` is copied out of the merged tree in the same way as when
  narrowing paths inside repos.

Paths on the repo platform may contain `..` components. When a repo
rule creates a symbolic link to `/usr/lib/../bin/java`, `path.Builder`
cannot remove the `..` without knowing whether `/usr/lib` is a
symbolic link. Like paths inside repos, keys of the shape
`copied_from_repo_platform/p` don't permit `..` components. Repo rules
therefore resolve them physically before requesting `SourceTree` for
the target: they request `RepoPlatformHostPath` for the path, whose
key permits `..` components, and resolve the path within the result,
which contains the symbolic links that were followed. As on the host,
`/..` resolves to `/`. If the path does not exist, the symbolic link
is made to point to itself, so that it remains dangling.

`SourceTree(copied_from_repo_platform/p)` must not request
`SourceTree` for the paths that remain to be captured. Doing so would
turn a cycle of symbolic links on the host that spans multiple captured
paths (e.g., `/a/x -> /b` and `/b/y -> /a`) into a cycle in the
evaluation graph. `RepoPlatformHostPath` is the non-recursive primitive
that prevents this.

Repo rules request `SourceTree(copied_from_repo_platform/p)` for
absolute symbolic link targets on the repo platform, instead of
following them up themselves. This means that the closure of a path on
the repo platform is computed only once, even if multiple repo rules
create symbolic links to it (e.g., to the same JDK).

### Reserving the name

Canonical names of repos created by Bzlmod always contain a `+`. Unlike
Bazel, Bonanza has no exceptions for built-in repos: `bazel_tools` is
called `bazel_tools+`. `copied_from_repo_platform` therefore cannot
collide with any repo.

As `SourceTree` accepts paths starting with
`copied_from_repo_platform`, it must not be possible to reach them
through a label (e.g., `@@copied_from_repo_platform//:etc/passwd`). As
canonical repo names are required to contain a `+`, parsing such a
label already fails. The helper functions that convert labels to
`SourceTree` paths therefore don't need to perform any additional
checks.

## `SourceTree`

### Key and value

```
message SourceTree {
  message Key {
    option (bonanza.model.evaluation.description.key_description) = {
      template: "Obtaining source tree {path}"
    };
    // Path of a file, directory or symbolic link, of shape "${repo}"
    // for the root directory of a repo, or "${repo}/a/b/c" for a path
    // inside of it. The first component is a canonical repo name. The
    // path MUST NOT contain "." or ".." components, or leading,
    // trailing or redundant slashes.
    string path = 1;
  }

  message Value {
    // A repos root directory containing the requested path, everything
    // needed to resolve it, and everything that symbolic links
    // contained in it can reach.
    repeated bonanza.model.filesystem.DirectoryEntry root_directory = 1;
  }
}
```

The value is always a repos root directory, regardless of the depth of
the requested path, so that relative symbolic links keep resolving the
same way. It is closed: none of the symbolic links contained in it
escape it, so its `maximum_symlink_escapement_levels` is 0.

More precisely, the value is the smallest closed subset of the full
repos root directory for which resolving the requested path (following
symbolic links) yields the same result as in the full repos root
directory, and which, if the path resolves to a directory, contains that
directory in full. Depending on what the path refers to, this means:

- **A directory:** the path leading up to it and its full contents,
  plus everything that symbolic links inside it can reach.

- **A regular file:** the path leading up to it and the file itself.

- **A symbolic link:** the symbolic link itself, plus whatever its
  target resolves to, including any further symbolic links along the
  way.

If any component of the path is a symbolic link, the value contains that
symbolic link and the path to its target, so that the requested path
still resolves within the value. Callers can therefore request
`SourceTree` for any path, without having to resolve symbolic links
first.

If the path does not exist, or one of its components resolves to a
regular file, the value is an empty directory. This cannot be confused
with an existing empty directory, as the value of an existing path
always contains the path leading up to it. It also means that all
non-existent paths yield an identical value.

Symbolic links whose targets do not exist are treated differently.
Resolving such a path in the value must fail in the same way as it
would in the full repos root directory. The value therefore contains
the symbolic link and everything up to the point where resolution of
its target fails: the symbolic links followed along the way, and the
directories leading up to the missing component. This lets callers
distinguish a missing path (empty value) from a dangling symbolic link
(non-empty value in which resolution fails). The same applies to
dangling symbolic links contained in a directory that is copied in
full: they are kept as is, together with whatever their targets
partially resolve to.

The value is stored inline, in the same way as the value of `FileRoot`.
The value for a single file only consists of a handful of small
directories, so loading thousands of `BUILD` and `.bzl` files does not
cause thousands of separate directory objects to be written.

### Top level: `${repo}`

`SourceTree(${repo})` fetches the repo, taking over the role of the
former `Repo` function. How the result is placed in the repos root
directory depends on how the repo is obtained.

**Repos created by repo rules.** Whenever a repo rule accesses a path
inside another repo Y (`maybeAddExternalRepo()`), `SourceTree(Y)` is
requested and merged into the `external/` directory of the repo rule's
input root. As values of `SourceTree` are closed, the input root then
also contains whatever symbolic links in Y can reach. This fixes an
existing issue where a repo rule reading through a symbolic link from Y
into some other repo W would observe a dangling symbolic link, because
W was never added to the input root.

As multiple values may contain parts of the same repo, the input root
keeps track of which repos have been added in full, instead of checking
whether `external/${repo}` exists.

Labels contained in the attributes of a repo rule may also refer to
targets. If the repo rule accesses such a label, and no source file with
that name exists, the target is built. Its output is then placed in the
input root at the location at which the source file would have resided.
This allows existing repo rules to use files that are generated as part
of the build:

```python
http_archive(
    name = "mylib",
    build_file = "//:mylib_build_file",  # Created by an action.
    ...
)
```

If there is no such target either, the file does not exist. Repo rules
can therefore still be provided labels of optional files.

The target must have exactly one file in `DefaultInfo.files`, which may
be a directory. As repos don't have a configuration, it is built using
the default values of all build settings. This also means that there is
no target platform. Targets that need one can be declared using a rule
that applies a transition. If its outcome is equal to the configuration
that is used by the rest of the build, no targets are built twice.

Only labels contained in attributes are considered, so that the targets
on which a repo may depend are known without evaluating the repo rule.
For the same reason that Bazel cannot support this (i.e., repos need to
be fetched before targets can be built), this is not provided to module
extensions. Repos that depend on themselves are reported as cyclic
dependencies.

Once the repo rule completes, its symbolic links are made relative and
files on the repo platform are captured (see [The
`copied_from_repo_platform` repo](#the-copied_from_repo_platform-repo)).
The value is then created by copying `external/${repo}` out of the input
root into an empty repos root directory, together with everything that
its symbolic links can reach, using the same logic that `FileRoot`
uses to copy source files and the symbolic links leading up to them.
No additional values need to be requested to do this:

- Symbolic links between repos are created using
  `repository_ctx.symlink()`, which unpacks its target as a path. If
  that path lies inside repo Y, Y is added to the input root
  (`externalRepoAddingPathUnpackerInto`). This also applies to targets
  that are provided as plain strings (e.g., `"../Y/foo"`).

- Absolute symbolic links pointing to the repo platform are rewritten
  to point into `copied_from_repo_platform`, and
  `SourceTree(copied_from_repo_platform/${target})` is merged into the
  input root for each of them (see
  [Capturing](#capturing)).

Symbolic links whose targets are not present in the input root (e.g.,
ones created by commands run through `repository_ctx.execute()` that
point into a repo that was never accessed) are kept as dangling
symbolic links. This also applies to symbolic links that point above
the repos root directory. Neither causes fetching the repo to fail.
`maximum_symlink_escapement_levels` is used to skip subtrees that
cannot contain any escaping symbolic links.

**Other repos.** Repos fetched from a registry, overridden using local
overrides, and the main repo are placed into an empty repos root
directory as is. These practically never contain symbolic links
pointing into other repos. Any that do exist are treated as dangling.

The root directory of the value only contains a small number of
entries: the repo itself, and any other repos and
`copied_from_repo_platform` that it reaches. It can therefore be stored
inline, like the values of nested paths.

### Nested paths: `${repo}/a/b/c`

`SourceTree(${repo}/a/b/c)` requests `SourceTree(${repo}/a/b)`, and
narrows its value down. The parent's value resolves `${repo}/a/b` to a
directory (or is empty, in which case the result is empty as well), and
is closed. Narrowing therefore never needs to request any other values:

1. Copy the path leading up to `${repo}/a/b`, including any symbolic
   links that need to be followed to reach it.

2. Look up `c` in the directory that `${repo}/a/b` resolves to:

   - If it is a regular file, copy it.

   - If it is a directory, copy it in full. For every symbolic link in
     it that escapes it, resolve it in the parent's value, and copy the
     files and symbolic links it reaches. If
     `maximum_symlink_escapement_levels` of `c` is 0, this step can be
     skipped.

   - If it is a symbolic link, copy it, resolve it in the parent's
     value, and copy whatever it reaches in the same way. If its
     target does not exist, copy everything up to the point where
     resolution fails.

   - If it does not exist, return an empty value.

As a result, only `SourceTree(${repo})` requests other repos and paths
on the repo platform.

### Granularity and early cutoff

Any change to a repo causes `SourceTree(${repo})` to be recomputed,
followed by the nested paths depending on it. The benefit of computing
nested paths by narrowing their parent is that a value that remains
identical stops invalidation from propagating further. The value of a
single file only changes when that file, the path leading up to it, or
anything its symbolic links reach changes.

This relies on the evaluator performing early cutoff when a recomputed
value is identical to its previous value. `RecursiveComputer` already
does this: cache entries of an evaluation are looked up using hashes of
the keys and values of its dependencies
(`computeDependenciesHashRecordReference()`). An evaluation whose
dependencies yield values identical to those of a previous evaluation
gets a cache hit, both within a single build and across builds.

Computing a deeply nested path directly from the top-level value would
be equivalent in terms of output, but would lose these intermediate
cutoff points.

## Consumers

### Former callers of `FileProperties`

Loading `MODULE.bazel`, `REPO.bazel`, `BUILD` and `.bzl` files, and
patch files referenced by modules, used to request `FileProperties`.
They now call `getSourceFileProperties()`, which requests `SourceTree`
for the file, resolves the file's path within the value, following any
symbolic links, and returns its properties. If the path does not exist,
it returns an unset message. If it resolves to a directory, it returns
an error.

This removes `FileProperties` and `reposFilePropertiesResolver`. It also
removes the clash between `model_analysis_pb.FileProperties` and
`model_filesystem_pb.FileProperties`.

### `FileRoot`

If `FileRoot` kept supporting source files, its value would merely be
the value of `SourceTree`, possibly placed under `external/`. This adds
a layer of indirection without adding any information: every source
file would get an additional key, and its tree would be stored twice
(once per directory layout), on top of the copy in `SourceTree`.

`FileRoot` therefore only accepts files that have an owner, and fails
otherwise. Its callers use `getFileRootDirectory()`, which requests
`FileRoot` for output files and `SourceTree` for source files. The
value of `SourceTree` is placed under `external/` for the input root
layout, and at the top level for the runfiles layout. As `SourceTree`
yields an empty directory for paths that don't exist,
`getFileRootDirectory()` resolves source files within the value, so that
missing source files are still reported as errors. The callers are:

- `addFileToMergedDirectory()`, used by `FilesRoot` and
  `TargetActionInputRoot`, which merges the result into a
  `MergedDirectory`.

- Target completion, which only requests the file to ensure that it
  exists, or has been built.

- Output files created with `ctx.actions.symlink()`, which may point to
  source files. `FileRoot` validates the target of the symbolic link
  and merges it into its value.

- `ctx.actions.expand_template()`, of which the template may be a
  source file.

- `expandFileIfDirectory()` only requests `FileRoot` for directories
  declared with `ctx.actions.declare_directory()`, which always have an
  owner. It needs no changes.

`fileAndDependenciesCopier` remains shared between `SourceTree` and
`FileRoot`, as `FileRoot` also uses it to copy individual outputs out of
the results of target actions.

### Merging

The input root of a single action may contain files coming from
multiple `SourceTree` values, with overlapping contents (e.g.,
`copied_from_repo_platform/usr/lib/jvm` in one, and
`copied_from_repo_platform/usr/lib/jvm/bin/java` in another). These
originate from the same `SourceTree` and `RepoPlatformHostPath`
values, so
they never contradict each other. Merging them is a union, and the merge
must accept identical entries on both sides.

### `FilesInPackage`

`FilesInPackage` (used by `Glob`) requests `SourceTree(${repo}/${package})`
and resolves the package's directory within it. Its value is a repos
root directory, containing the package directory at its original path,
plus everything `glob()` may reach from it through symbolic links. This
allows `Glob` to follow symbolic links to any location, just like
Bazel's `glob()`. `Glob` starts walking at the package's path within the
value, and its symbolic link resolution only stops at the root of the
value.

The value is a subset of the value of `SourceTree`:

- File contents are stripped everywhere.

- Directories that are packages are reduced to just their `BUILD` or
  `BUILD.bazel` file, which is all `Glob` needs to determine that it
  should not descend into them. `Glob` checks whether a directory is a
  package whenever it descends into one, regardless of whether it got
  there through a symbolic link. This matches Bazel, which treats a
  directory reached through a symbolic link as a package boundary if
  it contains a `BUILD` file.

- Directories are not reduced by identity, but by reachability.
  Symbolic links may resolve through nested packages (e.g.,
  `link -> nested/dir`, where `nested` is a package), and `glob()` may
  descend into `link`. `FilesInPackage` therefore copies the parts of
  `SourceTree` in the same way `Glob` traverses them: directories that
  `Glob` may descend into are copied in full, while directories that
  are merely traversed while resolving symbolic links only contain
  the entries needed for resolution. Anything in `SourceTree` that is
  only reachable from within nested packages is omitted.

Because file contents are stripped, edits that only change the
contents of files in a package yield an identical `FilesInPackage`
value, and stop at that point if the evaluator performs early cutoff.

`Glob` reports an error if symbolic links cause a directory to be
traversed while it is already being traversed, as this would cause
infinite expansion of patterns like `**`.

### `PackagesAtAndBelow`

`PackagesAtAndBelow` also calls `getPackageDirectory()`. It scans for
packages below a base package and does not follow symbolic links, so
symbolic links reaching into other repos are irrelevant to it. It
ignores anything in the value of `SourceTree` outside the base
package's directory.

## Migration plan

Each step can be landed and validated separately.

1. *(Done.)* Replace `Repo` with `SourceTree`, initially only
   supporting paths consisting of just a repo name. Let repo rules
   merge the values of other repos into their input roots, and let
   `ComputeFilePropertiesValue()`, the source file case of `FileRoot`
   and `getPackageDirectory()` resolve paths within the value. Files
   from the repo platform are still copied into repos at this point.
   `reposFilePropertiesResolver` can be removed.

2. *(Done.)* Introduce `copied_from_repo_platform`. Make
   `RepoPlatformHostPath` non-recursive: capture without following
   symbolic links, resolve intermediate components using `lstat()`,
   and return the list of symbolic links that remain to be captured.
   Let `SourceTree(copied_from_repo_platform/p)` compute the closure of
   a path on the repo platform. Let repo rules rewrite symbolic links
   with targets on the repo platform to point into
   `copied_from_repo_platform`, and merge the corresponding
   `SourceTree` values into their input roots. Reject
   `copied_from_repo_platform` as a repo name when converting labels to
   `SourceTree` paths. Remove
   `changeTrackingDirectorySymlinksRelativizer`, folding the remaining
   relativization of symbolic links within the stable input root into
   `moduleOrRepositoryContext`.

   This must not happen before step 1: without `SourceTree`, nothing
   would be able to resolve symbolic links pointing into
   `copied_from_repo_platform`. The new way of capturing can be
   developed and prototyped independently, though.

3. *(Done.)* Add support for paths inside repos to `SourceTree`. Migrate
   the callers of `FileProperties` to request `SourceTree` for the file
   itself, and remove `FileProperties`.

4. *(Done.)* Let callers of `FileRoot` request `SourceTree` for source
   files, and make `FileRoot` reject files that don't have an owner.

5. *(Done.)* Migrate `FilesInPackage` to `SourceTree`, while keeping
   the current behavior of `Glob`: `FilesInPackage` still returns just
   the package directory, with nested packages removed.

6. *(Done.)* Change the behavior of `Glob`: let `FilesInPackage`
   return a repos root directory, keep the `BUILD` files of nested
   packages instead of removing those directories, and let `Glob`
   follow symbolic links outside the package. Doing this separately from step 5 makes it
   easier to attribute changes in the results of `glob()`.

## Risks and open questions

- **Dangling symbolic links between repos.** Symbolic links pointing
  into other repos that were not created through `repository_ctx`
  (e.g., ones contained in extracted archives, created by commands run
  through `repository_ctx.execute()`, or present in local repos) are
  now treated as dangling. Previously these resolved lazily, as files
  were looked up through them. Such symbolic links are rare.

- **Early cutoff and graphlets.** As described in
  [Granularity and early cutoff](#granularity-and-early-cutoff),
  `RecursiveComputer` performs early cutoff based on the values of
  dependencies. It hasn't been verified whether hoisting dependencies
  into graphlets weakens this for chains of `SourceTree` values.

- **Number of keys.** Every file and every directory leading up to it
  gets a `SourceTree` value of its own. Values of nested paths are
  stored inline and are small, but the number of evaluations grows with
  the depth of the files being accessed. In addition, any edit to the
  main repo causes `SourceTree(_main)` to be recomputed, including the
  processing of its escaping symbolic links. This should be cheap due to
  `maximum_symlink_escapement_levels`, but should be measured on a large
  repo before migrating callers to nested paths.

- **Capturing on the worker.** Capturing without following symbolic
  links and resolving intermediate components using `lstat()` may be
  expressible as a shell script run through `cp -RP`, but may also
  require dedicated support in the worker. This should be prototyped
  early against a real installation (e.g., a JDK in `/usr/lib/jvm`
  that is reached through `/etc/alternatives`).

- **Broader invalidation.** A change to repo Y now invalidates
  `SourceTree(X)` if X's repo rule accessed Y. This was already the
  case for `Repo(X)`, but the value of `SourceTree(X)` now also changes
  if X contains symbolic links into the parts of Y that changed.

- **Progress messages.** The key description of `Repo` ("Fetching
  @@repo") is more informative than a generic one for `SourceTree`.
  Keys consisting of just a repo name could use a dedicated
  description.

- **Consistency of the repo platform.** `RepoPlatformHostPath` values
  are keyed by the name of the repo platform and the path only. If
  files on the repo platform change, there is no mechanism to
  invalidate them. This is not a new problem.

## Alternatives considered

### Copying files from the repo platform into the repo

This is the current approach. It loses symbolic links and cannot deal
with cycles, as described in the [Motivation](#motivation).

### Keeping `Repo` separate from `SourceTree`

An earlier version of this design kept `Repo` as a function returning
the raw contents of a single repo, with `SourceTree(${repo})` requesting
`Repo` for X and for every repo X contains symbolic links into. The
concern was that `SourceTree(X)` requesting `Repo(Y)` could introduce
dependency cycles. As symbolic links between repos are created through
`repository_ctx.symlink()`, `Repo(X)` already depends on `Repo(Y)` in
those cases, so no new cycles are introduced. Collapsing the two
functions removes a layer, lets the closure be computed from the repo
rule's input root without requesting any values, and gives repo rules
input roots in which symbolic links between repos resolve.

### Adding a separate field for copied files to `Repo`

`Repo` could gain a second field containing only the files copied from
the repo platform. This keeps the repo's own tree unchanged, but
doesn't address resolving symbolic links into other repos, and forces
path resolution to track which repo's copied files to use after
following a symbolic link across repos.

### Separate `SourceDirectory` and `SourceFileProperties` functions

An earlier version of this design had a `SourceDirectory` function that
only accepted directories without symbolic links in their paths, and a
`SourceFileProperties` function (a renamed `FileProperties`) that
looked files up in it. Collapsing them into `SourceTree`:

- leads to a single narrowing step that handles files, directories and
  symbolic links alike, and removes the need for callers to resolve
  symbolic links in paths before making a request;

- makes dependencies on individual files as fine-grained as possible,
  as the value of a file no longer changes when other files in the same
  directory change;

- lets callers of `FileRoot` use the value of a source file directly,
  instead of having `FileRoot` copy files out of a directory.

### A dedicated "does not exist" result

`SourceTree` could return an explicit marker for non-existent paths. As
values always contain the path leading up to the requested path, an
empty directory is already unambiguous.

### Separate fields for the repo name and the path

The key of `SourceTree` could consist of a canonical repo name and a
path relative to the root of the repo, like the key of the former
`FileProperties`. The root directory of a repo would then need to be
expressed as an empty path. As `path.Trace.GetUNIXString()` returns
`.` for an empty path, this would introduce an ambiguity between `""`
and `"."`. Using a single path whose first component is the repo name
avoids this.

### Computing the closure of repo platform paths recursively

`SourceTree(copied_from_repo_platform/p)` could compute its closure by
requesting `SourceTree(copied_from_repo_platform/${target})` for each
symbolic link target it was unable to capture, in the same way the
former `RepoPlatformHostPath` invoked itself. This would give every path
along the way its own cached value, but cycles of symbolic links on the
host spanning multiple captured paths would become cycles in the
evaluation graph. Keeping `RepoPlatformHostPath` non-recursive, and
tracking visited paths within a single evaluation of `SourceTree`,
avoids this.
