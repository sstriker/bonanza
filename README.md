# Tools for the sstriker/wip integration branch

`sstriker/wip` is a generated branch that merges all unmerged work in
progress on top of upstream `main`; its `WIP.md` lists what it contains.
This branch (`sstriker/wip-tools`) holds what is needed to rebuild it, so
that wip's own tree only contains the merged code and `WIP.md`.

| File | Purpose |
|------|---------|
| `tools/rebuild-wip.sh` | Rebuilds wip from scratch, optionally pushes it. |
| `tools/merge-components.sh` | Merges the components of `components.txt` into the current branch, one merge commit each. |
| `tools/components.txt` | The components, in merge order. |
| `tools/regenerate.sh` | Regenerates generated code (wraps bb-storage's reformat tool; see the script for why). |
| `tools/rr-cache/` | The recorded conflict resolutions (a copy of `.git/rr-cache`). |
| `tools/fixups/<name>.patch` | Optional semantic fixes, amended into the merge commit of `<name>` (for breakage that is not a textual conflict). |
| `tools/post/*.patch` | Commits applied after the last merge (`git am`), e.g. restoring the demo's second storage replica. |
| `tools/WIP.md.in` | The manifest; `@BASE@` and `@DATE@` are filled in. |
| `tools/UPSTREAMING.md` | The upstreaming plan, copied unchanged to the root of wip. |
| `tools/*-message.txt` | Messages of the generated commits. |

## Rebuilding

From a clean clone of github.com/sstriker/bonanza, with Bazel set up:

```sh
git fetch origin sstriker/wip-tools
git worktree add ../wip-tools FETCH_HEAD     # keeps the tools outside the tree being rebuilt
CLAUDE_SESSION_URL=... ../wip-tools/tools/rebuild-wip.sh          # build locally
CLAUDE_SESSION_URL=... ../wip-tools/tools/rebuild-wip.sh --push   # and force-push with lease
```

The script:

1. installs `tools/rr-cache` into `.git/rr-cache` and enables `git rerere`;
2. checks out `wip` at the current upstream `main`;
3. runs `merge-components.sh`, which fetches each component, warns if its
   head differs from the expected sha (`STRICT=1` makes that fatal), and
   merges it with `git merge --no-ff`;
4. applies `tools/post/*.patch`;
5. runs `tools/regenerate.sh` and commits the result as "Regenerate code
   after merging" (`SKIP_REFORMAT=1` skips this). `regenerate.sh` runs
   bb-storage's reformat tool, then restores the BUILD files of proto
   directories (the tool deletes them, losing their
   `# gazelle:go_proto_compilers` directives) and regenerates all
   `*.pb.go`, including those of `.pr` files. If your environment needs
   local edits for Bazel to work (e.g. to MODULE.bazel), put them in a
   patch and pass `LOCAL_PATCH=<file>`: it is applied only while
   regenerating, and never committed;
6. writes `WIP.md`, copies `tools/UPSTREAMING.md` to `UPSTREAMING.md`,
   and commits both;
7. with `--push`, force-pushes to `sstriker/wip` using
   `--force-with-lease` against the sha currently on the remote.

`CLAUDE_SESSION_URL`, if set, is used as the `Claude-Session:` trailer
of the generated commits; otherwise that trailer is left out.

## Conflicts

rerere only records the resolution of conflicting hunks. Edits that
are needed to make components work together but are not inside a
conflict (an import a component removed while another one still uses
it, a deleted file, a changed function signature) go in
`tools/fixups/<component>.patch`, created with `git diff` right after
that component's merge; they are applied and amended into its merge
commit.

Resolutions recorded by rerere are replayed automatically, also when the
conflicting component is merged with `tip:`/`pick:` mode. Generated
`*.pb.go` files are never merged by hand: the incoming side is taken and
the reformat step regenerates them.

If a component changed so that rerere can't resolve a conflict, the
script stops. Resolve the files, then:

- for a normal merge: `git add` them and `git commit --no-edit`;
- for `tip:`/`pick:` mode: `git add` them and run the `commit-tree`
  command the script printed;

and continue with `START=<next component> tools/merge-components.sh
tools/components.txt`, followed by the remaining steps of
`rebuild-wip.sh` (or simply rerun `rebuild-wip.sh`, which now replays
the new resolution). Afterwards copy `.git/rr-cache` back into
`tools/rr-cache` on this branch, add a line about the resolution to
`WIP.md.in`, and push this branch.

## components.txt

One component per line:

```
name|remote|ref|expected-sha-prefix-or-head|label[|mode]
```

- `remote`: `origin` (the fork) or `upstream` (bonanzabuild/bonanza).
- `ref`: a branch name, or a full ref such as `refs/pull/78/head`.
- expected sha: the head that `WIP.md` describes; `head` accepts any.
  When a component moves, update the sha here and the row in
  `WIP.md.in`.
- `mode`:
  - `merge` (default): `git merge --no-ff`.
  - `tip:N`: a merge commit with the component as second parent, whose
    tree is the current branch plus only the component's last N commits.
    Used when the older commits are stale copies of components merged
    earlier (e.g. `tag-bloom-filter`, stacked on a pre-version of #77).
  - `pick:<sha> ...`: the same, with an explicit list of commits.

Merge commits are only allowed on wip, which is generated. Every PR
branch keeps a linear history.
