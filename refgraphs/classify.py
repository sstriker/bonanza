#!/usr/bin/env python3
"""classify.py <git dir> [n]   classify the last n first-parent commits per reference-graphs.md §7 step 2."""
import subprocess, sys, re, collections, os
def kind(f):
    b = os.path.basename(f)
    if b in ('MODULE.bazel', 'MODULE.bazel.lock', 'WORKSPACE', 'WORKSPACE.bazel', 'go.mod', 'go.sum', 'Cargo.lock', 'Cargo.toml', 'pnpm-lock.yaml', 'package.json', 'maven_install.json', '.bazelversion', '.bazelrc', 'requirements.txt', 'requirements_lock.txt', 'Cargo.Bazel.json.lock', 'Cargo.Bazel.toml.lock') or b.endswith('_lock.json') or b.endswith('.lock'): return 'dep'
    if b in ('BUILD', 'BUILD.bazel') or b.endswith('.BUILD') or b.endswith('.BUILD.bazel'): return 'BUILD'
    if b.endswith('.bzl'): return 'bzl'
    if re.search(r'\.(md|txt|rst|yml|yaml|json)$', b) or f.startswith('.github/') or f.startswith('docs/') or f.startswith('site/'): return 'doc/ci'
    return 'src'
if __name__ == '__main__':
    d = sys.argv[1]; n = sys.argv[2] if len(sys.argv) > 2 else '200'
    out = subprocess.run(['git', '-C', d, 'log', '--first-parent', '-n', n, '--format=@%h %ad %s', '--date=short', '--name-only'], capture_output=True, text=True).stdout
    commits = []; cur = None
    for l in out.split('\n'):
        if l.startswith('@'): cur = [l[1:], []]; commits.append(cur)
        elif l.strip(): cur[1].append(l.strip())
    cls = collections.Counter(); files = []; dirs = []
    rows = []
    for h, fs in commits:
        ks = collections.Counter(kind(f) for f in fs)
        c = 'dep' if ks['dep'] else 'bzl' if ks['bzl'] else 'BUILD' if ks['BUILD'] else 'src' if ks['src'] else 'doc/ci only' if fs else 'empty'
        cls[c] += 1; files.append(len(fs)); dirs.append(len({os.path.dirname(f) for f in fs}))
        rows.append((c, h, dict(ks), len(fs)))
    files.sort(); dirs.sort()
    q = lambda v, p: v[min(len(v) - 1, int(len(v) * p))] if v else 0
    print(f"commits={len(commits)} class (dep > bzl > BUILD > src > doc/ci): {dict(cls.most_common())}")
    print(f"files per commit p50/p90/max={q(files,.5)}/{q(files,.9)}/{files[-1] if files else 0}  directories per commit p50/p90/max={q(dirs,.5)}/{q(dirs,.9)}/{dirs[-1] if dirs else 0}")
    if '--list' in sys.argv:
        for c, h, ks, nf in rows: print(f"{c:12s} {nf:4d} {ks} {h[:110]}")
