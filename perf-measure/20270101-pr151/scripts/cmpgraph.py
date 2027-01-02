#!/usr/bin/env python3
# cmpgraph.py <reference graph> <graph>...: compares recorded graphs per key: key sets, values and dependencies.
# A key whose value differs is "own" if none of its dependencies' values differ: that is where a difference starts.
import sys,collections
def load(p):
    d={}
    for l in open(p):
        k,t,v,deps=l.rstrip('\n').split(' ',3); d[k]=(t,v,deps)
    return d
a=load(sys.argv[1])
for p in sys.argv[2:]:
    b=load(p); both=a.keys()&b.keys()
    dv={k for k in both if a[k][1]!=b[k][1]}; dd=sum(a[k][2]!=b[k][2] for k in both)
    own=[k for k in dv if not any(x.zfill(16) in dv for x in b[k][2].strip('[]').split())]
    print(f"{p.split('/out/')[-1]}: keys {len(a)}/{len(b)} only-ref {len(a.keys()-b.keys())} only-this {len(b.keys()-a.keys())} values-differ {len(dv)} (origin {len(own)}, types {dict(collections.Counter(a[k][0][:6] for k in own).most_common(4))}) deps-differ {dd}")
