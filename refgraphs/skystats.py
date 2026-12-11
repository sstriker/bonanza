#!/usr/bin/env python3
"""skystats.py <dump.sky.pkl.gz> [--json out.json] [--aquery aq.json.gz]
Shape statistics of a Bazel Skyframe graph as dumped (parse_dump.py output), before any translation:
nodes, edges, per-SkyFunction counts (= `dump --skyframe=count`) with out/in edges, one-parent share, depth
(longest dependency chain), in/out-degree distributions, and with --aquery the action/artifact counts.
"""
import sys, gzip, pickle, json, collections
sys.path.insert(0, __import__('os').path.dirname(__import__('os').path.abspath(__file__)))
from graphstats import pct, hist

def stats(sky):
    fn, deps = sky['fn'], sky['deps']; n = len(fn)
    indeg = [0] * n
    for d in deps:
        for x in d: indeg[x] += 1
    depth = [0] * n; seen = [0] * n
    for r in range(n):
        if seen[r]: continue
        seen[r] = 1; st = [(r, iter(deps[r]))]
        while st:
            k, it = st[-1]
            for d in it:
                if not seen[d]: seen[d] = 1; st.append((d, iter(deps[d]))); break
            else:
                depth[k] = 1 + max((depth[d] for d in deps[k]), default=0); st.pop()
    out = {'nodes': n, 'edges': sum(len(d) for d in deps), 'roots': sum(1 for x in indeg if x == 0),
           'leaves': sum(1 for d in deps if not d), 'one_parent_share': sum(1 for x in indeg if x == 1) / n,
           'depth_max': max(depth), 'outdeg_mean': sum(len(d) for d in deps) / n,
           'outdeg': pct([len(d) for d in deps]), 'indeg': pct(indeg),
           'outdeg_hist': hist([len(d) for d in deps]), 'indeg_hist': hist(indeg)}
    by = collections.defaultdict(list)
    for i in range(n): by[fn[i]].append(i)
    out['functions'] = {f: {'count': len(ix), 'out_edges': sum(len(deps[i]) for i in ix), 'in_edges': sum(indeg[i] for i in ix),
                            'one_parent_share': sum(1 for i in ix if indeg[i] == 1) / len(ix),
                            'outdeg': pct([len(deps[i]) for i in ix]), 'indeg': pct([indeg[i] for i in ix]),
                            'depth': pct([depth[i] for i in ix])}
                        for f, ix in sorted(by.items(), key=lambda x: -len(x[1]))}
    return out

def text(o):
    L = [f"nodes={o['nodes']} edges={o['edges']} roots={o['roots']} leaves={o['leaves']} one-parent={o['one_parent_share']:.3f} depth={o['depth_max']} mean out-degree={o['outdeg_mean']:.2f}",
         f"out-degree p50/p90/p99/max={list(o['outdeg'].values())} in-degree={list(o['indeg'].values())}",
         f"out-degree hist {o['outdeg_hist']}", f"in-degree  hist {o['indeg_hist']}"]
    if 'aquery' in o: L.append(f"aquery: {o['aquery']}")
    L.append(f"{'SkyFunction':36s} {'count':>7s} {'out_e':>8s} {'in_e':>8s} {'1par':>5s}  outdeg p50/p90/max  indeg p50/p90/max  depth p50/max")
    for f, p in o['functions'].items():
        L.append(f"{f:36s} {p['count']:7d} {p['out_edges']:8d} {p['in_edges']:8d} {p['one_parent_share']:5.2f}  {p['outdeg']['50']:4d}/{p['outdeg']['90']:5d}/{p['outdeg']['100']:6d}  {p['indeg']['50']:4d}/{p['indeg']['90']:5d}/{p['indeg']['100']:6d}  {p['depth']['50']:4d}/{p['depth']['100']:4d}")
    return '\n'.join(L)

if __name__ == '__main__':
    sky = pickle.load(gzip.open(sys.argv[1])); o = stats(sky)
    if '--aquery' in sys.argv:
        aq = json.load(gzip.open(sys.argv[sys.argv.index('--aquery') + 1]))
        o['aquery'] = {k: len(aq.get(k, [])) for k in ('actions', 'artifacts', 'depSetOfFiles', 'targets', 'pathFragments')}
        o['aquery']['mnemonics'] = dict(collections.Counter(a.get('mnemonic') for a in aq.get('actions', [])).most_common(12))
    if '--json' in sys.argv: json.dump(o, open(sys.argv[sys.argv.index('--json') + 1], 'w'), indent=1)
    print(text(o))
