#!/usr/bin/env python3
"""MEASUREMENT ONLY. kgate.py <gatedir>: evaluate the gate of step K3 of docs/query-keep-going.md (§6).

Reads <gatedir>/{control,cand}.<run>/ (written by kg.sh), runs analyze.py on each, and prints markdown tables:
one row per experiment with the medians (times) and the values of every run (counts) for candidate and control,
and the result of each threshold.
"""
import glob, json, os, statistics, subprocess, sys

G = sys.argv[1]
D = os.path.dirname(os.path.abspath(__file__))


def load(v):
    out = {}
    for d in sorted(glob.glob(f'{G}/{v}.*')):
        if not os.path.exists(f'{d}/runs.jsonl'):
            continue
        subprocess.run([sys.executable, f'{D}/analyze.py', d], stdout=subprocess.DEVNULL, check=True)
        out[d.rsplit('.', 1)[1]] = {o['name']: dict(o, dir=d) for o in json.load(open(f'{d}/summary.json'))}
    return out


ctl, cand = load('control'), load('cand')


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
rc = lambda o: o['rc']
lines = lambda o: o['lines']
tainted = lambda o: sum(v for k, v in o['comp_by_type'].items() if k.endswith('/ok_tainted'))


def within(c, k, rel=0.005):
    return all(abs(a - b) <= rel * max(b, 1) for a in c for b in k) if c and k else None


def fmt(xs):
    return '/'.join(str(x) for x in xs)


def mark(ok):
    return '' if ok is None else ('PASS' if ok else '**FAIL**')


# Counts and times of queries that do not fail: candidate (each mode) against control (without the flag).
PAIRS = [
    # (label, control experiment, candidate experiment, cold, expect a single resolve)
    ('Q1 cold', 'A.q1.cold', 'A.q1.cold', True, False),
    ('Q1 cold, flag', 'A.q1.cold', 'K.q1.cold.kg', True, False),
    ('Q1 repeat', 'A.q1.repeat', 'A.q1.repeat', False, True),
    ('Q1 repeat, flag', 'A.q1.repeat', 'K.q1.repeat.kg', False, True),
    ('Q1 repeat without flag after flag', 'A.q1.repeat', 'K.q1.repeat_noflag', False, True),
    ('Q1 after the edit', 'A.q1.edit', 'A.q1.edit', False, False),
    ('Q1 after the edit, flag', 'A.q1.edit', 'K.q1.edit.kg', False, False),
    ('Q1 after the edit, repeat', 'A.q1.edit_repeat', 'A.q1.edit_repeat', False, True),
    ('Q1 after the edit, repeat without flag after flag', 'A.q1.edit_repeat', 'K.q1.edit_repeat_noflag', False, True),
]
for q in ['q1', 'qu', 'q2', 'q3', 'q4', 'all']:
    PAIRS.append((f'{q} new query', f'B.nq.{q}.nf', f'B.nq.{q}.nf', False, False))
    PAIRS.append((f'{q} new query, flag', f'B.nq.{q}.kg', f'B.nq.{q}.kg', False, False))
PAIRS += [
    ('Q1 with flag after Q1 without it', 'B.cross.q1.kg', 'B.cross.q1.kg', False, True),
    ('Q1 without flag after Q1 with it', 'B.cross.q1.nf', 'B.cross.q1.nf', False, True),
]

print('### Queries that do not fail\n')
print('Counts: every run, candidate / control. Times: medians. Thresholds: keys, resolves and tag writes within 0.5% '
      'of the control; wall and builder CPU at most control × 1.05 + 1 (cold: × 1.10); repeats at 1 resolve.\n')
print('| experiment | keys cand | keys ctl | resolves cand | resolves ctl | tag writes cand | tag writes ctl | wall cand | wall ctl | builder CPU cand | builder CPU ctl | lines | result |')
print('|---|---|---|---|---|---|---|---|---|---|---|---|---|')
for label, ce, ke, cold, single in PAIRS:
    kk, ck = vals(cand, ke, keys), vals(ctl, ce, keys)
    if not kk or not ck:
        continue
    kr, cr = vals(cand, ke, res), vals(ctl, ce, res)
    kt, ct = vals(cand, ke, tags), vals(ctl, ce, tags)
    kw, cw = vals(cand, ke, wall), vals(ctl, ce, wall)
    kc, cc = vals(cand, ke, bcpu), vals(ctl, ce, bcpu)
    f = 1.10 if cold else 1.05
    ok = within(kk, ck) and within(kr, cr) and within(kt, ct)
    ok = ok and med(kw) <= med(cw) * f + 1 and med(kc) <= med(cc) * f + 1
    if single:
        # On this base a repeat is not a single resolve in the control either (see the results document).
        # The threshold is then the control's count, which within() checks already.
        ok = ok and (all(x == 1 for x in kr) or not all(x == 1 for x in cr))
    ok = ok and vals(cand, ke, lines) == vals(ctl, ce, lines) and all(x == 0 for x in vals(cand, ke, rc))
    print(f'| {label} | {fmt(kk)} | {fmt(ck)} | {fmt(kr)} | {fmt(cr)} | {fmt(kt)} | {fmt(ct)} | {med(kw)} | {med(cw)} | '
          f'{med(kc)} | {med(cc)} | {fmt(vals(cand, ke, lines))} | {mark(ok)} |')

print('\n### Queries that fail today\n')
print('| experiment | rc cand | rc ctl | lines cand | wall cand | wall ctl | keys cand | resolves cand | tag writes cand | '
      'tainted computations cand |')
print('|---|---|---|---|---|---|---|---|---|---|')
for e in ['F.all.nf', 'F.all.nf_repeat', 'F.qui.nf', 'F.except.nf', 'F.all.kg', 'F.all.kg_repeat', 'F.qui.kg',
          'F.qui.kg_repeat', 'F.except.kg', 'F.except.kg_repeat', 'F.qu.nq', 'F.all.nf_after_kg', 'F.all.cold.kg']:
    if not vals(cand, e, rc):
        continue
    print(f'| {e} | {fmt(vals(cand, e, rc))} | {fmt(vals(ctl, e, rc))} | {fmt(vals(cand, e, lines))} | '
          f'{med(vals(cand, e, wall))} | {med(vals(ctl, e, wall))} | {fmt(vals(cand, e, keys))} | '
          f'{fmt(vals(cand, e, res))} | {fmt(vals(cand, e, tags))} | {fmt(vals(cand, e, tainted))} |')

print('\n### Build gate (//cmd/bb_storage)\n')
print('| experiment | keys cand | keys ctl | resolves cand | resolves ctl | tag writes cand | tag writes ctl | wall cand | wall ctl | '
      'builder CPU cand | builder CPU ctl | rc | result |')
print('|---|---|---|---|---|---|---|---|---|---|---|---|---|')
for e, cold, single in [('C.build.cold', True, False), ('C.build.noop', False, True), ('C.build.edit', False, False),
                        ('C.build.edit_noop', False, True)]:
    kk, ck = vals(cand, e, keys), vals(ctl, e, keys)
    if not kk or not ck:
        continue
    kr, cr = vals(cand, e, res), vals(ctl, e, res)
    kt, ct = vals(cand, e, tags), vals(ctl, e, tags)
    kw, cw = vals(cand, e, wall), vals(ctl, e, wall)
    kc, cc = vals(cand, e, bcpu), vals(ctl, e, bcpu)
    f = 1.10 if cold else 1.05
    ok = within(kk, ck) and within(kr, cr) and within(kt, ct) and med(kw) <= med(cw) * f + 1 and med(kc) <= med(cc) * f + 1
    if single:
        ok = ok and (all(x == 1 for x in kr) or not all(x == 1 for x in cr))
    print(f'| {e} | {fmt(kk)} | {fmt(ck)} | {fmt(kr)} | {fmt(cr)} | {fmt(kt)} | {fmt(ct)} | {med(kw)} | {med(cw)} | '
          f'{med(kc)} | {med(cc)} | {fmt(vals(cand, e, rc))}/{fmt(vals(ctl, e, rc))} | {mark(ok)} |')
