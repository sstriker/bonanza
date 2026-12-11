#!/usr/bin/env python3
"""Side-by-side comparison of two graphstats JSON files (recorded vs translated).
usage: compare.py recorded.json translated.json [translate-report.json]"""
import json, sys
a = json.load(open(sys.argv[1])); b = json.load(open(sys.argv[2]))
cl = json.load(open(sys.argv[3]))['classes'] if len(sys.argv) > 3 else {}
print(f"{'':34s} {'recorded':>10s} {'translated':>10s} {'ratio':>6s}")
for k in ('keys', 'edges', 'depth_max', 'one_parent_share', 'outdeg_mean', 'value_bytes_total', 'roots', 'lookup_flag'):
    print(f"{k:34s} {a[k]:10.4g} {b[k]:10.4g} {b[k]/a[k] if a[k] else 0:6.2f}")
for k in ('outdeg', 'indeg'):
    print(f"{k+' p50/p90/p99/max':34s} {str(list(a[k].values())):>24s} {str(list(b[k].values())):>24s}")
for k in ('outdeg_hist', 'indeg_hist'):
    print(k); print('   rec', a[k]); print('   tra', b[k])
print(f"\n{'type':38s} {'cls':3s} {'rec':>7s} {'tra':>7s} {'ratio':>6s} | {'out_e rec':>9s} {'tra':>8s} {'ratio':>5s} | {'in_e rec':>8s} {'tra':>8s} {'ratio':>5s} | 1par rec/tra | depth p50 rec/tra")
ta, tb = a['types'], b['types']
for t in sorted(set(ta) | set(tb), key=lambda t: -ta.get(t, {}).get('count', 0)):
    x, y = ta.get(t), tb.get(t); c = ''.join(sorted(cl.get(t, {})))
    z = dict(count=0, out_edges=0, in_edges=0, one_parent_share=0, depth={'50': 0})
    x = x or z; y = y or z
    r = lambda p, q: f"{q/p:.2f}" if p else '  -'
    print(f"{t:38s} {c:3s} {x['count']:7d} {y['count']:7d} {r(x['count'],y['count']):>6s} | {x['out_edges']:9d} {y['out_edges']:8d} {r(x['out_edges'],y['out_edges']):>5s} | {x['in_edges']:8d} {y['in_edges']:8d} {r(x['in_edges'],y['in_edges']):>5s} |  {x['one_parent_share']:.2f}/{y['one_parent_share']:.2f}   | {x['depth']['50']:4d}/{y['depth']['50']:4d}")
