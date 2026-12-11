#!/usr/bin/env python3
# basic.py <graph.full.txt>: structure of a recorded graph relevant to read cost.
import sys, struct, collections
g={}
for line in open(sys.argv[1]):
    f=line.rstrip('\n').split(' ')
    raw=bytes.fromhex(f[4]); size=struct.unpack('<I',raw[32:36])[0]&0xffffff
    g[f[0]]=(f[1].replace('bonanza.model.analysis.','').replace('.Key',''), f[3]=='1', size, [d for d in f[5].split(',') if d] )
n=len(g); print("keys",n,"overridden",sum(1 for v in g.values() if v[1]), "no-deps non-overridden",sum(1 for v in g.values() if not v[1] and not v[3]))
print("overridden types", collections.Counter(v[0] for v in g.values() if v[1]))
print("nodeps types", collections.Counter(v[0] for v in g.values() if not v[1] and not v[3]).most_common(8))
missing=sum(1 for v in g.values() for d in v[3] if d not in g); edges=sum(len(set(v[3])) for v in g.values())
print("edges",edges,"missing deps",missing)
indeg=collections.Counter()
for k,v in g.items():
    for d in set(v[3]):
        if d!=k: indeg[d]+=1
roots=[k for k in g if indeg[k]==0]
print("roots",len(roots),collections.Counter(g[k][0] for k in roots))
h=collections.Counter(min(indeg[k],5) for k in g)
print("in-degree histogram (5 = 5+):",sorted(h.items()))
print("share in-degree 1: %.3f"%(h[1]/n))
# depth (longest path from key to a leaf) -> critical path of top-down lookup
depth={}
import sys as _s
order=[]; seen=set()
for r in g:
    if r in seen: continue
    st=[(r,iter(g[r][3]))]; seen.add(r)
    while st:
        k,it=st[-1]
        for d in it:
            if d in g and d not in seen:
                seen.add(d); st.append((d,iter(g[d][3]))); break
        else:
            order.append(k); st.pop()
for k in order:
    depth[k]=1+max((depth.get(d,0) for d in g[k][3] if d!=k),default=0)
print("max depth",max(depth.values()))
dh=collections.Counter(depth.values()); 
print("keys per depth level (first 12, last 5):",sorted(dh.items())[:12],sorted(dh.items())[-5:])
bt=collections.defaultdict(lambda:[0,0,0])
for k,v in g.items():
    b=bt[v[0]]; b[0]+=1; b[1]+=1 if indeg[k]==1 else 0; b[2]+=v[2]
print("type count share_indeg1 total_record_MB")
for t,b in sorted(bt.items(), key=lambda kv:-kv[1][0])[:16]: print(t,b[0],round(b[1]/b[0],2),round(b[2]/1e6,1))
print("sum record bytes MB",sum(v[2] for v in g.values())/1e6)
