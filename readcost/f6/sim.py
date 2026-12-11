#!/usr/bin/env python3
"""F6 offline model. Reads recorded graphs only. Usage: sim.py"""
import sys, struct, collections, heapq, pickle, os
sys.setrecursionlimit(100000)
B='/home/user/bench92/graphs/bbs2/'
def load(p):
    g={}
    for line in open(p):
        f=line.rstrip('\n').split(' ')
        raw=bytes.fromhex(f[4]); size=struct.unpack('<I',raw[32:36])[0]&0xffffff
        g[f[0]]=(f[1].replace('bonanza.model.analysis.','').replace('.Key',''), f[3]=='1', size,
                 (raw[35], struct.unpack('<H',raw[38:40])[0], struct.unpack('<H',raw[36:38])[0], size, raw), f[4],
                 sorted(set(d for d in (f[5].split(',') if len(f)>5 else []) if d and d!=f[0])), f[2]=='1')
    return g
g=load(B+'edit2.full.txt'); prev=load(B+'edit1.full.txt')
keys=list(g); idx={k:i for i,k in enumerate(keys)}; n=len(keys)
typ=[g[k][0] for k in keys]; ov=[g[k][1] for k in keys]; size=[g[k][2] for k in keys]; lk=[g[k][6] for k in keys]
deps=[[idx[d] for d in g[k][5]] for k in keys]
rank=[0]*n
for r,i in enumerate(sorted(range(n), key=lambda i:g[keys[i]][3])): rank[i]=r
indeg=[0]*n
for i in range(n):
    for d in deps[i]: indeg[d]+=1
roots=[i for i in range(n) if indeg[i]==0]
topo=[]; seen=[False]*n
for r in range(n):
    if seen[r]: continue
    seen[r]=True; st=[(r,iter(deps[r]))]
    while st:
        k,it=st[-1]
        for d in it:
            if not seen[d]: seen[d]=True; st.append((d,iter(deps[d]))); break
        else: topo.append(k); st.pop()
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
        settled=set(); replaced=set(); pend=list(hoisted); ok=True
        while pend:
            d=pend.pop()
            if d in settled or d in replaced: continue
            if rank[d]<rk: settled.add(d)
            elif rank[d]>rk:
                if ov[d] or S[d] is None or not maynest(d) or len(replaced)>=m: ok=False; break
                replaced.add(d); pend.extend(S[d])
        if not ok: S[k]=None
        elif not replaced: S[k]=H[k]
        elif len(settled)>max(m,1): S[k]=None
        else: S[k]=tuple(settled)
    return H,N
if os.path.exists('hn.pkl'): H,N=pickle.load(open('hn.pkl','rb'))
else:
    H,N=p92(64); pickle.dump((H,N),open('hn.pkl','wb'))
