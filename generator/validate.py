#!/usr/bin/env python3
"""Validation at corpus size: for each project, generate a graph from the project's own template at s = 1 (two
generator seeds), and compare it with the real graph on the shape statistics and on F6 lookups (Go port of
sim_final.py: today's #92 layout, stage 4, stage 5) for no-op, source edits (edit model, R draws), sim_final's
synthetic BUILD scenarios, and on the two recorded Go graphs the BUILD, .bzl, MODULE and unread edit classes.

usage: validate.py [project ...] [--R 10] [--seeds 1,2]   -> out/validate_<project>.json, out/validate_summary.md
"""
import sys, os, json, subprocess, re, time, argparse, numpy as np
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import glib, gen, edits, stats, corpus
G = os.path.dirname(os.path.abspath(__file__)) + '/'; W = G + 'work/val/'; O = G + 'out/'
os.makedirs(W, exist_ok=True); os.makedirs(O, exist_ok=True)
RX = re.compile(r'^(today|stage 4|stage 5)\S*.*? resolves=\s*(\d+)')
GO_CLASSES = ('BUILD', 'bzl', 'bzl_macro', 'MODULE', 'unread')
TOL = dict(f6=0.10, f6_build=0.15, edges=0.02, one_parent=0.02, depth=0.15, outdeg_mean=0.03, p99=0.25)

def f6(binp, scen, build_base=None, only='today,stage 4,stage 5'):
    args = [G + 'f6', '-noop', '-only', only] + sum([['-scen', '%s=%s' % (k, v)] for k, v in scen], [])
    if build_base: args += ['-build', build_base]
    t = time.time(); out = subprocess.run(args + [binp], capture_output=True, text=True, check=True).stdout
    res = {}; cur = None
    for l in out.split('\n'):
        if l.startswith('--- '): cur = l[4:]; res[cur] = {}
        m = RX.match(l)
        if m and cur is not None: res[cur][m.group(1)] = int(m.group(2))
        if l.startswith('      visited:') and cur is not None: res[cur]['visited'] = l.strip()[9:300]
    return res, time.time() - t

def run_edits(g, binp, tag, R, go, main_roots=None):
    em = edits.EditModel(g, main_roots)
    scen = []; sizes = {}
    plan = [('source', r) for r in range(3 * R)]   # source edits: 3R draws (Java/C++ cascades are heavy-tailed)
    if go: plan += [(c, r) for c in GO_CLASSES for r in range(R if c == 'BUILD' else max(3, R // 2) if c != 'unread' else 1)]
    for cls, r in plan:
        ch, info = em.edit(cls, seed=1000 + r)
        f = W + '%s_%s_%d.ch' % (tag, cls, r); glib.write_changed(ch, f); scen.append(('%s/%d' % (cls, r), f)); sizes['%s/%d' % (cls, r)] = int(ch.sum())
    res, sec = f6(binp, scen, build_base=W + '%s_source_0.ch' % tag)
    for f in os.listdir(W):
        if f.startswith(tag + '_') and f.endswith('.ch'): os.remove(W + f)
    out = {'noop': res.pop('NO-OP / unread file changed (no whole-build entry)'), 'seconds': round(sec, 1)}
    by = {}
    for k, v in res.items():
        if k.startswith('BUILD EDIT synthetic'):
            by.setdefault('sim_build', []).append(dict(v, name=k)); continue
        cls = k.split('/')[0]; by.setdefault(cls, []).append(dict(v, changed=sizes[k]))
    for cls, L in by.items():
        out[cls] = dict(draws=L, **{'%s median' % s: float(np.median([x[s] for x in L])) for s in ('today', 'stage 4', 'stage 5')},
                        **{'%s mean' % s: float(np.mean([x[s] for x in L])) for s in ('today', 'stage 4', 'stage 5')})
    return out

def rel(a, b): return (a - b) / b if b else float('inf')

def compare(real, gens):
    """Pass/fail per criterion; gens: list of generated results (one per generator seed). Each must pass."""
    rows = []
    def chk(name, f, tol, absolute=False):
        rv = f(real); gv = [f(x) for x in gens]
        d = [abs(x - rv) if absolute else abs(rel(x, rv)) for x in gv]
        rows.append(dict(criterion=name, real=rv, generated=gv, worst=max(d), tol=tol, ok=bool(max(d) <= tol)))
    S = lambda x: x['stats']
    chk('keys', lambda x: S(x)['keys'], 0.0)
    chk('edges', lambda x: S(x)['edges'], TOL['edges'])
    chk('mean out-degree', lambda x: S(x)['outdeg_mean'], TOL['outdeg_mean'])
    chk('one-parent share', lambda x: S(x)['one_parent_share'], TOL['one_parent'], True)
    chk('depth (longest chain)', lambda x: S(x)['depth'], TOL['depth'])
    for q in ('50', '90'):
        chk('out-degree p' + q, lambda x, q=q: S(x)['outdeg'][q], 1, True)
        chk('in-degree p' + q, lambda x, q=q: S(x)['indeg'][q], 1, True)
    chk('out-degree p99', lambda x: S(x)['outdeg']['99'], TOL['p99'])
    chk('in-degree p99', lambda x: S(x)['indeg']['99'], TOL['p99'])
    chk('value bytes', lambda x: S(x)['value_bytes'], 0.0)
    M = lambda x: x['f6']
    chk('F6 no-op stage 5', lambda x: M(x)['noop']['stage 5'], TOL['f6'])
    chk('F6 no-op today', lambda x: M(x)['noop']['today'], TOL['f6'])
    chk('F6 source edit stage 5 (median)', lambda x: M(x)['source']['stage 5 median'], TOL['f6'])
    chk('F6 source edit today (median)', lambda x: M(x)['source']['today median'], TOL['f6'])
    chk('F6 source edit stage 4 (median)', lambda x: M(x)['source']['stage 4 median'], TOL['f6'])
    if 'BUILD' in real['f6']:
        chk('F6 BUILD edit stage 5 (median)', lambda x: M(x)['BUILD']['stage 5 median'], TOL['f6_build'])
        chk('F6 BUILD edit stage 5 (mean)', lambda x: M(x)['BUILD']['stage 5 mean'], TOL['f6_build'])
        for c in ('bzl', 'bzl_macro', 'MODULE', 'unread'):
            chk('F6 %s edit stage 5 (median)' % c, lambda x, c=c: M(x)[c]['stage 5 median'], TOL['f6_build'])
    return rows

def project(name, R, seeds, local=200.0, tag='', rewire='dirs'):
    t0 = time.time()
    real = corpus.prepare(name)
    go = name in ('bbs', 'bon')
    # The model reference is the real graph without the few cycle-closing edges of translated graphs (DFS from the
    # root): sim.py processes a two-key cycle out of order and then under-counts today's #92 lookups by up to 20%.
    # The numbers on the graph as translated are kept as 'real_cyclic'.
    n0 = glib.n_of(real); root0 = int(np.nonzero(np.bincount(real['indices'], minlength=n0) == 0)[0][0])
    back = glib.back_edges(real, root0)
    rcyc = None
    if back.any():
        rb0 = W + name + '.cyclic.bin.gz'; glib.write_bin(real, rb0, rank=real['rank'])
        rcyc, _ = f6(rb0, [], only='today,stage 4,stage 5'); os.remove(rb0)
        real = glib.drop_edges(real, back)
    rb = W + name + '.real.bin.gz'
    glib.write_bin(real, rb, rank=real['rank'])
    lib = gen.load_lib(name)
    res = {'name': name, 'local': local, 'rewire': rewire, 'desc': real['desc'], 'kind': real['kind'], 'lang': real['lang'], 'tiers': lib['stats_tiers'],
           'real': {'stats': stats.stats(real), 'f6': run_edits(real, rb, name + 'R', R, go)},
           'real_cyclic_noop': rcyc and rcyc.get('NO-OP / unread file changed (no whole-build entry)'), 'back_edges_dropped': int(back.sum())}
    print(name, 'real done %.0fs' % (time.time() - t0), flush=True)
    res['gen'] = []
    for sd in seeds:
        gg = gen.generate([lib], [1], scale=1, seed=sd, local=local, rewire=rewire, log=lambda *a: None)
        gb = W + '%s.g%d.bin.gz' % (name, sd); glib.write_bin(gg, gb)
        res['gen'].append({'seed': sd, 'duplicate_edges_dropped': gg['duplicate_edges_dropped'], 'edges_redrawn': gg['edges_redrawn'], 'stats': stats.stats(gg),
                           'f6': run_edits(gg, gb, '%sG%d' % (name, sd), R, go, gg['main_root'])})
        os.remove(gb)
        print(name, 'gen seed %d done %.0fs' % (sd, time.time() - t0), flush=True)
    res['compare'] = compare(res['real'], res['gen'])
    res['pass'] = all(r['ok'] for r in res['compare'])
    res['seconds'] = round(time.time() - t0)
    json.dump(res, open(O + 'validate_%s%s.json' % (name, tag), 'w'), indent=1, default=float)
    return res

if __name__ == '__main__':
    ap = argparse.ArgumentParser(); ap.add_argument('names', nargs='*'); ap.add_argument('--R', type=int, default=10); ap.add_argument('--seeds', default='1,2'); ap.add_argument('--local', type=float, default=200.0); ap.add_argument('--tag', default=''); ap.add_argument('--rewire', default='dirs')
    a = ap.parse_args()
    names = a.names or list(corpus.CORPUS)
    for nm in names:
        r = project(nm, a.R, [int(x) for x in a.seeds.split(',')], None if a.local < 0 else a.local, a.tag, a.rewire)
        bad = [c['criterion'] for c in r['compare'] if not c['ok']]
        print('%s: %s %s' % (nm, 'PASS' if r['pass'] else 'FAIL', bad), flush=True)
