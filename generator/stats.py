#!/usr/bin/env python3
"""Shape statistics of a graph in glib format (numpy; fine at 10^7 keys). Same quantities as refgraphs/graphstats.py
(per-type counts, degree percentiles, longest chain, one-parent share, value sizes) plus the layering summary.

usage: stats.py <graph.npz> [--json out.json]
"""
import sys, os, json, numpy as np
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import glib

LAYERS = [  # (layer, predicate on type name), first match wins
    ('top', lambda t: t in ('BuildResult', 'TargetCompletion')),
    ('module/repo', lambda t: t.startswith(('Module', 'Repo', 'Registered', 'Compatible', 'Resolved', 'Http', 'Archive',
                                            'CanonicalRepoName', 'UsedModuleExtension', 'FinalBuildList', 'RootModule')) or t in ('ActionResult', 'RawActionResult', 'Override')),
    ('source', lambda t: t in ('SourceTree', 'FilesInPackage', 'Glob', 'PackagesAtAndBelow')),
    ('package/loading', lambda t: t in ('Package', 'PackageTargets', 'CompiledBzlFile', 'CompiledBzlFileGlobal', 'Target', 'QueryExpansion')),
    ('target/analysis', lambda t: t in ('ConfiguredTarget', 'VisibleTarget', 'TargetProviders', 'TargetProvider', 'TargetIncomingEdgeTransition',
                                        'ConfiguredRule', 'ConfiguredRuleUsage', 'Select', 'ConfiguredAspect', 'AspectChain', 'UserDefinedTransition',
                                        'ExecTransition', 'RuleUsageIncomingEdgeTransition', 'LabelAttrAspects', 'TargetOutput')),
    ('action/execution', lambda t: t.startswith('TargetAction') or t in ('SuccessfulActionResult', 'FileRoot', 'FilesRoot')),
    ('other', lambda t: True)]

def pct(a, qs=(50, 90, 99, 100)):
    if len(a) == 0: return {str(q): 0 for q in qs}
    a = np.sort(a); n = len(a)
    return {str(q): int(a[min(n - 1, int(n * q / 100))]) if q < 100 else int(a[-1]) for q in qs}

def stats(g):
    n = glib.n_of(g); V = g['vocab']; typ = g['typ']; ip, ind = g['indptr'], g['indices']
    outdeg = np.diff(ip); indeg = np.bincount(ind, minlength=n)
    try:
        h, _ = glib.topo_heights(g); back = 0
    except AssertionError:
        root = int(np.nonzero(indeg == 0)[0][0]); b = glib.back_edges(g, root); back = int(b.sum())
        h, _ = glib.topo_heights(glib.drop_edges(g, b))
    tc = np.bincount(typ, minlength=len(V))
    o = dict(keys=n, edges=int(len(ind)), back_edges=back, roots=int((indeg == 0).sum()), depth=int(h.max()),
             one_parent_share=float((indeg == 1).mean()), outdeg_mean=float(outdeg.mean()),
             outdeg=pct(outdeg), indeg=pct(indeg), size=pct(g['size']), value_bytes=int(g['size'].astype(np.int64).sum()),
             types={V[i]: int(tc[i]) for i in np.argsort(-tc) if tc[i]})
    lay = {}
    for i, t in enumerate(V):
        if not tc[i]: continue
        L = next(nm for nm, f in LAYERS if f(t)); lay[L] = lay.get(L, 0) + int(tc[i])
    o['layers'] = lay
    T = {t: i for i, t in enumerate(V)}
    ct = tc[T['ConfiguredTarget']] if 'ConfiguredTarget' in T else 0
    if ct:
        o['keys_per_ct'] = n / ct
        o['actions_per_ct'] = float(tc[T.get('TargetAction', 0)] / ct) if 'TargetAction' in T else 0.0
        o['sourcetree_per_ct'] = float(tc[T['SourceTree']] / ct) if 'SourceTree' in T else 0.0
    # per-type size and degree summaries for the larger types
    pt = {}
    for i in np.argsort(-tc)[:25]:
        if tc[i] < 50: continue
        m = typ == i
        pt[V[i]] = dict(count=int(tc[i]), size=pct(g['size'][m], (50, 90)), outdeg=pct(outdeg[m], (50, 90, 100)), indeg=pct(indeg[m], (50, 90, 100)),
                        one_parent=float((indeg[m] == 1).mean()))
    o['per_type'] = pt
    return o

if __name__ == '__main__':
    g = glib.load(sys.argv[1]); o = stats(g)
    if '--json' in sys.argv: json.dump(o, open(sys.argv[sys.argv.index('--json') + 1], 'w'), indent=1)
    print(json.dumps({k: v for k, v in o.items() if k not in ('per_type', 'types')}, indent=None))
