exec(open('sim.py').read())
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
def mk(*groups):
    lv=[SRC]; acc=set()
    for gset in groups:
        acc|=set(gset); s=set(acc); lv.append([SRC[k] or typ[k] in s for k in range(n)])
    return lv
def simulate(name, levels, ch, local=narrow, l0=False, verbose=False):
    m=len(levels)-1
    cls=[next((i for i,F in enumerate(levels) if F[k]), m+1) for k in range(n)]
    cls[root]=0
    dys=[dirtyflag(F,ch) for F in levels]; seens=[set() for _ in levels]
    res=0; comp=0; loc=0; vis=set(); st=[root]; bytype=collections.Counter(); stage=collections.Counter(); writes=0
    if l0:
        res+=2
        if not ch: return f"{name:58s} resolves={res:7d} (whole-build entry hit)"
        writes+=1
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
            loc+=1; st.extend(deps[k]); continue
        bytype[typ[k]]+=1
        res+=1; hit=False
        for i in range(max(cls[k]-1,0), m+1):
            res+=1; push_cut(k,i); stage['L%d'%i]+=1
            if not dys[i][k]: hit=True; break
            writes+=1
        if hit: continue
        res+=1; st.extend(H[k]); stage['graphlet']+=1
        if not any(h in ch for h in H[k]): continue
        res+=1; st.extend(deps[k]); stage['value']+=1; writes+=2
        if any(d in ch for d in deps[k]): comp+=1
    r=f"{name:58s} resolves={res:7d} cached-keys-visited={sum(bytype.values()):6d} local={loc:5d} recomputed={comp:4d} new-entries={writes:5d} stages={dict(stage)}"
    if verbose: r+="\n      "+str(bytype.most_common(8))
    return r
def sizes(levels):
    m=len(levels)-1
    cls=[next((i for i,F in enumerate(levels) if F[k]), m+1) for k in range(n)]; cls[root]=0
    out=[]
    for i,F in enumerate(levels):
        fi={}
        for k in range(n):
            if F[k]: fi[k]=len(fi)
        D=[0]*n; tot=0; cnt=0; mx=0; rootsz=0
        for k in topo:
            b=0
            for d in deps[k]:
                b|= (1<<fi[d]) if F[d] else D[d]
            D[k]=b
            if deps[k] and not ov[k] and not narrow[k] and max(cls[k]-1,0)<=i:
                c=bin(b).count('1'); tot+=c; cnt+=1; mx=max(mx,c)
                if k==root: rootsz=c
        out.append(f"L{i}: entries={cnt} sum|cut|={tot} mean={tot/max(cnt,1):.1f} max={mx} root={rootsz}")
        del D
    return out
# synthetic BUILD edit: package of the action whose input root changed
tair=[k for k in changed if typ[k]=='TargetActionInputRoot'][0]
def nearest(k,t):
    s=[k]; seen=set()
    while s:
        x=s.pop()
        for d in deps[x]:
            if typ[d]==t: return d
            if d not in seen: seen.add(d); s.append(d)
par=collections.defaultdict(list)
for k in range(n):
    for d in deps[k]: par[d].append(k)
pkg=nearest(tair,'Package')
tg=[p for p in par[pkg] if typ[p]=='Target']
cts=[p for t in tg for p in par[t] if typ[p]=='ConfiguredTarget']
build_edit=set(changed)|{pkg}|set(tg)|set(cts)
if __name__=="__main__":
    print('synthetic BUILD edit: package with',len(tg),'targets,',len(cts),'configured targets; changed values',len(build_edit))
    cfgs=[('P2a [src | Package]',mk(('Package',))),
          ('P2b [src | Package,TargetActionResult]',mk(('Package','TargetActionResult'))),
          ('P2c [src | Package,CompiledBzlFile | CT,TAR]',mk(('Package','CompiledBzlFile'),('ConfiguredTarget','TargetActionResult'))),
          ('P2d [src | Package,CompiledBzlFile,TAR | CT]',mk(('Package','CompiledBzlFile','TargetActionResult'),('ConfiguredTarget',))),
          ('P2e [src | Package | Target,CT,TAR]',mk(('Package',),('Target','ConfiguredTarget','TargetActionResult')))]
    for nm,ch in (('NO-OP',set()),('SOURCE EDIT (recorded, 12 changed values)',changed),('BUILD EDIT (synthetic)',build_edit)):
        print('---',nm)
        print(simulate('today (#92)',[],ch,local=[False]*n) if False else '', end='')
        for cn,lv in cfgs:
            print(simulate(cn,lv,ch,verbose=(nm!='NO-OP')))
        print(simulate('P2b + whole-build entry',cfgs[1][1],ch,l0=True))
        print(simulate('P2b, SourceTree narrowing looked up, not local',cfgs[1][1],ch,local=[False]*n))
    for cn,lv in cfgs[:4]:
        print(cn); [print('   ',s) for s in sizes(lv)]
    L=set(); st=[root]
    while st:
        k=st.pop()
        if k in L or ov[k]: continue
        L.add(k); st.extend(H[k])
    print('sum |H| over looked-up keys (coverage refs)',sum(len(H[k]) for k in L),'keys',len(L))
