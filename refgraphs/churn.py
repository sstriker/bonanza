#!/usr/bin/env python3
"""churn.py <project> <an dir> <git dir> <out.jsonl.gz>
Per-step changed-key sets of a recording walk (step1/analyze.py output: <an>/<step>.full.txt.gz in step order).
One JSON line per step after the first:
  project, step, commits: [{hash, date, subject, class, files}] (the first-parent commits between the previous step
  and this one; empty for synthetic or reverse-applied edits, see note), note,
  keys: [[key, type, status, repo]]   status: c = value changed, n = new key, r = key removed
Recorded Bonanza keys are hashes, so the repository is not readable from the key. "repo" is an opaque id: the
key of the root SourceTree of the repository the key belongs to, found by following one dependency per type
(SourceTree>SourceTree, Package>SourceTree, Target>Package, ConfiguredTarget>Target, TargetAction>ConfiguredTarget,
...), or else of a parent key. Empty when that walk finds nothing (module resolution, toolchains, action results keyed by content).
"main": true marks the repository whose module root changed (the workspace).
"""
import sys, os, gzip, json, glob, subprocess, re
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__))); from classify import kind
proj, an, gitd, outp = sys.argv[1:5]
PREF = ['TargetAction', 'TargetActionResult', 'TargetActionInputRoot', 'ConfiguredTarget', 'TargetOutput', 'Target', 'Package', 'SourceTree']
def load(p):
    g = {}
    for line in gzip.open(p, 'rt'):
        f = line.rstrip('\n').split(' ')
        g[f[0]] = (f[1].replace('bonanza.model.analysis.', '').replace('.Key', ''), f[4], [d for d in (f[5].split(',') if len(f) > 5 else []) if d and d != f[0]])
    return g
def repo_of(g):
    memo = {}
    def r(k):
        path = []
        while True:
            if k in memo: res = memo[k]; break
            v = g.get(k)
            if v is None: res = ''; break
            path.append(k)
            nxt = None
            if v[0] == 'SourceTree':
                nxt = next((d for d in v[2] if d in g and g[d][0] == 'SourceTree'), None)
                if nxt is None: res = k; break
            else:
                for t in PREF:
                    nxt = next((d for d in v[2] if d in g and g[d][0] == t), None)
                    if nxt: break
                if nxt is None: res = ''; break
            if nxt in path: res = ''; break
            k = nxt
        for x in path: memo[x] = res
        return res
    par = {}
    for k, v in g.items():
        for d in v[2]: par.setdefault(d, k)
    def r2(k):   # keys without a usable dependency (action results keyed by content, file sets): ask a parent, up to 4 levels
        x = r(k); n = 0
        while not x and n < 4 and k in par: k = par[k]; x = r(k); n += 1
        return x
    return r2
def commits(a, b):
    if not a or not b: return []
    out = subprocess.run(['git', '-C', gitd, 'log', '--first-parent', '--reverse', '--format=@%H %ad %s', '--date=iso-strict', '--name-only', f'{a}..{b}'], capture_output=True, text=True).stdout
    res = []; cur = None
    for l in out.split('\n'):
        if l.startswith('@'):
            h, d, s = l[1:].split(' ', 2); cur = {'hash': h, 'date': d, 'subject': s, 'files': []}; res.append(cur)
        elif l.strip(): cur['files'].append(l.strip())
    for c in res:
        ks = {kind(f) for f in c['files']}
        c['class'] = 'dep' if 'dep' in ks else 'bzl' if 'bzl' in ks else 'BUILD' if 'BUILD' in ks else 'src' if 'src' in ks else 'doc/ci'
    return res
def step_commit(s):
    m = re.search(r'_([0-9a-f]{7,8})$', s)
    return m.group(1) if m and 'rev' not in s else None
steps = sorted(os.path.basename(p)[:-12] for p in glob.glob(an + '/*.full.txt.gz'))
prev = None; pg = None; lastc = None
with gzip.open(outp, 'wt') as w:
    for s in steps:
        g = load(f'{an}/{s}.full.txt.gz'); c = step_commit(s)
        if pg is not None:
            rg, rp = repo_of(g), repo_of(pg)
            keys = [[k, v[0], 'c' if k in pg else 'n', rg(k)] for k, v in g.items() if k not in pg or pg[k][1] != v[1]]
            keys += [[k, v[0], 'r', rp(k)] for k, v in pg.items() if k not in g]
            main = sorted({x[3] for x in keys if x[1] == 'SourceTree' and x[3] == x[0]})
            cs = commits(lastc or c + '^', c) if c else []
            note = '' if cs else ('synthetic edit' if 'synth' in s else 'real diff applied in reverse on the last commit of the walk' if 'rev' in s else '')
            w.write(json.dumps({'project': proj, 'step': s, 'previous_step': prev, 'commits': cs, 'note': note, 'keys_total': len(g), 'main_repo_ids': main, 'keys': keys}) + '\n')
            print(s, len(cs), 'commits', len(keys), 'keys', 'no repo:', sum(1 for x in keys if not x[3]))
        if c: lastc = c
        prev = s; pg = g
