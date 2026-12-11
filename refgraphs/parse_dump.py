#!/usr/bin/env python3
"""Parse `bazel dump --skyframe=deps` text (stock or patched 9.3.3) from stdin into a compact pickle.

usage: bazel dump --skyframe=deps | parse_dump.py out/<tag>.sky.pkl.gz
The pickle holds: names (list of canonical key names), fn (SkyFunction name per key), deps (list of int lists),
val (dict id -> {'changed','hash','eq','class','sha','len'} when the patched Bazel printed a Value line).
"""
import sys, re, gzip, pickle, collections
KEY=re.compile(r'^([A-Z][A-Z0-9_]*):')
def parse(stream):
    names=[]; idx={}; deps=[]; val={}; odd=0
    def nid(name):
        i=idx.get(name)
        if i is None:
            i=len(names); idx[name]=i; names.append(name); deps.append(None)
        return i
    cur=None
    for line in stream:
        line=line.rstrip('\n')
        if not line: continue
        if line.startswith('    '):
            if cur is None: odd+=1; continue
            deps[cur].append(nid(line[4:]))
        elif line.startswith('  Group ') or line.startswith('  ('): continue
        elif line.startswith('  Value:'):
            val[cur]=dict(f.split('=',1) for f in line[9:].split(' ') if '=' in f)
        elif KEY.match(line):
            cur=nid(line); deps[cur]=[]
        else: odd+=1
    return names,deps,val,odd
if __name__=='__main__':
    names,deps,val,odd=parse(sys.stdin)
    fn=[KEY.match(n).group(1) if KEY.match(n) else '?' for n in names]
    notdone=sum(1 for d in deps if d is None)
    deps=[d or [] for d in deps]
    pickle.dump(dict(names=names,fn=fn,deps=deps,val=val),gzip.open(sys.argv[1],'wb',compresslevel=3))
    c=collections.Counter(fn); e=collections.Counter()
    for i,d in enumerate(deps): e[fn[i]]+=len(d)
    print(f"nodes={len(names)} edges={sum(len(d) for d in deps)} referenced-but-not-dumped={notdone} unparsed-lines={odd} value-lines={len(val)}")
    try:
        for f,n in c.most_common(): print(f"{f}\t{n}\t{e[f]}")
    except BrokenPipeError: pass   # e.g. piped into head
