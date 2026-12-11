#!/usr/bin/env python3
# nestsim2.py <graph> <previous graph>: further order-free rules, with a cap on the nested closure of a graphlet.
import sys, functools
print=functools.partial(print, flush=True)
import nestsim as ns
from nestsim import *
def capped(rule, m, cap):
    H=[()]*n; N=[()]*n
    for k in topo:
        if ov[k] or not deps[k]: continue
        hoisted=set(deps[k]); nested=set()
        for d in sorted(deps[k], key=lambda d:(len(N[d]),size[d])):   # cheapest closures first
            if ov[d] or d in nested or not rule(k,d): continue
            addn=set(N[d]); addn.add(d)
            if len(nested|addn)>cap: continue
            newh=(hoisted|set(H[d]))-addn-nested; newh.discard(k)
            if len(newh)<=m or len(newh)<=len(hoisted):
                nested|=addn; hoisted=newh
        H[k]=tuple(hoisted); N[k]=tuple(nested)
    return H,N
excl=lambda k,d: indeg[d]==1
for m,cap in ((64,16),(64,64),(64,256),(16,64),(256,64)):
    report(f"exclusive child, m={m}, |N|<={cap}", capped(excl,m,cap))
for T in (512,):
    report(f"exclusive or size<={T}, m=64, |N|<=64", capped(lambda k,d: indeg[d]==1 or size[d]<=T,64,64))
report("indeg<=2, m=64, |N|<=64", capped(lambda k,d: indeg[d]<=2,64,64))
report("everything, m=64, |N|<=64", capped(lambda k,d: True,64,64))
