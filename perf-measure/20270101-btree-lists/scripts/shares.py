# shares.py <binary> <profile>...: share of CPU samples per code path, by stack.
import subprocess, sys, re, collections
def dur(s):
    m=re.match(r'([\d.]+)(ms|us|s|mins|ns)$',s); return float(m[1])*{'ms':1e-3,'us':1e-6,'s':1,'mins':60,'ns':1e-9}[m[2]]
out=subprocess.run(['go','tool','pprof','-traces',*sys.argv[1:]],capture_output=True,text=True).stdout
stacks=[]; cur=None
for l in out.split('\n'):
    if l.startswith('-----'): cur=None; continue
    m=re.match(r'\s*([\d.]+(?:ms|us|s|mins|ns))\s{2,}(\S.*)$',l)
    if m and cur is None: cur=(dur(m[1]),[m[2]]); stacks.append(cur)
    elif cur is not None and l.strip(): cur[1].append(l.strip())
strip=lambda f: re.sub(r'\[(?:[^\[\]]|\[(?:[^\[\]]|\[[^\]]*\])*\])*\]','',f).replace(' (inline)','').replace(' (partial-inline)','').replace('bonanza.build/pkg/','')
VAL=re.compile(r'(encoding/protorecord\.(Validate|Parse|parse|\w*[vV]alidate)|View\.(validate|Parse)|\.Validate\w*$)')
PASS=re.compile(r'^(runtime|internal/|iter\.|slices\.|sync|encoding/protorecord\b|encoding/protorecord\.|proto/|model/core\.(Nested|NewMessage|Message|StaticAny|FlattenDecodable))')
BUILD=re.compile(r'core/btree\.(\(?\*?(prollyChunker|heightAwareBuilder|Builder|parentNode|objectCreating)|getLexico|MaybeMerge|Builder|newParentNode|newObjectCreating)')
ITER=re.compile(r'core/btree\.(allLeaves|AllLeaves|AllLeaf|CollectLeaf|Find|newNodeLeaf)')
GC=re.compile(r'runtime\.(gcBgMarkWorker|bgsweep|bgscavenge|gcMarkDone|gcStart)')
c=collections.Counter(); callers=collections.defaultdict(collections.Counter); tot=0; alloc=0
for v,fs in stacks:
    tot+=v; f=[strip(x) for x in fs]
    if any('runtime.mallocgc' in x for x in f): c['(malloc, any caller)']+=v
    if any(GC.match(x) for x in f): c['GC background']+=v; continue
    if any(x.startswith('encoding/protorecord') for x in f[:6]): c['(any protorecord code within 6 frames of leaf)']+=v
    k=None
    if any(VAL.search(x) for x in f): k='validation'
    elif any(BUILD.search(x) for x in f): k='btree building (inclusive: marshal, hash, encrypt, upload)'
    else:
        for x in f:
            if ITER.search(x): k='btree iteration/find'; break
            if not PASS.search(x): break
    if k:
        c[k]+=v
        if k!='btree building (inclusive: marshal, hash, encrypt, upload)' or not any('crypto' in x or 'siv' in x or 'Capture' in x for x in f): c['  of which affected paths (no crypto/upload)']+=v
        w=next((x for x in f if x.startswith(('model/','storage/','bazelclient','remoteworker','glob')) and not re.match(r'model/(core|parser|encoding)',x)),'?')
        callers[k][re.sub(r'(\.func\d+|-range\d+|\.\d+)+$','',w)]+=v
    if any('ComputeGlob' in x or 'pkg/glob' in x or x.startswith('glob.') for x in f): c['(Glob computation, inclusive)']+=v
print(f"total {tot:.2f} s")
for k,v in c.most_common(): print(f"  {100*v/tot:5.1f}%  {v:7.2f}s  {k}")
for k in callers:
    print(' callers of',k); [print(f"    {100*v/tot:5.2f}%  {w}") for w,v in callers[k].most_common(8)]
