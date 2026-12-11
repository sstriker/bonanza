#!/usr/bin/env python3
# Per key type: count, median/mean record size, height>0 share, and for each (parent type -> dep type) edge
# how often the dep orders after the parent (i.e. is a nesting candidate under #92).
import sys, struct, collections, statistics
g={}
for line in open(sys.argv[1]):
    f=line.rstrip('\n').split(' ')
    raw=bytes.fromhex(f[4])
    size=struct.unpack('<I',raw[32:36])[0]&0xffffff; height=raw[35]; degree=struct.unpack('<H',raw[36:38])[0]; mtp=struct.unpack('<H',raw[38:40])[0]
    g[f[0]]=(f[1].replace('bonanza.model.analysis.','').replace('.Key',''),(height,mtp,degree,size,raw),f[5].split(',') if f[5] else [],f[3]=='1')
bytype=collections.defaultdict(list)
for t,s,d,o in g.values(): bytype[t].append((s[3],s[0],len(d)))
print("type count med_size mean_size share_height>0 mean_deps")
for t,v in sorted(bytype.items(), key=lambda kv:-len(kv[1]))[:22]:
    print(t,len(v),statistics.median(x[0] for x in v),round(statistics.mean(x[0] for x in v)),round(sum(1 for x in v if x[1]>0)/len(v),2),round(statistics.mean(x[2] for x in v),1))
edges=collections.Counter(); after=collections.Counter()
for t,s,d,o in g.values():
    for x in d:
        if x in g:
            dt,ds,_,do=g[x]; edges[(t,dt)]+=1
            if ds>s and not do: after[(t,dt)]+=1
print("\nparent -> dep : edges, dep orders after parent (nesting candidate)")
for e,n in edges.most_common(30): print(e[0],'->',e[1],n,after[e], round(after[e]/n,2))
print("total edges",sum(edges.values()),"candidates",sum(after.values()))
