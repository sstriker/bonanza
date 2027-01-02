#!/usr/bin/env python3
"""fixstat.py: restart and edit statistics for main (M2), #119 (P2) and #119 plus the fix (F2)."""
import glob, json, os, random
from collections import Counter
from statistics import mean, median
B="/home/user/bench/results"; L=["M2","P2","F2"]
def cls(m):
    return "expired" if "expired before" in m else "rejected" if "kept rejecting" in m else "connection" if "connect" in m else "other"
for l in L:
    rec=[]; crash=0; err=Counter(); inv=[]; rows=[]; other=Counter()
    for f in sorted(glob.glob(f"{B}/burst-{l}-*/result.json")):
        d=os.path.dirname(f); r=json.load(open(f)); k=r["killed_at"]
        c="SIGSEGV" in open(d+"/builder.log",errors="replace").read()
        for e in r["errors"]:
            err[cls(e[3])]+=1
            if cls(e[3])=="other": other[e[3][-160:]]+=1
        per=Counter(e[0] for e in r["events"] if "InvalidateLeases" in e[1])
        per.pop(f"shard_a{r['shard']}",None); inv.append(max(per.values(),default=0))
        t=r["attempts"][-1]["start"]-k
        if c: crash+=1
        else: rec.append(t)
        rows.append((r["run"],"CRASH" if c else round(t,1),len(r["errors"]),inv[-1]))
    print(f"{l}: trials {len(rows)} crashes {crash} recovery median {median(rec):.1f} [{min(rec):.1f}-{max(rec):.1f}] n={len(rec)} >10s {sum(t>10 for t in rec)} errors {dict(err)} invalidations/surviving shard: median {median(inv)} max {max(inv)}")
    print("  ",sorted(rows)); [print("   other:",n,m) for m,n in other.most_common(4)]
R={}
for f in glob.glob(f"{B}/warm-[MPF]2-*/result.json"):
    r=json.load(open(f))
    if len(r["steps"])==4: R[int(r["run"]),r["label"]]=r["steps"]
N=[n for n in sorted({n for n,_ in R}) if all((n,l) in R for l in L)]
if N:
    print("edit rounds",len(N),"failed builds",sum(s["rc"]!=0 for x in R.values() for s in x))
    G={"wall":lambda s:s["wall"],"steal":lambda s:s["steal"],"calibration":lambda s:s["cal"]}
    for c in("builder","frontends","shards","storage"): G["cpu "+c]=lambda s,c=c:s["cpu"][c]
    random.seed(1)
    for k,g in G.items():
        v={l:[mean(g(s) for s in R[n,l]) for n in N] for l in L}
        o=f"{k:14}"+" | ".join(f"{l} {median(v[l]):.1f} [{min(v[l]):.1f}-{max(v[l]):.1f}]" for l in L)
        for a,b in(("P2","M2"),("F2","M2"),("F2","P2")):
            if min(v[b])<=0: continue
            d=[100*(x/y-1) for x,y in zip(v[a],v[b])]; bs=sorted(mean(random.choices(d,k=len(d))) for _ in range(5000))
            o+=f" || {a}/{b} {mean(d):+.1f}% [{bs[125]:+.1f},{bs[4875]:+.1f}]"
        print(o)
    for n in N: print(n,{l:round(mean(s["wall"] for s in R[n,l]),1) for l in L})
