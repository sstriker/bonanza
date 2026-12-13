import sys,collections; sys.path.insert(0,'.'); import glib, numpy as np
for nm in sys.argv[1:]:
    g=glib.load('lib/%s.npz'%nm); n=glib.n_of(g); V=g['vocab']; T={t:i for i,t in enumerate(V)}; typ=g['typ']; ip,ind=g['indptr'],g['indices']
    indeg=np.bincount(ind,minlength=n); roots=np.nonzero(indeg==0)[0]
    ST=T['SourceTree']; isST=typ==ST
    # ST deps of ModuleExtensionRepos
    mer=np.nonzero(typ==T.get('ModuleExtensionRepos',-1))[0]
    c=collections.Counter()
    for k in mer:
        for d in ind[ip[k]:ip[k+1]]:
            if isST[d]: c[d]+=1
    stdeps=lambda k:[d for d in ind[ip[k]:ip[k+1]] if isST[d]]
    cand=[(d,v,len(stdeps(d))) for d,v in c.most_common(5)]
    print(nm,'n',n,'roots',len(roots),V[typ[roots[0]]],'MER->ST',cand, 'MWLORD',(typ==T.get('ModuleWithLocalOverrideRootDirectory',-1)).sum(),'ov',g['ov'].sum(),'lk',g['lk'].sum())
    if 'recorded_changed' in g:
        ch=np.nonzero(g['recorded_changed'])[0]; print('   changed',[(V[typ[k]],len(stdeps(k)),k in c) for k in ch])
