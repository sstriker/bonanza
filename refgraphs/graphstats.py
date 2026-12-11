#!/usr/bin/env python3
"""Statistics over a recorded (or translated) key graph in the format sim.py reads.

usage: graphstats.py <graph.full.txt> [<previous.full.txt>] [--json out.json]

Line format: key type lookup-flag override-flag fingerprint [dep,dep,...]
Reports per-type counts, in/out-degree distributions, depth, one-parent share, value sizes,
edge counts per (parent type, child type) and, when a previous recording is given, the changed
set per type and the probability per edge type that a parent changed given that the child did.
"""
import sys, struct, collections, json
def load(p):
    g={}
    for line in open(p):
        f=line.rstrip('\n').split(' ')
        raw=bytes.fromhex(f[4]); size=struct.unpack('<I',raw[32:36])[0]&0xffffff
        g[f[0]]=(f[1].replace('bonanza.model.analysis.','').replace('.Key',''), f[3]=='1', size, f[4],
                 sorted(set(d for d in (f[5].split(',') if len(f)>5 else []) if d and d!=f[0])), f[2]=='1')
    return g
def pct(v, qs=(50,90,99,100)):
    if not v: return {str(q):0 for q in qs}
    v=sorted(v); return {str(q): v[min(len(v)-1,int(len(v)*q/100))] if q<100 else v[-1] for q in qs}
def hist(v, edges=(0,1,2,3,5,9,17,33,65,129,513,1<<30)):
    h=[0]*(len(edges)-1)
    for x in v:
        for i in range(len(edges)-1):
            if edges[i]<=x<edges[i+1]: h[i]+=1; break
    return {f"{edges[i]}-{edges[i+1]-1}" if edges[i+1]<(1<<30) else f"{edges[i]}+": h[i] for i in range(len(h))}
def stats(g, prev=None):
    keys=list(g); idx={k:i for i,k in enumerate(keys)}; n=len(keys)
    typ=[g[k][0] for k in keys]; size=[g[k][2] for k in keys]
    deps=[[idx[d] for d in g[k][4] if d in idx] for k in keys]
    missing=sum(1 for k in keys for d in g[k][4] if d not in idx)
    indeg=[0]*n
    for i in range(n):
        for d in deps[i]: indeg[d]+=1
    # depth: longest chain in keys, iterative post-order
    depth=[0]*n; seen=[0]*n
    for r in range(n):
        if seen[r]: continue
        seen[r]=1; st=[(r,iter(deps[r]))]
        while st:
            k,it=st[-1]
            for d in it:
                if not seen[d]: seen[d]=1; st.append((d,iter(deps[d]))); break
            else:
                depth[k]=1+max((depth[d] for d in deps[k]),default=0); st.pop()
    out={'keys':n,'edges':sum(len(d) for d in deps),'dangling_edges':missing,
         'roots':sum(1 for i in range(n) if indeg[i]==0),'leaves':sum(1 for i in range(n) if not deps[i]),
         'overridden':sum(1 for k in keys if g[k][1]),'lookup_flag':sum(1 for k in keys if g[k][5]),
         'depth_max':max(depth),'one_parent_share':sum(1 for x in indeg if x==1)/n,
         'zero_parent':sum(1 for x in indeg if x==0),
         'outdeg':pct([len(d) for d in deps]),'indeg':pct(indeg),
         'outdeg_hist':hist([len(d) for d in deps]),'indeg_hist':hist(indeg),
         'outdeg_mean':sum(len(d) for d in deps)/n,
         'value_bytes_total':sum(size),'value_size':pct(size)}
    per={}
    by=collections.defaultdict(list)
    for i in range(n): by[typ[i]].append(i)
    for t,ix in by.items():
        per[t]={'count':len(ix),'out_edges':sum(len(deps[i]) for i in ix),'in_edges':sum(indeg[i] for i in ix),
                'outdeg':pct([len(deps[i]) for i in ix]),'indeg':pct([indeg[i] for i in ix]),
                'one_parent_share':sum(1 for i in ix if indeg[i]==1)/len(ix),
                'depth':pct([depth[i] for i in ix]),'size':pct([size[i] for i in ix]),'size_sum':sum(size[i] for i in ix)}
    out['types']=per
    et=collections.Counter()
    for i in range(n):
        for d in deps[i]: et[(typ[i],typ[d])]+=1
    out['edge_types']={f"{a}>{b}":c for (a,b),c in et.most_common()}
    if prev is not None:
        ch=[keys[i] not in prev or prev[keys[i]][3]!=g[keys[i]][3] for i in range(n)]
        new=sum(1 for k in keys if k not in prev)
        out['changed']={'total':sum(ch),'new_keys':new,'removed_keys':sum(1 for k in prev if k not in g),
                        'by_type':dict(collections.Counter(typ[i] for i in range(n) if ch[i]).most_common())}
        a=collections.Counter(); b=collections.Counter()
        for i in range(n):
            for d in deps[i]:
                if ch[d]:
                    a[(typ[i],typ[d])]+=1
                    if ch[i]: b[(typ[i],typ[d])]+=1
        out['change_prob']={f"{p}>{c}":{'child_changed_edges':a[(p,c)],'parent_changed':b[(p,c)],'p':b[(p,c)]/a[(p,c)]} for (p,c) in sorted(a,key=lambda x:-a[x])}
    return out
def text(o):
    L=[]
    L.append(f"keys={o['keys']} edges={o['edges']} roots={o['roots']} leaves={o['leaves']} overridden={o['overridden']} lookup-flag={o['lookup_flag']} dangling={o['dangling_edges']}")
    L.append(f"depth(max chain)={o['depth_max']} one-parent share={o['one_parent_share']:.3f} mean out-degree={o['outdeg_mean']:.2f} value bytes={o['value_bytes_total']}")
    L.append(f"out-degree p50/p90/p99/max={list(o['outdeg'].values())} in-degree={list(o['indeg'].values())} size={list(o['value_size'].values())}")
    L.append(f"out-degree hist {o['outdeg_hist']}"); L.append(f"in-degree  hist {o['indeg_hist']}")
    L.append(f"{'type':42s} {'count':>7s} {'out_e':>8s} {'in_e':>8s} {'1par':>5s}  outdeg p50/p90/max   indeg p50/p90/max    depth p50/max  size p50/p90/max")
    for t,p in sorted(o['types'].items(), key=lambda x:-x[1]['count']):
        L.append(f"{t:42s} {p['count']:7d} {p['out_edges']:8d} {p['in_edges']:8d} {p['one_parent_share']:5.2f}  {p['outdeg']['50']:5d}/{p['outdeg']['90']:5d}/{p['outdeg']['100']:6d}  {p['indeg']['50']:5d}/{p['indeg']['90']:5d}/{p['indeg']['100']:6d}  {p['depth']['50']:4d}/{p['depth']['100']:4d}  {p['size']['50']:6d}/{p['size']['90']:7d}/{p['size']['100']:8d}")
    L.append("top edge types (parent>child count):")
    for k,c in list(o['edge_types'].items())[:40]: L.append(f"  {k:70s} {c}")
    if 'changed' in o:
        c=o['changed']; L.append(f"changed keys={c['total']} (new {c['new_keys']}, removed {c['removed_keys']}) by type: {c['by_type']}")
        L.append("P(parent changed | child changed) per edge type:")
        for k,v in o['change_prob'].items(): L.append(f"  {k:70s} {v['parent_changed']:6d}/{v['child_changed_edges']:6d} = {v['p']:.3f}")
    return '\n'.join(L)
if __name__=='__main__':
    a=[x for x in sys.argv[1:] if not x.startswith('--')]; js=None
    if '--json' in sys.argv: js=sys.argv[sys.argv.index('--json')+1]; a=[x for x in a if x!=js]
    g=load(a[0]); prev=load(a[1]) if len(a)>1 else None
    o=stats(g,prev)
    if js: json.dump(o,open(js,'w'),indent=1)
    print(text(o))
