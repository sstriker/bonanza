#!/usr/bin/env python3
"""Growth law per edit class: least-squares fit lookups = a + b * actions over a scaling series (mix 0), the
power-law exponent between the smallest and largest size, and lookups per action. usage: growth.py <series> [...]"""
import sys, json, math, numpy as np
O = '/home/user/bench92/generator/out/'
K = [('no-op', 'noop', 'stage 5'), ('source', 'source', 'stage 5 median'), ('BUILD', 'BUILD', 'stage 5 median'), ('.bzl rule', 'bzl', 'stage 5 median'),
     ('.bzl macro', 'bzl_macro', 'stage 5 median'), ('MODULE', 'MODULE', 'stage 5 median'), ('unread', 'unread', 'stage 5 median'), ('no-op today', 'noop', 'today'), ('source today', 'source', 'today median')]
print('| series | class | sizes | fit a + b x actions: a | b (lookups per action) | max rel. residual | exponent vs keys | at smallest / largest |')
print('|---|---|---|---|---|---|---|---|')
for s in sys.argv[1:]:
    rows = sorted([r for r in json.load(open(O + 'scale_%s.json' % s)) if r['mix'] == 0], key=lambda r: r['keys'])
    A = np.array([r['stats']['types'].get('TargetAction', 0) for r in rows], float); N = np.array([r['keys'] for r in rows], float)
    for nm, c, f in K:
        y = np.array([r['f6'][c][f] for r in rows], float)
        b, a = np.polyfit(A, y, 1); res = np.max(np.abs((a + b * A) - y) / y)
        if len(y) > 3:   # also without the single-stratum point
            b2, a2 = np.polyfit(A[1:], y[1:], 1); res2 = np.max(np.abs((a2 + b2 * A[1:]) - y[1:]) / y[1:])
            nm2 = '%s (s>=2: a=%s, b=%.2f, resid %.1f%%)' % (nm, '{:,}'.format(int(a2)), b2, 100 * res2)
        else: nm2 = nm
        e = math.log(y[-1] / y[0]) / math.log(N[-1] / N[0])
        print('| %s | %s | %d | %s | %.2f | %.1f%% | %.2f | %s / %s |' % (s, nm2, len(rows), '{:,}'.format(int(a)), b, 100 * res, e, '{:,}'.format(int(y[0])), '{:,}'.format(int(y[-1]))))
