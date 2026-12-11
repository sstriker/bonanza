exec(open('sim.py').read())
import time
root=roots[0]
isST=[t=='SourceTree' for t in typ]
narrow=[isST[k] and any(isST[d] for d in deps[k]) and all(isST[d] or lk[d] for d in deps[k]) for k in range(n)]
SRC=[isST[k] or lk[k] or ov[k] for k in range(n)]
def dirtyflag(F,ch):
    dy=[False]*n
    for k in topo:
        for d in deps[k]:
            if (d in ch) if F[d] else dy[d]:
                dy[k]=True; break
    return dy
def simulate(name, levels, local, ch, verbose=False, shallow=True):
    """levels: list of frontier flag lists, deepest first. After all levels miss: #92 graphlet scope, then value scope."""
    dys=[dirtyflag(F,ch) for F in levels]; seens=[set() for _ in levels]
    res=0; comp=0; loc=0; vis=set(); st=[root]; bytype=collections.Counter(); stage=collections.Counter()
    def push_cut(k,i):
        F=levels[i]; seen=seens[i]; s=[k]
        while s:
            x=s.pop()
            for d in deps[x]:
                if F[d]: st.append(d)
                elif d not in seen: seen.add(d); s.append(d)
    while st:
        k=st.pop()
        if k in vis or ov[k]: continue
        vis.add(k)
        if not deps[k]: continue
        if local[k]:
            loc+=1; st.extend(deps[k])
            if any(d in ch for d in deps[k]): comp+=1
            continue
        bytype[typ[k]]+=1
        res+=1; hit=False
        for i in range(len(levels)):
            res+=1; push_cut(k,i); stage[i]+=1
            if not dys[i][k]: hit=True; break
        if hit: continue
        if shallow:
            res+=1; st.extend(H[k]); stage['graphlet']+=1
            if not any(h in ch for h in H[k]): continue
        res+=1; st.extend(deps[k]); stage['value']+=1
        if any(d in ch for d in deps[k]): comp+=1
    r=f"{name:52s} resolves={res:7d} cached-keys-visited={sum(bytype.values()):6d} local={loc:5d} recomputed={comp:4d} stages={dict(stage)}"
    if verbose: r+="\n      "+str(bytype.most_common(7))
    return r
def T(*ts):
    s=set(ts); return [SRC[k] or typ[k] in s for k in range(n)]
if __name__=="__main__":
    none=[False]*n
    for nm,ch in (('NO-OP',set()),('EDIT',changed)):
        print('---',nm)
        print(simulate('today (#92 graphlet+value only)',[],none,ch))
        print(simulate('A src; SourceTree looked up',[SRC],none,ch))
        print(simulate('B src; narrowing local',[SRC],narrow,ch,verbose=True))
        for xs in (('Package',),('Package','TargetActionResult'),('Package','TargetActionResult','FileRoot'),('Package','TargetActionResult','ConfiguredTarget'),
                   ('Package','TargetActionResult','ConfiguredTarget','CompiledBzlFile','Target','FileRoot','TargetOutput')):
            print(simulate('C src + X='+'/'.join(xs)+'; narrowing local',[SRC,T(*xs)],narrow,ch,verbose=(nm=='EDIT')))
            print(simulate('C\' same, no #92 graphlet scope fallback',[SRC,T(*xs)],narrow,ch,shallow=False))
        print(simulate('D src + X=all types (direct deps)',[SRC,[True]*n],narrow,ch))
