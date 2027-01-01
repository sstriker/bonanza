# report.py <results.tsv>: median [min-max] per scenario and variant, and the difference to M with a bootstrap interval.
import sys, re, statistics as st, random, collections
D=collections.defaultdict(lambda: collections.defaultdict(list)); fails=0
V=["M","M2","S","Sp","B","Bp"]; met=["wall","builderCPU","otherCPU","peakRSS","serverwall"]
for l in open(sys.argv[1]):
    f=l.split()
    if len(f)<10 or f[2] not in V: continue
    if f[4]!="0": fails+=1; print("FAILED",l.strip()); continue
    D[(f[0],re.sub(r"\d+$","",f[1]))][f[2]].append([float(x) for x in f[5:10]])
random.seed(1)
def ci(a,b):
    d=sorted(st.median(random.choices(b,k=len(b)))-st.median(random.choices(a,k=len(a))) for _ in range(4000)); return d[100],d[3899]
for k in D:
    print("\n==",*k)
    for m,name in ((0,"wall s"),(4,"server-side wall s"),(1,"builder CPU s"),(3,"peak RSS MB")):
        print(" ",name)
        a=[x[m] for x in D[k]["M"]]
        for v in V:
            b=[x[m] for x in D[k][v]]
            if not b: continue
            lo,hi=ci(a,b)
            print(f"    {v:3} n={len(b):2} {st.median(b):8.2f} [{min(b):.2f}-{max(b):.2f}]  vs M {st.median(b)-st.median(a):+7.2f} ({100*(st.median(b)/st.median(a)-1):+5.1f}%) 95% CI [{lo:+.2f}, {hi:+.2f}]")
