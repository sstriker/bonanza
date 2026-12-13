# Copyright 2019 The Bazel Authors. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# WARNING:
# https://github.com/bazelbuild/bazel/issues/17713
# .bzl files in this package (tools/build_defs/repo) are evaluated
# in a Starlark environment without "@_builtins" injection, and must not refer
# to symbols associated with build/workspace .bzl files

"""Code for interacting with git binary to get the file tree checked out at the specified revision.
"""

_GitRepoInfo = provider(
    doc = "Provider to organize precomputed arguments for calling git.",
    fields = {
        "directory": "Working directory path",
        "shallow": "Defines the depth of a fetch. Either empty, --depth=1, or --shallow-since=<>",
        "revision": """Revision to clone, as accepted by "git clone --revision".
Either a commit hash, or the full name of a tag or branch.""",
        "remote": "URL of the git repository to fetch from.",
        "init_submodules": """If True, submodules will be cloned after cloning the
repository at the specified revision.""",
        "recursive_init_submodules": """if True, all submodules will be cloned recursively
after cloning the repository at the specified revision.""",
    },
)

def git_repo(ctx, directory, remove_git_directory = False):
    """ Fetches data from git repository and checks out file tree.

    Called by git_repository or new_git_repository rules.

    Args:
        ctx: Context of the calling rules, for reading the attributes.
        Please refer to the git_repository and new_git_repository rules for the description.
        directory: Directory where to check out the file tree.
        remove_git_directory: Whether to remove the .git directory after
        checking out the file tree.
    Returns:
        The struct with the following fields:
        commit: Actual HEAD commit of the checked out data.
        shallow_since: Actual date and time of the HEAD commit of the checked out data.
    """
    if ctx.attr.shallow_since:
        if ctx.attr.tag:
            fail("shallow_since not allowed if a tag is specified; --depth=1 will be used for tags")
        if ctx.attr.branch:
            fail("shallow_since not allowed if a branch is specified; --depth=1 will be used for branches")

    # Use shallow-since if given
    if ctx.attr.shallow_since:
        shallow = "--shallow-since=%s" % ctx.attr.shallow_since
    else:
        shallow = "--depth=1"

    revision = ""
    if ctx.attr.commit:
        revision = ctx.attr.commit
    elif ctx.attr.tag:
        revision = "refs/tags/" + ctx.attr.tag
    elif ctx.attr.branch:
        revision = "refs/heads/" + ctx.attr.branch

    git_repo = _GitRepoInfo(
        directory = ctx.path(directory),
        shallow = shallow,
        revision = revision,
        remote = str(ctx.attr.remote),
        init_submodules = ctx.attr.init_submodules,
        recursive_init_submodules = ctx.attr.recursive_init_submodules,
    )

    ctx.report_progress("Cloning %s of %s" % (git_repo.revision, git_repo.remote))
    if ctx.attr.verbose:
        print("git.bzl: Cloning %s repository %s using strip_prefix of [%s]" %
              (
                  " (%s)" % shallow if shallow else "",
                  ctx.name,
                  ctx.attr.strip_prefix if ctx.attr.strip_prefix else "None",
              ))

    ctx.delete(git_repo.directory)
    return _clone(ctx, git_repo, remove_git_directory)

# Shell script that clones a repository at a given revision.
#
# This is done using a single command, as opposed to running a separate
# command for each step. Running a command is cached based on the
# contents of the directory it is run in. The .git directory that is
# left behind by cloning contains data that differs between runs
# (timestamps in the index and the reflog, and the identity of the
# user), which would cause any subsequent steps to be rerun every time
# the repository is fetched. Removing the .git directory as part of the
# same command ensures that the resulting directory only depends on the
# contents of the commit that was checked out.
#
# For the same reason, git is run with a HOME directory that is created
# by the script, and the global configuration of the user running the
# command is ignored. Otherwise the checked out file tree could depend
# on the configuration of whichever user runs the command (e.g.,
# core.autocrlf). The system-wide configuration (/etc/gitconfig) is
# still respected, as that is where operators of workers configure
# mirrors, proxies, CA bundles and credential helpers. Configuration
# provided through GIT_CONFIG_COUNT and related environment variables
# is also left untouched.
#
# "git clone --revision" requires Git 2.49 or later. The version of Git
# is checked by this script, as opposed to a separate command, because
# results of commands are cached based on their inputs, which don't
# include the version of Git installed on the worker.
_CLONE_SCRIPT = """
set -eu
directory=$1
remote=$2
revision=$3
shallow=$4
submodules=$5
remove_git_directory=$6

# Only the commit and date of HEAD are written to standard output, so
# that they can be parsed by the caller.
exec 3>&1 1>&2

git_version=$(git version)
case "$git_version" in
"git version "[0-9]*.[0-9]*)
    version=${git_version#git version }
    major=${version%%.*}
    minor=${version#*.}
    minor=${minor%%[!0-9]*}
    ;;
*)
    major=0
    minor=0
    ;;
esac
if [ "$major" -lt 2 ] || { [ "$major" -eq 2 ] && [ "$minor" -lt 49 ]; }; then
    echo "Git 2.49 or later is required, while the worker provides: $git_version" >&2
    exit 1
fi

HOME=$(mktemp -d)
trap 'rm -rf "$HOME"' EXIT
XDG_CONFIG_HOME=$HOME
GIT_CONFIG_GLOBAL=/dev/null
export HOME XDG_CONFIG_HOME GIT_CONFIG_GLOBAL

# "core.fsmonitor=false" disables git from spawning a file system
# monitor which can cause hangs when cloning a lot.
# See https://github.com/bazelbuild/bazel/issues/21438
#
# "protocol.file.allow=always" allows cloning submodules from a local
# directory. It's necessary for Git 2.38.1 and associated backport
# versions.
# See https://github.com/bazelbuild/bazel/issues/17040
git() {
    command git -c core.fsmonitor=false -c protocol.file.allow=always "$@"
}

clone() {
    if [ "$submodules" = recursive ]; then
        git clone "$@" --recurse-submodules --revision="$revision" -- "$remote" "$directory"
    else
        git clone "$@" --revision="$revision" -- "$remote" "$directory"
    fi
}

# Like Bazel, first attempt a shallow clone. If that fails (e.g., due
# to missing server support, or because shallow_since is after the
# requested commit), fall back to cloning the full history. Any files
# left behind by the failed attempt are removed first. The directory
# itself is kept, as it may be the working directory of this script.
if [ -z "$shallow" ]; then
    clone
elif ! clone "$shallow"; then
    echo "Shallow fetch failed, fetching full history" >&2
    if [ -d "$directory" ]; then
        find "$directory" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
    fi
    clone
fi
cd "$directory"
if [ "$submodules" = init ]; then
    git submodule update --init --checkout --force
fi

git log -n 1 --pretty=format:%H%n%cd --date=raw >&3
if [ -n "$remove_git_directory" ]; then
    rm -rf .git
fi
"""

def _clone(ctx, git_repo, remove_git_directory):
    submodules = ""
    if git_repo.recursive_init_submodules:
        submodules = "recursive"
    elif git_repo.init_submodules:
        submodules = "init"

    bash_exe = ctx.os.environ["BAZEL_SH"] if "BAZEL_SH" in ctx.os.environ else "bash"
    st = ctx.execute(
        [
            bash_exe,
            "-c",
            _CLONE_SCRIPT,
            "git_repo",
            str(git_repo.directory),
            git_repo.remote,
            git_repo.revision,
            git_repo.shallow,
            submodules,
            "1" if remove_git_directory else "",
        ],
        environment = ctx.os.environ,
    )
    if st.return_code != 0:
        fail("error cloning %s of %s while working with @%s:\n%s" % (
            git_repo.revision,
            git_repo.remote,
            ctx.name,
            st.stderr,
        ))

    lines = st.stdout.split("\n")
    if len(lines) != 2:
        fail("unexpected output while obtaining the HEAD commit of @%s:\n%s" % (ctx.name, st.stdout))
    return struct(commit = lines[0], shallow_since = lines[1])

# The functions below perform the individual steps of fetching a
# repository, each as a separate git command. git_repo() no longer uses
# them, as it clones the repository using a single command. They are
# part of the public interface of this file in Bazel, and are loaded
# by other rule sets (e.g., aspect_rules_js uses init(), add_origin(),
# fetch(), reset() and clean() to fetch npm packages from git), which
# is why they are kept and behave as they do in Bazel. They operate on
# a struct providing the fields directory, shallow, fetch_ref,
# reset_ref and remote.

def init(ctx, git_repo):
    cl = ["git", "init", str(git_repo.directory)]
    st = ctx.execute(cl, environment = ctx.os.environ)
    if st.return_code != 0:
        _error(ctx.name, cl, st.stderr)

def add_origin(ctx, git_repo, remote):
    _git(ctx, git_repo, "remote", "add", "origin", remote)

def fetch(ctx, git_repo):
    args = ["fetch", "origin", git_repo.fetch_ref]
    st = _git_maybe_shallow(ctx, git_repo, *args)
    if st.return_code == 0:
        return
    if ctx.attr.commit:
        # Perhaps uploadpack.allowReachableSHA1InWant or similar is not enabled on the server;
        # fall back to fetching all branches, tags, and history.
        # The semantics of --tags flag of git-fetch have changed in Git 1.9, from 1.9 it means
        # "everything that is already specified and all tags"; before 1.9, it used to mean
        # "ignore what is specified and fetch all tags".
        # The arguments below work correctly for both before 1.9 and after 1.9,
        # as we directly specify the list of references to fetch.
        ctx.report_progress("Cloning %s of %s (shallow fetch failed, fetching full history)" % (git_repo.reset_ref, git_repo.remote))
        _git(
            ctx,
            git_repo,
            "fetch",
            "origin",
            "refs/heads/*:refs/remotes/origin/*",
            "refs/tags/*:refs/tags/*",
        )
    else:
        _error(ctx.name, ["git"] + args, st.stderr)

def reset(ctx, git_repo):
    _git(ctx, git_repo, "reset", "--hard", git_repo.reset_ref)

def clean(ctx, git_repo):
    _git(ctx, git_repo, "clean", "-xdf")

def update_submodules(ctx, git_repo, recursive = False):
    if recursive:
        # "protocol.file.allow=always" allows the submodule command clone from a local directory.
        # It's necessary for Git 2.38.1 and assoicated backport versions.
        # See https://github.com/bazelbuild/bazel/issues/17040
        _git(ctx, git_repo, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "--checkout", "--force")
    else:
        _git(ctx, git_repo, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--checkout", "--force")


def _git(ctx, git_repo, command, *args):
    start = [command]
    st = _execute(ctx, git_repo, start + list(args))
    if st.return_code != 0:
        _error(ctx.name, ["git"] + start + list(args), st.stderr)
    return st.stdout

def _git_maybe_shallow(ctx, git_repo, command, *args):
    start = [command]
    args_list = list(args)
    if git_repo.shallow:
        st = _execute(ctx, git_repo, start + [git_repo.shallow] + args_list)
        if st.return_code == 0:
            return st
    return _execute(ctx, git_repo, start + args_list)

def _execute(ctx, git_repo, args):
    # "core.fsmonitor=false" disables git from spawning a file system monitor which can cause hangs when cloning a lot.
    # See https://github.com/bazelbuild/bazel/issues/21438
    start = ["git", "-c", "core.fsmonitor=false"]
    return ctx.execute(
        start + args,
        environment = ctx.os.environ,
        working_directory = str(git_repo.directory),
    )

def _error(name, command, stderr):
    command_text = " ".join([str(item).strip() for item in command])
    fail("error running '%s' while working with @%s:\n%s" % (command_text, name, stderr))
