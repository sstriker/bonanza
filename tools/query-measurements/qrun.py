#!/usr/bin/env python3
"""MEASUREMENT ONLY. Run one bonanza_bazel command against the demo cluster and record measurements.

usage: qrun.py <outdir> <name> <bonanza_bazel> <workspace> <command> [args...]

Records: wall time, time to first stdout line, stdout line count, exit code,
CPU time (utime+stime, from /proc) per cluster process before/after,
Prometheus metrics of the builder, frontend and shards before/after,
the peak of the builder's heap during the run (sampled from its metrics),
and the builder's MEASUREMENT ONLY log lines written during the run.
Appends a JSON line to <outdir>/runs.jsonl.

Environment: QM_DIR (default /home/user/qm) holds cluster.log.
"""
import json, os, resource, subprocess, sys, threading, time, urllib.request, glob, re

out, name, bz, ws, cmd = sys.argv[1:6]
extra = sys.argv[6:]
QM = os.environ.get('QM_DIR', '/home/user/qm')
S = '/root/bonanza_demo'
K = os.path.join(os.path.dirname(os.path.abspath(__file__)), '../../deployments/demo')
flags = [
    f'--remote_cache=unix://{S}/bonanza_storage_frontend.sock',
    f'--remote_executor=unix://{S}/bonanza_scheduler_clients.sock',
    '--remote_encryption_seed=3njt9k7EEh+PgsV5Y14XNtJfSTQrWcdiYBdEvJCuN1s=',
    '--remote_executor_builder_pkix_public_key=MCowBQYDK2VuAyEAE+onXE9lGj+1ykKMdYJ7ORbbGvDg6mXwX9H90afmdDI=',
    '--remote_executor_fetcher_pkix_public_key=MCowBQYDK2VuAyEA4TFZl07r2DStbhdLuI3C6zU36syOXo0K9WXFOthelW4=',
    f'--remote_executor_client_private_key={K}/bonanza_bazel.key.pem',
    f'--remote_executor_client_certificate_chain={K}/bonanza_bazel.cert.pem',
    '--repo_platform_exec_pkix_public_key=MCowBQYDK2VuAyEAM6QayAzb9lMiEsUBmrMV3ICThaM5NLGv0QnyC3H9hWw=',
    '--repo_platform_os_arch=amd64', '--repo_platform_os_name=linux',
    '--repo_env=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin',
    '--repo_env=HTTPS_PROXY=' + os.environ.get('HTTPS_PROXY', ''),
    '--repo_env=GIT_SSL_CAINFO=/root/.ccr/ca-bundle.crt',
    '--color=no',
]
PORTS = {'builder': 9980, 'frontend': 9981, 'shard0': 9990, 'shard1': 9991, 'shard2': 9992, 'shard3': 9993}
TICK = os.sysconf('SC_CLK_TCK')
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def procs():
    """CPU seconds per cluster process name (summed over instances), incl. reaped children."""
    r = {}
    for p in glob.glob('/proc/[0-9]*'):
        try:
            exe = os.readlink(p + '/exe')
            st = open(p + '/stat').read().rsplit(')', 1)[1].split()
        except OSError:
            continue
        b = os.path.basename(exe)
        if not (b.startswith('bonanza_') or b == 'bb_runner'):
            continue
        if b == 'bonanza_bazel':
            continue
        if b == 'bonanza_storage_shard':
            try:
                env = open(p + '/environ', 'rb').read().split(b'\0')
                sh = [e for e in env if e.startswith(b'SHARD=')]
                b = 'shard' + sh[0][6:].decode()
            except Exception:
                pass
        r[b] = r.get(b, 0) + sum(int(x) for x in st[11:15]) / TICK
    return r


def metrics(tag):
    for n, port in PORTS.items():
        try:
            data = OPENER.open(f'http://127.0.0.1:{port}/metrics', timeout=30).read()
        except Exception as e:
            data = f'# error {e}\n'.encode()
        open(f'{out}/{name}.{tag}.{n}.prom', 'wb').write(data)


HEAP = re.compile(rb'^go_memstats_heap_alloc_bytes (\S+)$', re.M)


def builder_heap():
    try:
        m = HEAP.search(OPENER.open('http://127.0.0.1:9980/metrics', timeout=10).read())
        return float(m.group(1)) if m else None
    except Exception:
        return None


os.makedirs(out, exist_ok=True)
log_path = f'{QM}/cluster.log'
log_offset = os.path.getsize(log_path) if os.path.exists(log_path) else 0
metrics('before')
heap_start = builder_heap()
heap = {'peak': heap_start or 0, 'samples': 0}
stop = threading.Event()


def sample():
    while not stop.wait(0.25):
        h = builder_heap()
        if h is not None:
            heap['peak'] = max(heap['peak'], h)
            heap['samples'] += 1


th = threading.Thread(target=sample, daemon=True)
th.start()
c0 = procs()
argv = [bz, '--nohome_rc', cmd] + flags + extra  # ~/.bazelrc holds this sandbox's Bazel flags
start_ns = time.time_ns()
t0 = time.monotonic()
p = subprocess.Popen(argv, cwd=ws, stdout=subprocess.PIPE, stderr=open(f'{out}/{name}.stderr', 'wb'))
first = None
n = 0
with open(f'{out}/{name}.stdout', 'wb') as f:
    for line in p.stdout:
        if first is None:
            first = time.monotonic() - t0
        n += 1
        f.write(line)
rc = p.wait()
end_ns = time.time_ns()
ru = resource.getrusage(resource.RUSAGE_CHILDREN)
wall = time.monotonic() - t0
stop.set()
th.join()
time.sleep(3)  # let in-flight uploads settle before reading counters
c1 = procs()
metrics('after')
mlines = []
try:
    with open(log_path, 'rb') as f:
        f.seek(log_offset)
        mlines = [l.decode(errors='replace').rstrip() for l in f if b'MEASUREMENT ONLY' in l]
except OSError:
    pass
cpu = {k: round(c1.get(k, 0) - c0.get(k, 0), 2) for k in sorted(set(c0) | set(c1))}
rec = dict(name=name, cmd=cmd, args=extra, rc=rc, wall=round(wall, 2),
           first_line=None if first is None else round(first, 2), lines=n,
           cpu=cpu, client_cpu=round(ru.ru_utime + ru.ru_stime, 2),
           heap_start=heap_start, heap_peak=heap['peak'], heap_samples=heap['samples'],
           start_ns=start_ns, end_ns=end_ns, measurement_log=mlines,
           t=time.strftime('%FT%TZ', time.gmtime()))
open(f'{out}/runs.jsonl', 'a').write(json.dumps(rec) + '\n')
short = {k: v for k, v in rec.items() if k != 'measurement_log'}
print(json.dumps(short))
