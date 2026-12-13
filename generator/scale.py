#!/usr/bin/env python3
"""Scaling runs: generate at a series of sizes, then shape statistics and F6 lookups per edit class (Go model).

usage: scale.py <series name> --lib bbs[:w] [...] --scales 1,2,5,... [--mix 0] [--R 5] [--keep 1000000,10000000]
  -> out/scale_<series>.json (one row per size), graphs kept as out/graphs/<series>_<keys>.npz for the sizes in --keep
"""
import sys, os, json, time, argparse, resource, subprocess, numpy as np
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import glib, gen, edits, stats
from validate import f6
G = os.path.dirname(os.path.abspath(__file__)) + '/'; W = G + 'work/scale/'; O = G + 'out/'
os.makedirs(W, exist_ok=True); os.makedirs(O + 'graphs', exist_ok=True)
CLASSES = (('source', 'R'), ('BUILD', 'R'), ('bzl', 3), ('bzl_macro', 3), ('MODULE', 3), ('unread', 1))

def rss_mb(): return resource.getrusage(resource.RUSAGE_SELF).ru_maxrss / 1024

def one(libs, ws, s, mix, R, seed, keep, series, local, rewire):
    t0 = time.time()
    gg = gen.generate(libs, ws, scale=s, mix=mix, seed=seed, local=local, rewire=rewire, log=lambda *a: None)
    tgen = time.time() - t0
    n = glib.n_of(gg); row = dict(series=series, strata=gg['strata'], keys=n, mix=mix, seed=seed, gen_seconds=round(tgen, 1))
    t = time.time(); row['stats'] = stats.stats(gg); row['stats_seconds'] = round(time.time() - t, 1)
    binp = W + '%s_%d.bin.gz' % (series, n); t = time.time(); glib.write_bin(gg, binp); row['bin_seconds'] = round(time.time() - t, 1)
    row['bin_bytes'] = os.path.getsize(binp)
    if any(abs(n - k) / k < 0.2 for k in keep):
        p = O + 'graphs/%s_%d.npz' % (series, n); glib.save(gg, p); row['kept'] = p; row['npz_bytes'] = os.path.getsize(p)
    t = time.time(); em = edits.EditModel(gg, gg['main_root']); row['edit_init_seconds'] = round(time.time() - t, 1)
    scen = []; sizes = {}
    for cls, rr in CLASSES:
        for r in range(R if rr == 'R' else rr):
            ch, info = em.edit(cls, seed=2000 + r); f = W + '%s_%s_%d.ch' % (series, cls, r)
            glib.write_changed(ch, f); scen.append(('%s/%d' % (cls, r), f)); sizes['%s/%d' % (cls, r)] = int(ch.sum())
    del em, gg; import gc; gc.collect()       # free the graph before the Go model runs (10^7 keys: several GB)
    t = time.time()
    res, sec = f6(binp, scen, build_base=W + '%s_source_0.ch' % series)
    row['f6_seconds'] = round(sec, 1); row['children_peak_rss_mb'] = round(resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss / 1024)
    for f in os.listdir(W):
        if f.startswith(series + '_') and f.endswith('.ch'): os.remove(W + f)
    os.remove(binp)
    out = {'noop': res.pop('NO-OP / unread file changed (no whole-build entry)')}
    by = {}
    for k, v in res.items():
        if k.startswith('BUILD EDIT synthetic'): by.setdefault('sim_build', []).append(dict(v, name=k)); continue
        c = k.split('/')[0]; by.setdefault(c, []).append(dict(v, changed=sizes[k]))
    for c, L in by.items():
        out[c] = dict(draws=L, **{'%s median' % x: float(np.median([d[x] for d in L])) for x in ('today', 'stage 4', 'stage 5')},
                      **{'%s mean' % x: float(np.mean([d[x] for d in L])) for x in ('today', 'stage 4', 'stage 5')})
    row['f6'] = out; row['py_peak_rss_mb'] = round(rss_mb()); row['seconds'] = round(time.time() - t0, 1)
    return row

if __name__ == '__main__':
    ap = argparse.ArgumentParser(); ap.add_argument('series'); ap.add_argument('--lib', action='append', required=True)
    ap.add_argument('--scales', default=''); ap.add_argument('--mix', type=float, default=0.0); ap.add_argument('--R', type=int, default=5)
    ap.add_argument('--seed', type=int, default=1); ap.add_argument('--keep', default=''); ap.add_argument('--local', type=float, default=200.0)
    ap.add_argument('--rewire', default='dirs'); ap.add_argument('--keys', default='', help='comma-separated key targets instead of --scales (several templates: strata in proportion to the weights)')
    a = ap.parse_args()
    libs = []; ws = []
    for x in a.lib:
        nm, _, w = x.partition(':'); libs.append(gen.load_lib(nm)); ws.append(float(w or 1))
    keep = [float(k) for k in a.keep.split(',') if k]
    outp = O + 'scale_%s.json' % a.series
    rows = json.load(open(outp)) if os.path.exists(outp) else []
    todo = [([int(x) for x in sc.split('+')] if '+' in sc else int(sc)) for sc in a.scales.split(',') if sc]
    for k in [float(x) for x in a.keys.split(',') if x]:
        w = np.array(ws) / sum(ws); nproj = np.array([lib['proj'].sum() for lib in libs]); nsh = sum(int(lib['shared'].sum()) for lib in libs) + 1
        todo.append([max(1, int(round((k - nsh) * w[i] / nproj[i]))) for i in range(len(libs))])
    for s in todo:
        row = one(libs, ws, s, a.mix, a.R, a.seed, keep, a.series, a.local, a.rewire)
        rows = [r for r in rows if r['keys'] != row['keys'] or r['mix'] != row['mix']] + [row]
        json.dump(rows, open(outp, 'w'), indent=1, default=float)
        f = row['f6']
        print('%s keys=%d edges=%d depth=%d noop=%d src=%d BUILD=%d bzl=%d MODULE=%d unread=%d today(noop)=%d  gen %.0fs f6 %.0fs rss %dMB go %dMB' % (
            a.series, row['keys'], row['stats']['edges'], row['stats']['depth'], f['noop']['stage 5'], f['source']['stage 5 median'], f['BUILD']['stage 5 median'],
            f['bzl']['stage 5 median'], f['MODULE']['stage 5 median'], f['unread']['stage 5 median'], f['noop']['today'], row['gen_seconds'], row['f6_seconds'], row['py_peak_rss_mb'], row['children_peak_rss_mb']), flush=True)
