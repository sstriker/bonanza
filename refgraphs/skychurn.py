#!/usr/bin/env python3
"""skychurn.py <project> <corpus out dir> <git dir> <out.jsonl.gz> [--summary out.json]
Per-commit changed-node sets at the Skyframe level, from consecutive dumps of the patched Bazel (corpus.sh or
corpus_full.sh output: <out>/steps.txt and <out>/<step>.sky.pkl.gz). Needs no Bonanza recording.

One JSON line per step after the first:
  project, step, commit {hash, date, subject, class, files}, nodes_total,
  keys: [[name, function, status, repo]]
status: c  value digest (sha=) differs: content changed. Exact for FILE, FILE_STATE, ACTION_EXECUTION, REPOSITORY_DIRECTORY
           and the other classes with a real digest (refgraph-gate.md §5)
        v  digest equal (or absent) but Skyframe's change version moved: recomputed, and Skyframe could not tell it was
           equal (no equals(): PACKAGE, BZL_LOAD, CONFIGURED_TARGET, ...). An upper bound on "changed"
        n  new node, r  removed node
repo: canonical repository name ('' = main repository).
"""
import sys, os, gzip, pickle, json, re, subprocess, collections
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__))); from classify import kind
proj, O, gitd, outp = sys.argv[1:5]
RE_REPO = [re.compile(r'@@([^/@]*)//'), re.compile(r'/external/([^/\]]+)')]
def repo(name):
    for r in RE_REPO:
        m = r.search(name)
        if m: return m.group(1)
    return ''
steps = []
for l in open(O + '/steps.txt'):
    s, c, d = l.split()
    if os.path.exists(f'{O}/{s}.sky.pkl.gz') and (not steps or steps[-1][0] != s): steps.append((s, c, d))
git = lambda *a: subprocess.run(['git', '-C', gitd] + list(a), capture_output=True, text=True).stdout
def load(s):
    sky = pickle.load(gzip.open(f'{O}/{s}.sky.pkl.gz'))
    v = sky.get('val', {})
    return {n: (sky['fn'][i], v.get(i, {}).get('sha') or v.get(i, {}).get('hash'), v.get(i, {}).get('changed')) for i, n in enumerate(sky['names'])}
summ = []; prev = None
with gzip.open(outp, 'wt') as w:
    for i, (s, c, d) in enumerate(steps):
        g = load(s)
        if prev is not None:
            files = [f for f in git('diff', '--name-only', steps[i - 1][1], c).split('\n') if f]
            ks = collections.Counter(kind(f) for f in files)
            cls = 'dep' if ks['dep'] else 'bzl' if ks['bzl'] else 'BUILD' if ks['BUILD'] else 'src' if ks['src'] else 'doc/ci'
            keys = []
            for n, (f, h, ver) in g.items():
                p = prev.get(n)
                st = 'n' if p is None else 'c' if (h and p[1] and h != p[1]) else 'v' if ver != p[2] else None
                if st: keys.append([n, f, st, repo(n)])
            keys += [[n, p[0], 'r', repo(n)] for n, p in prev.items() if n not in g]
            cnt = collections.Counter(k[2] for k in keys)
            row = {'project': proj, 'step': s, 'commit': {'hash': c, 'date': d, 'class': cls, 'files': files,
                   'subject': git('log', '-1', '--format=%s', c).strip()}, 'nodes_total': len(g), 'keys': keys}
            w.write(json.dumps(row) + '\n')
            sm = {'step': s, 'commit': c[:12], 'date': d, 'class': cls, 'files': len(files), 'nodes': len(g),
                  'changed': cnt['c'], 'recomputed_only': cnt['v'], 'new': cnt['n'], 'removed': cnt['r'],
                  'changed_by_fn': dict(collections.Counter(k[1] for k in keys if k[2] == 'c').most_common(10)),
                  'recomputed_by_fn': dict(collections.Counter(k[1] for k in keys if k[2] == 'v').most_common(6)),
                  'main_repo_share_changed': (sum(1 for k in keys if k[2] == 'c' and k[3] == '') / max(1, cnt['c']))}
            summ.append(sm); print(json.dumps(sm)[:400], flush=True)
        prev = g
if '--summary' in sys.argv: json.dump(summ, open(sys.argv[sys.argv.index('--summary') + 1], 'w'), indent=1)
