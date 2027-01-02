#!/usr/bin/env python3
"""warmstat.py: paired comparison of the warm runs (edits 2-5), per round."""
import glob, json, math
from statistics import median, mean, stdev
R={}
for f in glob.glob("/home/user/bench/results/warm-[MAP]-*/result.json"):
    r=json.load(open(f))
    if len(r["steps"])==4: R[int(r["run"]),r["label"]]=r["steps"]
rounds=sorted({n for n,_ in R if all((n,v) in R for v in "MAP")})
print("rounds",len(rounds),"failed builds",sum(s["rc"]!=0 for x in R.values() for s in x))
M={"wall":lambda s:s["wall"],"cpu builder":lambda s:s["cpu"]["builder"],"cpu frontends":lambda s:s["cpu"]["frontends"],
   "cpu shards":lambda s:s["cpu"]["shards"],"cpu storage":lambda s:s["cpu"]["storage"],"steal":lambda s:s["steal"],"calibration":lambda s:s["cal"]}
def ci(x):  # 95% bootstrap interval of the mean
    import random; random.seed(1)
    b=sorted(mean(random.choices(x,k=len(x))) for _ in range(5000)); return b[125],b[4875]
for k,g in M.items():
    v={l:[mean(g(s) for s in R[n,l]) for n in rounds] for l in "MAP"}
    print(f"{k:14}"+" | ".join(f"{l} {median(v[l]):.1f} [{min(v[l]):.1f}-{max(v[l]):.1f}]" for l in "MAP"),end="")
    for name,a,b in(("A/M",v["A"],v["M"]),("P/mean(M,A)",v["P"],[(x+y)/2 for x,y in zip(v["M"],v["A"])])):
        d=[100*(x/y-1) for x,y in zip(a,b)]; lo,hi=ci(d); print(f" || {name} {mean(d):+.1f}% [{lo:+.1f},{hi:+.1f}] pos {sum(x>0 for x in d)}/{len(d)}",end="")
    print()
for n in rounds: print(n,{l:round(mean(s["wall"] for s in R[n,l]),1) for l in "MAP"})
