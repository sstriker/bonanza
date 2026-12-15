#!/usr/bin/env python3
"""MEASUREMENT ONLY. buildgate.py <gatedir> <control> <candidate>: the build gate of docs/query-design.md §9 for
two trees of gate6.sh (runs <tree>.1, .2, .3, phase C). Wall and CPU per process: candidate median at most control
median x 1.05 + 1 (cold: x 1.10). Keys, resolves and tag writes: medians within 0.5%."""
import json, os, statistics, subprocess, sys, glob

G, CTL, CAND = sys.argv[1:4]
D = os.path.dirname(os.path.abspath(__file__))


def load(t):
    out = []
    for d in sorted(glob.glob(f'{G}/{t}.[0-9]')):
        if not os.path.exists(f'{d}/runs.jsonl'):
            continue
        subprocess.run([sys.executable, f'{D}/analyze.py', d], stdout=subprocess.DEVNULL, check=True)
        out.append({o['name']: o for o in json.load(open(f'{d}/summary.json'))})
    return out


ctl, cand = load(CTL), load(CAND)
groups = {'builder': ['bonanza_builder'], 'frontend': ['bonanza_storage_frontend'],
          'shards': ['shard0', 'shard1', 'shard2', 'shard3', 'shard0b', 'shard1b', 'shard2b', 'shard3b'],
          'worker+runner': ['bonanza_worker', 'bb_runner']}
metrics = {'wall': lambda o: o['wall']}
for g, ps in groups.items():
    metrics[g + ' CPU'] = (lambda ps: lambda o: sum(o['cpu'].get(p, 0) for p in ps))(ps)
counts = {'keys': lambda o: o['keys_created'], 'resolves': lambda o: o['resolve_tag'], 'tag writes': lambda o: o['tags_written']}
print(f'| {CAND} vs {CTL} | candidate | control | limit | result |')
print('|---|---|---|---|---|')
fails = 0
for name in ['C.build.cold', 'C.build.noop', 'C.build.edit']:
    f = 1.10 if name.endswith('cold') else 1.05
    for m, fn in list(metrics.items()) + list(counts.items()):
        a = [fn(r[name]) for r in cand if name in r]
        b = [fn(r[name]) for r in ctl if name in r]
        if not a or not b:
            continue
        ma, mb = statistics.median(a), statistics.median(b)
        if m in counts:
            lim = f'{mb * 0.995:.0f}..{mb * 1.005:.0f}'
            ok = abs(ma - mb) <= 0.005 * mb + 0.5
        else:
            lim = f'<= {mb * f + 1:.2f}'
            ok = ma <= mb * f + 1
        fails += not ok
        print(f'| {name} {m} (n={len(a)}/{len(b)}) | {ma:.2f} | {mb:.2f} | {lim} | {"PASS" if ok else "FAIL"} |')
print(f'\n{fails} failed')
