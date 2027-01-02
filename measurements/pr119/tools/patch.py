import sys,re
w,v=sys.argv[1:]
p=w+"/cmd/bonanza_storage_shard/main.go"; s=open(p).read()
s=s.replace("\t\t\tlocalObjectStore.InvalidateLeases,\n","\t\t\tfunc() {\n\t\t\t\tlog.Print(\"MEASURE InvalidateLeases\")\n\t\t\t\tlocalObjectStore.InvalidateLeases()\n\t\t\t},\n",1)
s=s.replace('\t"context"\n\t"os"\n','\t"context"\n\t"log"\n\t"os"\n',1); assert s.count("MEASURE")==1 and '"log"' in s
open(p,"w").write(s)
p=w+"/pkg/storage/tag/leaserenewing/resolver.go"; s=open(p).read()
pat=r'(\t\tcase object\.UploadObject(Incomplete|Missing)\[TLease\]:\n(?:\t\t\t//.*\n)*)(\t\t\tr\.(?:retryObjectLocked|finalizeObjectLocked)\(o, (?:nil, )?status\.Errorf\()'
s,n=re.subn(pat,lambda m:m[1]+'\t\t\tlog.Print("MEASURE RenewRejected'+m[2]+'")\n'+m[3],s); print(n); assert n==2
if v=="p": s=s.replace('\to.retried = true\n','\to.retried = true\n\tlog.Print("MEASURE RenewRetry")\n',1)
s=s.replace('\t"context"\n','\t"context"\n\t"log"\n',1) if '"log"' not in s else s
open(p,"w").write(s)
