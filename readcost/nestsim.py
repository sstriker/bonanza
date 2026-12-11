#!/usr/bin/env python3
"""nestsim.py <graph.full.txt> [<previous graph for changed-key set>]

Offline model of graphlet nesting on a recorded graph. No builder, no storage.
 - p92(m, maynest): re-implementation of #92's gatherer and settling (recursive_computer.go:1201-1400).
 - generic(rule, m): order-free nesting: a direct dependency d of k is nested if rule(k, d) and the
   hoisted set stays <= m (or does not grow). N(k) = nested closure, H(k) = hoisted set.
Reports for a no-op build: keys looked up (top-down closure over hoisted sets from the root),
nested entries, a byte proxy for copies (sum of record sizes of all nested entries), a byte proxy
if nesting were stored by reference (48 B per directly nested key), hoisted-set sizes, and, if a
previous graph is given, how many graphlets contain a changed key (rewritten per edit).
"""
import sys, struct, collections, heapq
sys.setrecursionlimit(10000)
def load(p):
    g={}
    for line in open(p):
        f=line.rstrip('\n').split(' ')
        raw=bytes.fromhex(f[4]); size=struct.unpack('<I',raw[32:36])[0]&0xffffff
        g[f[0]]=(f[1].replace('bonanza.model.analysis.','').replace('.Key',''), f[3]=='1', size,
                 (raw[35], struct.unpack('<H',raw[38:40])[0], struct.unpack('<H',raw[36:38])[0], size, raw), f[4],
                 sorted(set(d for d in f[5].split(',') if d and d!=f[0])))
    return g
g=load(sys.argv[1])
keys=list(g); idx={k:i for i,k in enumerate(keys)}; n=len(keys)
typ=[g[k][0] for k in keys]; ov=[g[k][1] for k in keys]; size=[g[k][2] for k in keys]
deps=[[idx[d] for d in g[k][5]] for k in keys]
rank=[0]*n
for r,i in enumerate(sorted(range(n), key=lambda i:g[keys[i]][3])): rank[i]=r
indeg=[0]*n
for i in range(n):
    for d in deps[i]: indeg[d]+=1
roots=[i for i in range(n) if indeg[i]==0]
# topological order, dependencies first
topo=[]; seen=[False]*n
for r in range(n):
    if seen[r]: continue
    seen[r]=True; st=[(r,iter(deps[r]))]
    while st:
        k,it=st[-1]
        for d in it:
            if not seen[d]: seen[d]=True; st.append((d,iter(deps[d]))); break
        else: topo.append(k); st.pop()
changed=None
if len(sys.argv)>2:
    prev=load(sys.argv[2])
    changed=set(idx[k] for k in keys if k not in prev or prev[k][4]!=g[k][4])

def p92(m, maynest=lambda d: True):
    H=[()]*n; S=[()]*n; N=[()]*n
    for k in topo:
        if ov[k] or not deps[k]: continue
        hoisted=set(); nested=set(); heap=[]; rk=rank[k]
        def hoist(d):
            hoisted.add(d)
            if not ov[d] and rank[d]>rk and S[d] is not None and maynest(d): heapq.heappush(heap,(-rank[d],d))
        for d in deps[k]:
            if d not in hoisted: hoist(d)
        while heap:
            _,d=heapq.heappop(heap)
            cur=len(hoisted); new=cur-1+sum(1 for s in S[d] if s!=k and s not in hoisted and s not in nested)
            if new<=m or new<=cur:
                hoisted.discard(d); nested.add(d); pend=[d]; rd=rank[d]
                while pend:
                    x=pend.pop()
                    for h in H[x]:
                        if h!=k and h not in hoisted and h not in nested:
                            if rank[h]>rd: nested.add(h); pend.append(h)
                            else: hoist(h)
        H[k]=tuple(hoisted); N[k]=tuple(nested)
        # settled dependencies
        settled=set(); replaced=set(); pend=list(hoisted); ok=True
        while pend:
            d=pend.pop()
            if d in settled or d in replaced: continue
            if rank[d]<rk: settled.add(d)
            elif rank[d]>rk:
                if ov[d] or S[d] is None or len(replaced)>=m: ok=False; break
                replaced.add(d); pend.extend(S[d])
        if not ok: S[k]=None
        elif not replaced: S[k]=H[k]
        elif len(settled)>max(m,1): S[k]=None
        else: S[k]=tuple(settled)
    return H,N

def generic(rule, m, order=lambda d:-size[d]):
    H=[()]*n; N=[()]*n
    for k in topo:
        if ov[k] or not deps[k]: continue
        hoisted=set(deps[k]); nested=set()
        for d in sorted(deps[k], key=order):
            if ov[d] or d in nested or not rule(k,d): continue
            addn=set(N[d]); addn.add(d)
            newh=(hoisted|set(H[d]))-addn-nested; newh.discard(k)
            if len(newh)<=m or len(newh)<=len(hoisted):
                nested|=addn; hoisted=newh
        H[k]=tuple(hoisted); N[k]=tuple(nested)
    return H,N

def report(name,HN):
    H,N=HN
    L=set(); st=list(roots)
    while st:
        k=st.pop()
        if k in L or ov[k]: continue
        L.add(k); st.extend(H[k])
    nested=sum(len(x) for x in N); copyb=sum(size[d] for x in N for d in x)
    # by reference: each key lists only the nested keys not already nested by another of its nested keys
    refb=0
    for k in range(n):
        if N[k]:
            inner=set()
            for d in N[k]: inner.update(N[d])
            refb+=48*(len(N[k])-len(inner&set(N[k])))
    hs=sorted(len(H[k]) for k in L)
    lb=collections.Counter(typ[k] for k in L)
    s=f"{name:34s} lookups={len(L):6d} ({len(L)/(n-1):.0%}) resolves={2*len(L):6d} nested={nested:8d} maxN={max(len(x) for x in N):6d} copyMB={copyb/1e6:7.1f} refMB={refb/1e6:5.1f} hoisted mean/p99/max={sum(hs)/len(hs):.1f}/{hs[int(len(hs)*.99)]}/{hs[-1]}"
    if changed is not None:
        rew=[k for k in range(n) if k in changed or any(d in changed for d in N[k]) or any(d in changed for d in H[k])]
        s+=f" edit: graphlets_rewritten={len(rew)} rewrittenMB={sum(size[k]+sum(size[d] for d in N[k]) for k in rew)/1e6:.2f}"
    print(s); print("    top looked-up types:", ', '.join(f"{t}={c}" for t,c in lb.most_common(6)))
    return L

if __name__=="__main__":
    print("keys",n,"changed vs previous",None if changed is None else len(changed))
    which=sys.argv[3].split(',') if len(sys.argv)>3 else ['p92','alt']
    if 'p92' in which:
        for m in (0,16,64,256): report(f"#92 m={m}", p92(m))
        report("#92 m=64 no Package", p92(64, lambda d: typ[d]!='Package'))
        for T in (512,2048,8192): report(f"#92 m=64 nest only size<={T}", p92(64, lambda d: size[d]<=T))
    if 'alt' in which:
        excl=lambda k,d: indeg[d]==1
        for m in (16,64,256,10**9): report(f"exclusive child, m={m}", generic(excl,m))
        for T in (256,1024):
            for m in (64,256): report(f"exclusive or size<={T}, m={m}", generic(lambda k,d: indeg[d]==1 or size[d]<=T, m))
        for m in (16,64): report(f"everything (order-free), m={m}", generic(lambda k,d: True, m))
