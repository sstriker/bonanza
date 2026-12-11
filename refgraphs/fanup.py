#!/usr/bin/env python3
"""For every key of a 'leaf' type (default Package): how many ConfiguredTarget keys (and keys in total) lie above it.
This is what a BUILD or .bzl edit invalidates, and it does not depend on value sizes.
usage: fanup.py <graph.full.txt> [leaf type] [counted type]"""
import sys, collections
sys.path.insert(0, '/home/user/bench92/refgraphs'); import graphstats
g = graphstats.load(sys.argv[1]); leaf = sys.argv[2] if len(sys.argv) > 2 else 'Package'; cnt = sys.argv[3] if len(sys.argv) > 3 else 'ConfiguredTarget'
keys = list(g); idx = {k: i for i, k in enumerate(keys)}; n = len(keys); typ = [g[k][0] for k in keys]
deps = [[idx[d] for d in g[k][4]] for k in keys]
bit = {}; 
for i in range(n):
    if typ[i] == leaf: bit[i] = 1 << len(bit)
D = [0] * n; seen = [0] * n
for r in range(n):
    if seen[r]: continue
    seen[r] = 1; st = [(r, iter(deps[r]))]
    while st:
        k, it = st[-1]
        for d in it:
            if not seen[d]: seen[d] = 1; st.append((d, iter(deps[d]))); break
        else:
            b = bit.get(k, 0)
            for d in deps[k]: b |= D[d]
            D[k] = b; st.pop()
m = len(bit); above = [0] * m; allabove = [0] * m
for i in range(n):
    b = D[i]; c = typ[i] == cnt
    while b:
        low = b & -b; j = low.bit_length() - 1; allabove[j] += 1
        if c: above[j] += 1
        b ^= low
def q(v, p): v = sorted(v); return v[min(len(v) - 1, int(len(v) * p / 100))]
tot = sum(1 for t in typ if t == cnt)
print(f"{leaf} keys={m}; {cnt} keys above one {leaf} (of {tot}): p10={q(above,10)} p50={q(above,50)} p75={q(above,75)} p90={q(above,90)} max={max(above)} mean={sum(above)/m:.0f}; share of {leaf} keys under >=half of all {cnt}: {sum(1 for a in above if a>=tot/2)/m:.2f}")
print(f"   all keys above one {leaf}: p10={q(allabove,10)} p50={q(allabove,50)} p90={q(allabove,90)} max={max(allabove)} mean={sum(allabove)/m:.0f}")
