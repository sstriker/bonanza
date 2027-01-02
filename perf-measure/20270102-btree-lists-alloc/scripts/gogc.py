# gogc.py: B - M with the same raised GC target; whole runs are resampled
import csv,random,statistics as st
random.seed(1); N=10000
R=list(csv.reader(open('/home/user/bench/gc-globs.tsv'),delimiter='\t'))
def runs(v,step,c):
    d={}
    for r in R:
        if r[2]==v and r[1].startswith(step): d.setdefault(r[3],[]).append(float(r[c]))
    return d
def boot(a,b):
    med=lambda d,k:st.median(x for i in k for x in d[i]); ka,kb=list(a),list(b)
    s=sorted(med(a,random.choices(ka,k=len(ka)))-med(b,random.choices(kb,k=len(kb))) for _ in range(N)); return med(a,ka)-med(b,kb),s[250],s[9749]
G={}
for l in open('/home/user/bench/gc.txt'):
    f=l.split()
    if 'edit' in f[0]: G.setdefault(f[1],[]).append([int(f[7])-int(f[3]),(int(f[8])-int(f[4]))/1e6])
for s in ('g400','off'):
    for step in ('globs_edit','globs_cold'):
        for nm,c in (('cpu',6),('srv',9),('rss',8)):
            m,b=runs('M-'+s,step,c),runs('B-'+s,step,c); d=boot(b,m); M=st.median(x for v in m.values() for x in v)
            print(f"{s} {step} {nm} n={len(m)},{len(b)} M {M:.2f} B-M {d[0]:+.2f} ({d[1]:+.2f},{d[2]:+.2f}) {100*d[0]/M:+.1f}%")
for v,x in G.items(): print(v,'gc/edit %.1f MB/edit %.0f'%(st.mean(a[0] for a in x),st.mean(a[1] for a in x)))
