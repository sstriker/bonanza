#!/usr/bin/env python3
"""complete_graph.py <base graph (complete)> <recorded graph> <output>

Keys that were obtained through a graphlet cache hit are dumped without dependencies, and keys
nested in such graphlets are not dumped at all. Both are unchanged with respect to the previous
build, so take them from the (complete) graph of the previous build. Also sets the lookup column
from the isLookup annotations of the #47 stack's computer.json (the #92 recorder has none).
"""
import json, sys
LOOKUP = {k for k, v in json.load(open('/home/user/bench92/p47/pkg/model/analysis/computer.json'))['functions'].items() if v.get('isLookup')}
def read(p):
    g = {}
    for line in open(p):
        f = line.rstrip('\n').split(' ')
        g[f[0]] = f
    return g
def is_lookup(t):
    parts = t.split('.')
    return any(p in LOOKUP for p in parts)
base = read(sys.argv[1]) if sys.argv[1] != '-' else {}
rec = read(sys.argv[2])
out = {}; filled = mismatched = pulled = 0
stack = []
for k, f in rec.items():
    if f[5] == '' and f[3] == '0':
        b = base.get(k)
        if b is not None:
            if b[4] != f[4]: mismatched += 1
            f = f[:5] + [b[5]]; filled += 1
    out[k] = f; stack.append(k)
while stack:
    k = stack.pop()
    for d in filter(None, out[k][5].split(',')):
        if d not in out:
            if d in base:
                out[d] = base[d]; pulled += 1; stack.append(d)
nolook = 0
with open(sys.argv[3], 'w') as w:
    for k, f in out.items():
        f = list(f); f[2] = '1' if is_lookup(f[1]) else '0'
        nolook += f[2] == '1'
        w.write(' '.join(f) + '\n')
print(f"recorded={len(rec)} filled_deps={filled} fingerprint_mismatch={mismatched} pulled_from_base={pulled} total={len(out)} lookup_keys={nolook} nodeps_nonoverride={sum(1 for f in out.values() if f[5]=='' and f[3]=='0')}")
