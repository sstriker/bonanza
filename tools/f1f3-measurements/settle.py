#!/usr/bin/env python3
# MEASUREMENT ONLY. settle.py <outdir> <name>: wait until the builder's ResolveTag counter is unchanged for 80 s (max 900 s),
# then record CPU per cluster process and metrics as <name>.settled.*; appends to settle.jsonl.
import sys, time, json, re, urllib.request, os
out, name = sys.argv[1:3]
O = urllib.request.build_opener(urllib.request.ProxyHandler({}))
def resolves():
    try: d = O.open('http://127.0.0.1:9980/metrics', timeout=20).read().decode()
    except Exception: return None
    return sum(float(l.rsplit(' ',1)[1]) for l in d.splitlines() if l.startswith('grpc_client_handled_total{') and 'ResolveTag' in l)
t0 = time.time(); last = resolves(); quiet = 0
while quiet < 80 and time.time() - t0 < 900:
    time.sleep(5); cur = resolves()
    if cur == last: quiet += 5
    else: quiet = 0; last = cur
PORTS = {'builder': 9980, 'frontend': 9981, 'fetcher': 9984, 'worker': 9983}
for n, p in PORTS.items():
    try: data = O.open(f'http://127.0.0.1:{p}/metrics', timeout=30).read()
    except Exception as e: data = f'# error {e}\n'.encode()
    open(f'{out}/{name}.settled.{n}.prom', 'wb').write(data)
import glob
TICK = os.sysconf('SC_CLK_TCK'); r = {}
for p in glob.glob('/proc/[0-9]*'):
    try:
        exe = os.readlink(p + '/exe'); st = open(p + '/stat').read().rsplit(')', 1)[1].split()
    except OSError: continue
    b = os.path.basename(exe)
    if not (b.startswith('bonanza_') or b == 'bb_runner') or b == 'bonanza_bazel': continue
    r[b] = r.get(b, 0) + sum(int(x) for x in st[11:15]) / TICK
open(f'{out}/settle.jsonl', 'a').write(json.dumps(dict(name=name, settle_s=round(time.time()-t0), cpu_cumulative=r)) + '\n')
print(name, 'settled after', round(time.time()-t0), 's')
