#!/usr/bin/env python3
"""MEASUREMENT ONLY. analyze.py <outdir> [names...]: per run, diff Prometheus counters before/after; print a table row per run.

Writes <outdir>/summary.json with, per run: keys created (total and per type), ComputeValue calls and restarts per type,
ResolveTag calls, tags written, objects written, CPU per process, peak builder heap above its start, and what the
builder's MEASUREMENT ONLY log lines report (deps search sizes; when QueryResult had its expansion).
"""
import json, re, sys, collections

O = sys.argv[1]
LINE = re.compile(r'^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{[^}]*\})?\s+(\S+)$')
DEPS = re.compile(r'deps search: (\d+) labels, (\d+) with dependencies, (\d+) edges, (\d+) levels, implicit deps: (\w+)')
QR = re.compile(r'QueryResult .*: (expansion available|done) at (\d+)')


def load(path):
    d = {}
    try:
        for l in open(path):
            m = LINE.match(l.strip())
            if m:
                d[(m.group(1), m.group(2) or '')] = float(m.group(3))
    except FileNotFoundError:
        pass
    return d


def diff(name, proc):
    a, b = load(f'{O}/{name}.before.{proc}.prom'), load(f'{O}/{name}.after.{proc}.prom')
    return {k: b[k] - a.get(k, 0) for k in b if b[k] - a.get(k, 0) != 0}


def lab(labels, key):
    m = re.search(key + r'="([^"]*)"', labels)
    return m.group(1) if m else None


def short(t):
    return t and re.sub(r'^bonanza\.model\.[a-z_]+\.', '', t).replace('.Key', '')


def summarize(rec):
    n = rec['name']
    out = dict(rec)
    bd = diff(n, 'builder')
    comp = collections.Counter(); compsec = collections.Counter(); created = collections.Counter()
    for (m, l), v in bd.items():
        t = short(lab(l, 'type'))
        if m == 'bonanza_evaluation_computations_total':
            comp[(t, lab(l, 'outcome'))] += v
        elif m == 'bonanza_evaluation_computation_seconds_total':
            compsec[(t, lab(l, 'outcome'))] += v
        elif m == 'bonanza_evaluation_keys_created_total':
            created[t] += v
    out['keys_created'] = int(sum(created.values()))
    out['computations'] = int(sum(comp.values()))
    out['restarts'] = int(sum(v for (t, o), v in comp.items() if o == 'missing_dependency'))
    out['qe_created'] = int(created['QueryExpansion'])
    out['qe_ok'] = int(comp[('QueryExpansion', 'ok')])
    out['qe_restarts'] = int(comp[('QueryExpansion', 'missing_dependency')])
    out['qe_seconds'] = round(sum(v for (t, o), v in compsec.items() if t == 'QueryExpansion'), 2)
    out['created_by_type'] = dict(sorted(((k, int(v)) for k, v in created.items()), key=lambda kv: -kv[1]))
    out['computed_by_type'] = dict(sorted(((k, int(v)) for (k, o), v in comp.items() if o == 'ok'), key=lambda kv: -kv[1]))
    out['comp_by_type'] = {f'{t}/{o}': int(v) for (t, o), v in comp.items()}
    out['compsec_by_type'] = {f'{t}': round(sum(v for (tt, o), v in compsec.items() if tt == t), 3) for t in created}
    fd = diff(n, 'frontend')
    g = collections.Counter()
    for (m, l), v in fd.items():
        if m == 'grpc_server_handled_total':
            g[f"{lab(l, 'grpc_method')}/{lab(l, 'grpc_code')}"] += v
    # Unary ResolveTag calls on the frontend, plus the operations sent by
    # the builder on ResolveTags streams (bases with streaming tags).
    streamed = sum(v for (m, l), v in bd.items() if m == 'bonanza_tag_grpc_stream_operations_sent_total' and lab(l, 'method') == 'ResolveTags')
    out['resolve_tag'] = int(g['ResolveTag/OK'] + g['ResolveTag/NotFound'] + streamed)
    out['resolve_tag_hit'] = int(g['ResolveTag/OK'])
    up = sum(v for (m, l), v in fd.items() if m == 'bonanza_object_uploader_contents_size_bytes_count')
    out['objects_written'] = int(up)
    tags = 0
    for s in range(4):
        sd = diff(n, f'shard{s}')
        tags += sum(v for (m, l), v in sd.items() if m == 'grpc_server_handled_total' and lab(l, 'grpc_method') == 'UpdateTag')
    # Operations sent by the frontend on UpdateTags streams go to both
    # replicas of the demo deployment; count them once.
    streamed = sum(v for (m, l), v in fd.items() if m == 'bonanza_tag_grpc_stream_operations_sent_total' and lab(l, 'method') == 'UpdateTags')
    out['tags_written'] = int(tags + streamed / 2)
    hs = rec.get('heap_start') or 0
    out['heap_peak_mb'] = round(((rec.get('heap_peak') or 0) - hs) / 1e6, 1)
    out['deps_searches'] = []
    out['deps_restarts'] = sum(1 for l in rec.get('measurement_log', []) if 'deps search restarts' in l or 'deps walk restarts' in l)
    out['deps_walks'] = [l.split('MEASUREMENT ONLY: ', 1)[1] for l in rec.get('measurement_log', []) if 'deps walk:' in l]
    bcpu = rec['cpu'].get('bonanza_builder', 0)
    out['qe_share_of_builder_cpu'] = round(out['qe_seconds'] / bcpu, 3) if bcpu else None
    times = {}
    for l in rec.get('measurement_log', []):
        m = DEPS.search(l)
        if m:
            out['deps_searches'].append(dict(N=int(m.group(1)), Nprime=int(m.group(2)), E=int(m.group(3)), levels=int(m.group(4)), implicit=m.group(5) == 'true'))
        m = QR.search(l)
        if m and m.group(1) not in times:
            times[m.group(1)] = int(m.group(2))
    if 'expansion available' in times:
        after = (rec['end_ns'] - times['expansion available']) / 1e9
        out['after_expansion_s'] = round(after, 2)
        out['after_expansion_share'] = round(after / rec['wall'], 3) if rec['wall'] else None
    return out


recs = [json.loads(l) for l in open(f'{O}/runs.jsonl')]
names = sys.argv[2:]
rows = [summarize(r) for r in recs if not names or r['name'] in names]
json.dump(rows, open(f'{O}/summary.json', 'w'), indent=1)
hdr = ('run', 'rc', 'wall', 'lines', 'builder', 'frontend', 'shards', 'worker+runner', 'keys', 'comps', 'restarts',
       'QE restarts', 'QE s', 'resolve', 'hit', 'obj w', 'tags w', 'heap MB', 'after exp s')
print('| ' + ' | '.join(hdr) + ' |')
print('|' + '---|' * len(hdr))
for o in rows:
    c = o['cpu']
    sh = sum(v for k, v in c.items() if k.startswith('shard'))
    print('| ' + ' | '.join(str(x) for x in (
        o['name'], o['rc'], o['wall'], o['lines'], c.get('bonanza_builder', 0), c.get('bonanza_storage_frontend', 0),
        round(sh, 1), round(c.get('bonanza_worker', 0) + c.get('bb_runner', 0), 1),
        o['keys_created'], o['computations'], o['restarts'], o['qe_restarts'], o['qe_seconds'],
        o['resolve_tag'], o['resolve_tag_hit'], o['objects_written'], o['tags_written'], o['heap_peak_mb'], o.get('after_expansion_s', ''))) + ' |')
