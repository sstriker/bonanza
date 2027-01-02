#!/usr/bin/env python3
# report.py <results.tsv>...: median [min-max] per workload, step and variant, with a 95% bootstrap interval of the
# difference of medians to B.
import sys,random,statistics as st,collections
H="wl step lab rep rc wall bcpu ocpu rss heap live created computed calls completed uploads pkunev pkawait pklist paused outcome".split()
D=collections.defaultdict(lambda:collections.defaultdict(list)); order=[]
for f in sys.argv[1:]:
    for l in open(f):
        r=dict(zip(H,l.rstrip('\n').split('\t')))
        if r['rc']!='0': print('FAILED',l[:60]); continue
        D[r['wl'],r['step']][r['lab']].append(r); order.append(r['lab'])
V=sorted(set(order),key=lambda v:['B','B2','N','L50','L25','L10'].index(v) if v in('B','B2','N','L50','L25','L10') else 9)
random.seed(1)
for k in D:
    print('\n###',*k); print('| variant | n | wall s | Δ% vs B [95% CI] | builder CPU s | Δ% vs B [95% CI] | peak RSS MB | Δ% vs B | peak heap in use MB | peak live heap MB | keys created / computed | uploads | peak unevaluated / awaiting / listed |'); print('|---'*13+'|')
    for v in V:
        R=D[k].get(v)
        if not R: continue
        g=lambda m,v=v:[float(x[m]) for x in D[k][v]]
        def ms(m,f='%.0f'):
            x=g(m); return f"{f%st.median(x)} [{f%min(x)}–{f%max(x)}]"
        def de(m,ci=True):
            if v=='B' or not D[k].get('B'): return ''
            a,b=g(m),g(m,'B'); p=lambda a,b:100*(st.median(a)/st.median(b)-1)
            o='%+.1f'%p(a,b)
            if ci and len(a)>2 and len(b)>2:
                s=sorted(p(random.choices(a,k=len(a)),random.choices(b,k=len(b))) for _ in range(4000)); o+=' [%+.1f, %+.1f]'%(s[100],s[3899])
            return o
        md=lambda m:'%.0f'%st.median(g(m))
        print(f"| {v} | {len(R)} | {ms('wall','%.1f')} | {de('wall')} | {ms('bcpu','%.1f')} | {de('bcpu')} | {ms('rss')} | {de('rss',0)} | {ms('heap')} | {ms('live')} | {md('created')} / {md('computed')} | {md('uploads')} | {md('pkunev')} / {md('pkawait')} / {md('pklist')} |")
