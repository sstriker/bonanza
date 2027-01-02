#!/usr/bin/env python3
# pooled.py <results.tsv>: differences of means to B and B2 together (same binary), with 95% bootstrap intervals.
import sys,random,statistics as st,os
src=open(os.path.dirname(os.path.abspath(__file__))+'/report.py').read(); ns={}
i=src.index('def tbulk'); exec(src[i:src.index('D=collections')],ns); H=src[src.index('H="')+3:src.index('".split()')].split()
R=[dict(zip(H,l.rstrip('\n').split('\t'))) for l in open(sys.argv[1])]; random.seed(1)
W=list(dict.fromkeys((r['wl'],r['step']) for r in R))
print('| workload | metric | N | L50 | L25 | L10 | all L |\n|---|---|---|---|---|---|---|')
for w,s in W:
    for m in('wall','tbulk','bcpu','rss'):
        g={}
        for r in R:
            if (r['wl'],r['step'])==(w,s): g.setdefault('B' if r['lab'] in('B','B2') else r['lab'],[]).append(ns['tbulk'](r) if m=='tbulk' else float(r[m]))
        g['all L']=sum((v for k,v in g.items() if k[0]=='L'),[]); o=[]
        for k in('N','L50','L25','L10','all L'):
            if k not in g: o.append('–'); continue
            a,b=g[k],g['B']; p=lambda a,b:100*(st.mean(a)/st.mean(b)-1); t='%+.1f%%'%p(a,b)
            if len(a)>3: z=sorted(p(random.choices(a,k=len(a)),random.choices(b,k=len(b))) for _ in range(4000)); t+=' [%+.1f, %+.1f]'%(z[100],z[3899])
            o.append(t)
        print(f"| {w} {s} | {m} |",' | '.join(o),'|')
