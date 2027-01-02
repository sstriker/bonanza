# final2.py <directory with results.tsv and prof-globs.tsv>: medians, ranges and 95% bootstrap CIs. Whole runs are resampled.
import csv,random,statistics as st,sys
R=[r for f in('results.tsv','prof-globs.tsv') for r in csv.reader(open(sys.argv[1]+'/'+f),delimiter='\t')]
bad={(r[0],r[2],r[3]) for r in R if r[4]!='0'}; print('excluded runs:',sorted(bad))
R=[r for r in R if (r[0],r[2],r[3]) not in bad]
random.seed(1); V=['M','M2','B','B83']; N=10000
def runs(su,step,v,c):
    d={}
    for r in R:
        if r[0]==su and r[2]==v and (r[1]==step or (step.endswith('edit') and r[1].startswith(step))): d.setdefault(r[3],[]).append(float(r[c]))
    return d
flat=lambda d:[y for l in d.values() for y in l]
def boot(a,b):
    ka,kb=list(a),list(b); med=lambda d,k:st.median(x for i in k for x in d[i])
    s=sorted(med(a,random.choices(ka,k=len(ka)))-med(b,random.choices(kb,k=len(kb))) for _ in range(N))
    return med(a,ka)-med(b,kb),s[N//40],s[-N//40-1]
def paired(a,b): # mean over rounds of (median of run a - median of run b), which removes drift between rounds
    d=[st.median(a[k])-st.median(b[k]) for k in a if k in b]
    s=sorted(st.mean(random.choices(d,k=len(d))) for _ in range(N)); return st.mean(d),s[N//40],s[-N//40-1]
def pool(su,step,c): return {(v,k):x for v in('M','M2') for k,x in runs(su,step,v,c).items()}
def pairpool(su,step,c):
    m,n=runs(su,step,'M',c),runs(su,step,'M2',c); return {k:[(st.median(m[k])+st.median(n[k]))/2] for k in m if k in n}
fm=lambda q,base:f"{q[0]:+.2f} ({q[1]:+.2f},{q[2]:+.2f}) {100*q[0]/base:+.1f}%"+('*' if q[1]*q[2]>0 else '')
S=[('stress',x) for x in('files_cold','files_warm','files_edit','globs_cold','globs_warm','globs_edit')]+[('abseil',x) for x in('cold','warm','edit')]
for nm,c in(('wall s',5),('server-side wall s',9),('builder CPU s',6),('peak RSS MB',8)):
    print(f'\n== {nm}: median [min-max]; difference vs M (95% CI); vs M and M2 pooled; paired by round vs mean of M and M2')
    for su,step in S:
        for v in V:
            d=runs(su,step,v,c); x=flat(d); b=st.median(flat(runs(su,step,'M',c)))
            o=f"{su+' '+step:18} {v:4}n={len(d)} {st.median(x):7.2f} [{min(x):.2f}-{max(x):.2f}]"
            if v!='M': o+='  '+fm(boot(d,runs(su,step,'M',c)),b)
            if v[0]=='B': o+=' | '+fm(boot(d,pool(su,step,c)),b)+' | '+fm(paired(d,pairpool(su,step,c)),b)
            print(o)
print('\nB83 - B');
for nm,c in(('wall',5),('srv',9),('cpu',6)):
    for su,step in S: print(f"{nm:5}{su} {step:11}",fm(paired(runs(su,step,'B83',c),runs(su,step,'B',c)),st.median(flat(runs(su,step,'M',c)))))
print('\nprofiled glob edits, B - M (3 runs each)')
for nm,c in(('srv',9),('cpu',6)): a,b=runs('globsprof','globs_edit','B',c),runs('globsprof','globs_edit','M',c); print(nm,st.median(flat(a)),st.median(flat(b)),fm(boot(a,b),st.median(flat(b))))
