# cumulative seconds per edit by function, per variant
import subprocess,re,glob,sys
d={}
for v in ('M','B','Bp'):
    fs=sorted(glob.glob(f'out/globsprof-{v}-*/globs_edit*.pb.gz'))
    o=subprocess.run(['go','tool','pprof','-top','-cum','-nodefraction=0','-nodecount=100000','-unit=s',f'bin/{v}/demo',*fs],capture_output=True,text=True).stdout
    for l in o.split('\n'):
        m=re.match(r'\s*(-?[\d.]+)s?\s+\S+\s+\S+\s+(-?[\d.]+)s?\s+\S+\s+(.*)$',l)
        if m:
            n=re.sub(r'\[.*?\]+','',m[3]).replace('bonanza.build/pkg/','').replace(' (inline)','')
            d.setdefault(n,{}).setdefault(v,[0,0]); d[n][v][0]+=float(m[1]); d[n][v][1]+=float(m[2])
g=lambda n,v,i:d[n].get(v,[0,0])[i]/24*1000
for i,t in ((1,'CUM'),(0,'FLAT')):
    print('==',t,'ms per edit: M B B+; sorted by B-M')
    r=sorted(d,key=lambda n:g(n,'B',i)-g(n,'M',i))
    for n in r[::-1][:45]+['---']+r[:25]:
        print(n if n=='---' else f"{g(n,'M',i):8.0f}{g(n,'B',i):8.0f}{g(n,'Bp',i):8.0f}  {n[:130]}")
