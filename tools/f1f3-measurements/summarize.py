#!/usr/bin/env python3
# MEASUREMENT ONLY. summarize.py <resultsdir>...: per step: wall, CPU per process (build window and incl. settle), resolves, tag writes, F1/F3 counters.
import sys, json, re, os
def load(p):
    m = {}
    if not os.path.exists(p): return m
    for l in open(p):
        if l.startswith('#') or ' ' not in l: continue
        k, v = l.rstrip().rsplit(' ', 1)
        try: m[k] = float(v)
        except ValueError: pass
    return m
def tot(m, pat): return sum(v for k, v in m.items() if re.search(pat, k))
C = [('resolves', 'builder', r'^grpc_client_handled_total\{.*grpc_method="ResolveTag"'),
     ('storage_state', 'builder', r'^grpc_client_handled_total\{.*grpc_method="GetStorageState"'),
     ('fe_tag_writes_to_shards', 'frontend', r'^grpc_client_handled_total\{.*grpc_method="UpdateTag"'),
     ('fe_resolves_to_shards', 'frontend', r'^grpc_client_handled_total\{.*grpc_method="ResolveTag"'),
     ('f1_index_hit', 'builder', r'^bonanza_evaluation_graphlet_hit_index_lookups_total\{.*outcome="Hit"'),
     ('f1_index_miss', 'builder', r'^bonanza_evaluation_graphlet_hit_index_lookups_total\{.*outcome="Miss"'),
     ('f3_cache', 'builder', r'^bonanza_tag_caching_resolver_resolves_total'),
     ('f3_background', 'builder', r'^bonanza_tag_caching_resolver_background_resolves_total')]
for d in sys.argv[1:]:
    runs = [json.loads(l) for l in open(f'{d}/runs.jsonl')]
    st = {j['name']: j for j in map(json.loads, open(f'{d}/settle.jsonl'))} if os.path.exists(f'{d}/settle.jsonl') else {}
    print(f'== {d}')
    prev_settled_cpu = None
    for r in runs:
        n = r['name']
        b = {p: load(f'{d}/{n}.before.{p}.prom') for p in ('builder', 'frontend')}
        a = {p: load(f'{d}/{n}.after.{p}.prom') for p in ('builder', 'frontend')}
        s = {p: load(f'{d}/{n}.settled.{p}.prom') for p in ('builder', 'frontend')}
        cpu = r['cpu']; shards = sum(v for k, v in cpu.items() if k.startswith('shard'))
        line = f"{n:6s} rc={r['rc']} wall={r['wall']:7.1f}s  CPU build: builder={cpu.get('bonanza_builder',0):.1f} frontend={cpu.get('bonanza_storage_frontend',0):.1f} shards={shards:.1f} worker={cpu.get('bonanza_worker',0)+cpu.get('bb_runner',0):.1f} fetcher={cpu.get('bonanza_fetcher',0):.1f}"
        print(line)
        out = []
        for name, p, pat in C:
            x, y, z = tot(b[p], pat), tot(a[p], pat), tot(s[p], pat)
            if y == 0 and z == 0: continue
            out.append(f"{name}={int(y-x)}" + (f"(+{int(z-y)} settle)" if s[p] and z != y else ""))
        if n in st:
            cs = st[n]['cpu_cumulative']
            if prev_settled_cpu is not None:
                dd = {k: cs.get(k,0)-prev_settled_cpu.get(k,0) for k in cs}
                out.append('CPU step+settle: builder=%.1f frontend=%.1f shards=%.1f' % (dd.get('bonanza_builder',0), dd.get('bonanza_storage_frontend',0), dd.get('bonanza_storage_shard',0)))
            prev_settled_cpu = cs
            out.append(f"settle={st[n]['settle_s']}s")
        print('       ' + ' '.join(out))
        tailp = f'{d}/{n}.stderr'
        if os.path.exists(tailp):
            ks = re.findall(r'🌍 (\d+)', open(tailp, errors='replace').read())
            print('       keys(completed, last progress line)=' + (ks[-1] if ks else 'n/a'))
