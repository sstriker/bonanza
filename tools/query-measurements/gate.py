#!/usr/bin/env python3
"""MEASUREMENT ONLY. gate.py <gatedir> <step0dir>: evaluate the gate of step 1 (docs/query-design.md §9).

Reads <gatedir>/{control,cand}.<run>/ (written by variant.sh), runs analyze.py on each, and prints one row per
condition with the medians (times) or all runs (counts) of the candidate and the control, and PASS/FAIL.
"""
import json, os, re, statistics, subprocess, sys, glob

G, S0 = sys.argv[1], sys.argv[2]
D = os.path.dirname(os.path.abspath(__file__))


def load(v):
    out = {}
    for d in sorted(glob.glob(f'{G}/{v}.*')):
        if not os.path.exists(f'{d}/runs.jsonl'):
            continue
        subprocess.run([sys.executable, f'{D}/analyze.py', d], stdout=subprocess.DEVNULL, check=True)
        out[d.rsplit('.', 1)[1]] = {o['name']: o for o in json.load(open(f'{d}/summary.json'))}
    return out


ctl, cand = load('control'), load('cand')
runs = sorted(set(ctl) & set(cand))


def vals(v, name, f):
    return [f(v[r][name]) for r in sorted(v) if name in v[r]]


def med(xs):
    return round(statistics.median(xs), 2) if xs else None


wall = lambda o: o['wall']
keys = lambda o: o['keys_created']
res = lambda o: o['resolve_tag']
tags = lambda o: o['tags_written']
comps = lambda o: o['computations']
bcpu = lambda o: o['cpu'].get('bonanza_builder', 0)
rows = []


def cond(label, name, f, limit, agg='max'):
    c, k = vals(cand, name, f), vals(ctl, name, f)
    if not c:
        rows.append((label, '-', '-', str(limit), 'NOT RUN')); return
    x = med(c) if agg == 'median' else max(c)
    rows.append((label, f'{x} ({", ".join(str(round(v, 2)) for v in c)})', f'{med(k) if agg == "median" else max(k) if k else "-"}',
                 str(limit), 'PASS' if x <= limit else 'FAIL'))


cond('Q1 new query: keys', 'B.nq.q1', keys, 7000)
cond('Q1 new query: resolves', 'B.nq.q1', res, 14000)
cond('Q1 new query: wall s (median)', 'B.nq.q1', wall, 2.5, 'median')
cond('Q1 after the edit: keys', 'A.q1.edit', keys, 7200)
cond('Q1 after the edit: resolves', 'A.q1.edit', res, 14500)
cond('Q1 after the edit: wall s (median)', 'A.q1.edit', wall, 2.8, 'median')
cond('Q1 after the edit: tag writes', 'A.q1.edit', tags, 210)
cond('QU new query: keys', 'B.nq.qu', keys, 8300)
cond('QU new query: wall s (median)', 'B.nq.qu', wall, 3.5, 'median')
cond('Q3 new query: keys', 'B.nq.q3', keys, 7000)
cond('Q2 new query: wall s (median)', 'B.nq.q2', wall, 3.5, 'median')
cond('Q4 new query: keys', 'B.nq.q4', keys, 1060)
cond('Q1 after a build: ComputeValue calls', 'C.q1.after_build', comps, 2000)
cond('Q1 after a build: tag writes', 'C.q1.after_build', tags, 4500)
cond('Q1 after a build: wall s (median)', 'C.q1.after_build', wall, 5, 'median')
cond('Q1 cold: wall s (median)', 'A.q1.cold', wall, 144, 'median')
cond('Q1 cold: builder CPU s (median)', 'A.q1.cold', bcpu, 45.5, 'median')
cond('Q1 cold: tag writes', 'A.q1.cold', tags, 41904)
cond('Repeat: resolves', 'A.q1.repeat', res, 1)

# No Target and no TargetDirectDependencies key created by any query.
bad = []
for r in cand:
    for n, o in cand[r].items():
        if o['cmd'] == 'query':
            t = o['created_by_type'].get('Target', 0) + o['created_by_type'].get('TargetDirectDependencies', 0)
            if t:
                bad.append(f'{r}/{n}: {t}')
rows.append(('No Target/TargetDirectDependencies key from any query', ', '.join(bad) or 'none', '', '0', 'FAIL' if bad else 'PASS'))


# Q1 with implicit deps after QU without: tables computed only for packages not reached before.
def packages(path):
    s = set()
    for l in open(path):
        l = l.strip()
        if l:
            s.add(l.rsplit(':', 1)[0] if ':' in l.split('//', 1)[1] else l)
    return s


for r in sorted(cand):
    d = f'{G}/cand.{r}'
    if 'B.warm.q1' in cand[r]:
        expected = len(packages(f'{d}/B.warm.q1.stdout') - packages(f'{d}/B.warm.qu.stdout'))
        got = cand[r]['B.warm.q1']['computed_by_type'].get('PackageDependencies', 0)
        rows.append((f'Q1 (implicit) after QU (not): tables computed, run {r}', str(got), '', f'= {expected}', 'PASS' if got == expected else 'FAIL'))

# Correctness: identical output for every query, cycles included.
diffs, compared = [], 0
for r in runs:
    for n, o in cand[r].items():
        if o['cmd'] != 'query' or n not in ctl[r]:
            continue
        a, b = open(f'{G}/control.{r}/{n}.stdout', 'rb').read(), open(f'{G}/cand.{r}/{n}.stdout', 'rb').read()
        compared += 1
        if a != b or o['rc'] != ctl[r][n]['rc']:
            diffs.append(f'{r}/{n}')
rows.append((f'Identical output and exit code ({compared} query runs, cycles included)', ', '.join(diffs) or 'all equal', '', '', 'FAIL' if diffs else 'PASS'))
cyc = [f'{r}/{n}' for r in runs for n in cand[r] if n.startswith('B.cyc.') and cand[r][n]['rc'] != 0]
rows.append(('Cycle queries succeed', ', '.join(cyc) or 'all rc 0', '', '', 'FAIL' if cyc else 'PASS'))

# Build gate.
for n, f_t in (('C.build.cold', 1.10), ('C.build.edit', 1.05), ('C.build.noop', 1.05)):
    c, k = vals(cand, n, lambda o: o), vals(ctl, n, lambda o: o)
    if not c or not k:
        rows.append((f'build {n}', '-', '-', '', 'NOT RUN')); continue
    lim = lambda x: round(x * f_t + (0 if n == 'C.build.cold' else 1), 2)
    for lab, f in (('wall', wall), ('builder CPU', bcpu), ('frontend CPU', lambda o: o['cpu'].get('bonanza_storage_frontend', 0)),
                   ('shards CPU', lambda o: sum(v for kk, v in o['cpu'].items() if kk.startswith('shard'))),
                   ('worker+runner CPU', lambda o: o['cpu'].get('bonanza_worker', 0) + o['cpu'].get('bb_runner', 0))):
        x, y = med([f(o) for o in c]), med([f(o) for o in k])
        L = round(y * f_t + 1, 2) if n != 'C.build.cold' else round(y * f_t, 2)
        rows.append((f'{n} {lab} (median)', str(x), str(y), f'<= {L}', 'PASS' if x <= L else 'FAIL'))
    for lab, f in (('keys', keys), ('resolves', res), ('tag writes', tags)):
        x, y = med([f(o) for o in c]), med([f(o) for o in k])
        ok = abs(x - y) <= 0.005 * y if y else x == y
        rows.append((f'{n} {lab} (median)', str(x), str(y), 'within 0.5%', 'PASS' if ok else 'FAIL'))
    if n == 'C.build.noop':
        x = max(res(o) for o in c)
        rows.append(('build no-op: resolves', str(x), str(max(res(o) for o in k)), '1', 'PASS' if x == 1 else 'FAIL'))

print('| condition | candidate | control | threshold | result |\n|---|---|---|---|---|')
for r in rows:
    print('| ' + ' | '.join(r) + ' |')
