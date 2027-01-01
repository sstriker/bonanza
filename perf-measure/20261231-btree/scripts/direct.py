# direct.py: B+ vs B on the glob edit, run by run (the runs of one rep are close in time)
import csv,random,statistics as st
rows=[r for r in csv.reader(open('/home/user/bench/results.tsv'),delimiter='\t') if r[0]=='stress' and r[1].startswith('globs_edit') and r[4]=='0']
random.seed(1)
def runs(v,c):
    d={}
    for r in rows:
        if r[2]==v: d.setdefault(r[3],[]).append(float(r[c]))
    return d
for name,c in (('wall',5),('server wall',9),('builder CPU',6),('RSS',8)):
  for x,y in (('Bp','B'),('B','M'),('Bp','M'),('Bp','Sp'),('M2','M')):
    a,b=runs(x,c),runs(y,c)
    # cluster bootstrap over whole runs, since the 3 edits of a run are not independent
    f=lambda d,k:st.median(v for i in k for v in d[i])
    ka,kb=sorted(a),sorted(b)
    bs=sorted(f(a,random.choices(ka,k=len(ka)))-f(b,random.choices(kb,k=len(kb))) for _ in range(10000))
    print(f"{name:12} {x:3} vs {y:3} {f(a,ka):8.2f} {f(b,kb):8.2f} diff {f(a,ka)-f(b,kb):+.2f} CI [{bs[250]:+.2f},{bs[9750]:+.2f}] per-rep", *[f"{st.median(a[k])-st.median(b[k]):+.2f}" for k in ka])
