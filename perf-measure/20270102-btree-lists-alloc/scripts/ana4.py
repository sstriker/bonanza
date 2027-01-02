# ana4.py: medians (the 3 edits of each run are pooled), 95% bootstrap CIs of differences of medians vs M, resampling whole runs
import random, statistics as st, collections as C
random.seed(1); D=C.defaultdict(lambda: C.defaultdict(list)); md=lambda runs: st.median([x for r in runs for x in r])
def key(su,s): return su+'/'+s.rstrip('0123456789').replace('files_','files-').replace('globs_','globs-')
for l in open('gc-globs.tsv'):
    su,s,v,r,rc,w,c,o,rss,srv=l.split('\t'); D[key(su,s),v][r].append((float(c),float(srv),float(rss),float(o)))
def ci(a,b):
    d=sorted(md(random.choices(b,k=len(b)))-md(random.choices(a,k=len(a))) for _ in range(10000)); return d[250],d[9749]
ks=list(dict.fromkeys(k for k,_ in D))
for i,m in enumerate(['cpu','srv','rss','others']):
    print('==',m)
    for k in ks:
        g=lambda v:[[x[i] for x in xs] for xs in D[k,v].values()]
        a=g('M'); print('%-18s M %.2f [%.2f-%.2f]'%(k,md(a),min(map(min,a)),max(map(max,a))))
        for v in ['M2','B','A']:
            b=g(v)
            if b: print('    %-3s %.2f [%.2f-%.2f]  %+.2f (%+.2f to %+.2f) %+.1f%%'%(v,md(b),min(map(min,b)),max(map(max,b)),md(b)-md(a),*ci(a,b),100*(md(b)/md(a)-1)))
        if g('B'): 
            b=g('B');c=g('A'); print('    A-B %+.2f (%+.2f to %+.2f)'%(md(c)-md(b),*ci(b,c)))
print('== gc'); G=C.defaultdict(list)
for l in open('gc.txt'):
    f=l.split(); n=list(map(int,f[3:])); G[f[0].rstrip('0123456789'),f[1]].append((n[4]-n[0],(n[5]-n[1])/1e6,(n[6]-n[2])/1e6))
for k,x in G.items():
    if 'warm' not in k[0]: print(*k,len(x),*['%.2f'%st.median(c) for c in zip(*x)])
