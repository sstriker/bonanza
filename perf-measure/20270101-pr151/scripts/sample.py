#!/usr/bin/env python3
# sample.py <builder pid> <output prefix> [prof]: samples the builder until <prefix>.stop exists; writes
# <prefix>.samples.tsv and <prefix>.peaks.json. With "prof", keeps the heap profile taken at the highest RSS-anon.
import sys,time,os,json,urllib.request
pid,out=sys.argv[1:3]; prof=len(sys.argv)>3
op=urllib.request.build_opener(urllib.request.ProxyHandler({}))
want={'go_memstats_heap_inuse_bytes':'heap_inuse','go_memstats_heap_alloc_bytes':'heap_alloc','go_memstats_next_gc_bytes':'next_gc','go_memstats_sys_bytes':'sys'}
peaks={}; last={}; t0=time.time(); best=0; n=0; lastprof=0
f=open(out+'.samples.tsv','w')
def status():
    d={}
    for l in open(f'/proc/{pid}/status'):
        k,_,v=l.partition(':')
        if k in('VmHWM','VmRSS','RssAnon'): d[k]=int(v.split()[0])*1024
    return d
while True:
    stop=os.path.exists(out+'.stop')
    try: s=status()
    except FileNotFoundError: peaks['builder_died']=1; break
    try:
        for l in op.open('http://127.0.0.1:9980/metrics',timeout=20).read().decode().split('\n'):
            k,_,v=l.partition(' ')
            if k in want: s[want[k]]=float(v)
            elif k.startswith('measure_'): s[k[8:]]=float(v)
    except Exception as e: s['err']=1; print('sample error',e,file=sys.stderr)
    if n==0: keys=sorted(s); f.write('t\t'+'\t'.join(keys)+'\n')
    f.write('%.1f\t'%(time.time()-t0)+'\t'.join('%.0f'%s.get(k,-1) for k in keys)+'\n'); f.flush()
    for k,v in s.items(): peaks[k]=max(peaks.get(k,0),v)
    last=s; n+=1
    if prof and s.get('next_gc',0)>best*1.02 and time.time()-lastprof>4:
        best=s['next_gc']; lastprof=time.time()
        open(out+'.heap.pb.gz','wb').write(op.open('http://127.0.0.1:9980/debug/pprof/heap',timeout=60).read()); peaks['profiled_at_next_gc']=best
    if stop: break
    time.sleep(0.5)
json.dump({'peaks':peaks,'last':last,'samples':n},open(out+'.peaks.json','w'),indent=1)
