import csv,random,statistics as st
R=list(csv.reader(open('results.tsv'),delimiter='\t'))+[r for r in csv.reader(open('prof-globs.tsv'),delimiter='\t')]
bad={(r[0],r[2],r[3]) for r in R if r[4]!='0' and r[0]!='globsprof'}
print('failed globsprof rows',[r[:5] for r in R if r[0]=='globsprof' and r[4]!='0'])
R=[r for r in R if (r[0],r[2],r[3]) not in bad and r[4]=='0']
random.seed(1); V=['M','M2','S','Sp','B','Bp']
def runs(su,step,v,c):
    d={}
    for r in R:
        if r[0]==su and r[2]==v and (r[1]==step or (step.endswith('edit') and r[1].startswith(step))): d.setdefault(r[3],[]).append(float(r[c]))
    return d
med=lambda d,k:st.median(x for i in k for x in d[i])
def ci(a,b):
    ka,kb=sorted(a),sorted(b)
    s=sorted(med(a,random.choices(ka,k=len(ka)))-med(b,random.choices(kb,k=len(kb))) for _ in range(5000))
    return med(a,ka)-med(b,kb),s[125],s[4874]
for su,step in [('stress',x) for x in ('files_cold','files_warm','files_edit','globs_cold','globs_warm','globs_edit')]+[('abseil',x) for x in('cold','warm','edit')]:
    print(f'\n{su} {step}')
    for v in V:
        o=f"{v:3}n={len(runs(su,step,v,5))}"
        for nm,c in (('wall',5),('srv',9),('cpu',6),('rss',8)):
            d=runs(su,step,v,c); x=[y for l in d.values() for y in l]; f='%.0f' if c==8 else '%.2f'
            o+=f" | {nm} {f%st.median(x)} [{f%min(x)}-{f%max(x)}]"
            if v!='M': q=ci(d,runs(su,step,'M',c)); o+=f" d{'%+.2f'%q[0]} ({'%+.2f'%q[1]},{'%+.2f'%q[2]})"+('*' if q[1]*q[2]>0 else '')
        print(o)
print('\nB+ - B, S+ - S: cpu, srv wall')
for su,step in [('stress','files_cold'),('stress','files_warm'),('stress','files_edit'),('stress','globs_cold'),('stress','globs_warm'),('stress','globs_edit'),('abseil','cold'),('abseil','warm'),('abseil','edit'),('globsprof','globs_edit')]:
    for a,b in (('Bp','B'),('Sp','S'),('B','M')):
        if runs(su,step,a,6) and runs(su,step,b,6): print(su,step,a,b,*['%+.2f (%+.2f,%+.2f)'%ci(runs(su,step,a,c),runs(su,step,b,c)) for c in (6,9)])
