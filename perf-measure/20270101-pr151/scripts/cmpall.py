#!/usr/bin/env python3
# cmpall.py <first graph> <graph>...: for every pair of runs, which keys have a differing value, and are those the same keys for
# every pair? Prints differing counts per pair, and the union and intersection of the differing keys' identity.
import sys,collections
from multiprocessing import Pool
def load(p):
    d={}
    for l in open(p):
        k,t,v,deps=l.rstrip('\n').split(' ',3); d[k]=(t,v,deps)
    return d
ref=load(sys.argv[1]); sets=[]; only=[]
for p in sys.argv[2:]:
    b=load(p); both=ref.keys()&b.keys()
    d=frozenset(k for k in both if ref[k][1]!=b[k][1]); e=frozenset(k for k in both if ref[k][2]!=b[k][2]); o=frozenset(ref.keys()-b.keys())
    n=collections.Counter(b[k][0] for k in b.keys()-ref.keys())
    sets.append((d,e,o)); print(p.split('/out/')[-1].split('out/')[-1],'values',len(d),'deps',len(e),'only-ref',len(o),'only-this by type',dict(n))
for i,w in enumerate(('value-differs','deps-differ','only-ref')):
    s=[x[i] for x in sets]; u=frozenset.union(*s); print(w,'union',len(u),'intersection',len(frozenset.intersection(*s)),dict(collections.Counter(ref[k][0] for k in u)))
