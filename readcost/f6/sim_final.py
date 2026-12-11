exec(open('sim.py').read())
root=roots[0]
isST=[t=='SourceTree' for t in typ]
narrow=[isST[k] and any(isST[d] for d in deps[k]) and all(isST[d] or lk[d] for d in deps[k]) for k in range(n)]
SRC=[isST[k] or lk[k] or ov[k] for k in range(n)]
par=collections.defaultdict(list)
for k in range(n):
    for d in deps[k]: par[d].append(k)
_fl={}
def flags(stop):
    stop=frozenset(stop)
    if stop not in _fl: _fl[stop]=[SRC[k] or typ[k] in stop for k in range(n)]
    return _fl[stop]
def dirtyflag(F,ch):
    dy=[False]*n
    for k in topo:
        for d in deps[k]:
            if (d in ch) if F[d] else dy[d]:
                dy[k]=True; break
    return dy
def simulate(name, entries, rootstops, ch, local=narrow, verbose=False, srcdeep=True):
    """entries: {type: [stopset,...]} coarse to fine. rootstops: list of stop sets for requested key."""
    allstops=[frozenset()]+[frozenset(s) for s in rootstops]+[frozenset(s) for v in entries.values() for s in v]
    dy={s:dirtyflag(flags(s),ch) for s in set(allstops)}; seens={s:set() for s in set(allstops)}
    res=0; comp=0; loc=0; vis=set(); st=[root]; bytype=collections.Counter(); stage=collections.Counter(); writes=0; rec=collections.Counter()
    def push_cut(k,s):
        F=flags(s); seen=seens[s]; q=[k]
        while q:
            x=q.pop()
            for d in deps[x]:
                if F[d]: st.append(d)
                elif d not in seen: seen.add(d); q.append(d)
    while st:
        k=st.pop()
        if k in vis or ov[k]: continue
        vis.add(k)
        if not deps[k]: continue
        if local[k]:
            loc+=1; st.extend(deps[k]); continue
        bytype[typ[k]]+=1
        res+=1; hit=False
        stops=rootstops if k==root else entries.get(typ[k],[])
        if SRC[k] and k!=root: stops=[()] if srcdeep else []
        for s in stops:
            s=frozenset(s); res+=1; push_cut(k,s); stage['deep']+=1
            if not dy[s][k]: hit=True; break
            writes+=1
        if hit: continue
        res+=1; st.extend(H[k]); stage['graphlet']+=1
        if not any(h in ch for h in H[k]): continue
        res+=1; st.extend(deps[k]); stage['value']+=1; writes+=2
        if any(d in ch for d in deps[k]): comp+=1; rec[typ[k]]+=1
    r=f"{name:44s} resolves={res:7d} cached-keys-visited={sum(bytype.values()):6d} local={loc:5d} recomputed={comp:5d} new-deep-entries={writes:5d} stages={dict(stage)}"
    if verbose: r+="\n      visited: "+str(bytype.most_common(9))
    return r
def sizes(entries, rootstops):
    out=[]; tot_all=0
    per=collections.defaultdict(list)
    for t,v in entries.items():
        for s in v: per[frozenset(s)].append(t)
    for s in set(list(per)+[frozenset(x) for x in rootstops]+[frozenset()]):
        F=flags(s); fi={}
        for k in range(n):
            if F[k]: fi[k]=len(fi)
        ts=set(per.get(s,[])); D=[0]*n; agg=collections.defaultdict(lambda:[0,0,0])
        for k in topo:
            b=0
            for d in deps[k]:
                b|= (1<<fi[d]) if F[d] else D[d]
            D[k]=b
            if not deps[k] or ov[k] or narrow[k]: continue
            lab=None
            if k==root and s in [frozenset(x) for x in rootstops]: lab='(root)'
            elif typ[k] in ts: lab=typ[k]
            elif SRC[k] and not s: lab='(cached source keys)'
            if lab:
                c=bin(b).count('1'); a=agg[lab]; a[0]+=1; a[1]+=c; a[2]=max(a[2],c)
        del D
        for lab,a in agg.items():
            out.append(f"   stop={{{','.join(sorted(s)) or 'src only'}}} {lab}: entries={a[0]} sum|cut|={a[1]} mean={a[1]/a[0]:.1f} max={a[2]}"); tot_all+=a[1]
    out.append(f"   total cut-list entries={tot_all}")
    return out
dsrc=dirtyflag(SRC,changed)
dp=[k for k in range(n) if typ[k]=='Package' and dsrc[k]]
print('src-dirty Packages in recorded edit:',len(dp))
def build_edit(pkg, alltargets):
    tg=[p for p in par[pkg] if typ[p]=='Target']
    if not alltargets:
        # the target with most configured-target parents
        tg=[max(tg,key=lambda t:sum(1 for p in par[t] if typ[p]=='ConfiguredTarget'))]
    cts=[p for t in tg for p in par[t] if typ[p]=='ConfiguredTarget']
    return set(changed)|{pkg}|set(tg)|set(cts), len(tg), len(cts)
if __name__=="__main__":
    import time
    R=('ModuleExtensionRepos','PackagesAtAndBelow','FilesInPackage')
    P=R+('Package','CompiledBzlFile')
    base={t:[()] for t in R}
    Q1=dict(entries=dict(base,**{'Package':[R],'CompiledBzlFile':[R],'TargetActionResult':[P+('TargetActionResult',)]}), rootstops=[(),P,P+('TargetActionResult',)])
    Q2=dict(entries=dict(base,**{'Package':[R],'CompiledBzlFile':[R],'ConfiguredTarget':[P,P+('ConfiguredTarget',)],'TargetActionResult':[P+('ConfiguredTarget','TargetActionResult')]}), rootstops=[(),P,P+('ConfiguredTarget','TargetActionResult')])
    Q2c=dict(entries=dict(base,**{'Package':[R],'CompiledBzlFile':[R],'ConfiguredTarget':[P],'TargetActionResult':[P+('ConfiguredTarget','TargetActionResult')]}), rootstops=[(),P,P+('ConfiguredTarget','TargetActionResult')])
    H0,N0=H,N
    def hn(name,types):
        fn='hn_'+name+'.pkl'
        if os.path.exists(fn): return pickle.load(open(fn,'rb'))
        ts=set(types); r=p92(64, lambda d: not (SRC[d] or typ[d] in ts)); pickle.dump(r,open(fn,'wb')); return r
    t0=time.time()
    H1,N1=hn('q1',P+('TargetActionResult',)); H2,N2=hn('q2',P+('TargetActionResult','ConfiguredTarget'))
    print('p92 variants',time.time()-t0)
    def stats(nm,Hx,Nx):
        L=set(); st=[root]
        while st:
            k=st.pop()
            if k in L or ov[k]: continue
            L.add(k); st.extend(Hx[k])
        print(f"  layout {nm}: top-down lookups without deep entries={len(L)} nested entries={sum(len(x) for x in Nx)} copyMB={sum(size[d] for x in Nx for d in x)/1e6:.0f} sum|H|={sum(len(Hx[k]) for k in L)}")
    stats('#92 as is',H0,N0); stats('frontier Q1 never nested',H1,N1); stats('frontier Q2 never nested',H2,N2)
    cand=sorted([k for k in range(n) if typ[k]=='Package'],key=lambda k:len(par[k]))
    scen=[('NO-OP / unread file changed (no whole-build entry)',set()),('SOURCE EDIT (recorded)',changed)]
    for pk in (cand[len(cand)//2],cand[int(len(cand)*.9)]):
      for allt in (False,True):
        ch,nt,nc=build_edit(pk,allt); scen.append((f'BUILD EDIT synthetic: 1 Package, {nt} Target, {nc} ConfiguredTarget values changed',ch))
    g_=globals(); no=[False]*n; Q0=dict(entries={}, rootstops=[()])
    for nm,ch in scen:
        print('---',nm)
        g_['H']=H0; print(simulate('today (#92 m=64)',{},[],ch,local=no,srcdeep=False))
        g_['H']=H2; print(simulate('stage 2: frontier never nested, no deep entries',{},[],ch,local=no,srcdeep=False))
        print(simulate('stage 3: + requested key at source cut',ch=ch,local=no,srcdeep=False,**Q0))
        g_['H']=H0; print(simulate('(stage 4 entries but frontier still nested as in #92)',ch=ch,**Q2c))
        g_['H']=H2; print(simulate('stage 4: + frontier deep entries (Q2c)',ch=ch,local=no,**Q2c))
        print(simulate('stage 5: + narrowing local (Q2c)',ch=ch,verbose=True,**Q2c))
