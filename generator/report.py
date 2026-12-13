#!/usr/bin/env python3
"""Markdown tables for graph-generator.md from out/validate_*.json and out/scale_*.json.
usage: report.py validate | scale <series> [...] | modes"""
import sys, os, json, glob, math, numpy as np
O = os.path.dirname(os.path.abspath(__file__)) + '/out/'
ORDER = ['bbs', 'bon', 'bazel', 'ic', 'selenium', 'envoy', 'envoy_full', 'llvm', 'llvm_full']
NAMES = {'bbs': 'bb-storage (rec.)', 'bon': 'Bonanza self-build (rec.)', 'bazel': 'Bazel (tr.)', 'ic': 'ic (tr.)', 'selenium': 'Selenium (tr.)',
         'envoy': 'Envoy analysis (tr.)', 'envoy_full': 'Envoy 6 libs, built (tr.)', 'llvm': 'LLVM clang analysis (tr.)', 'llvm_full': 'LLVM 2 libs, built (tr.)'}
fmt = lambda x: '{:,}'.format(int(round(x)))

def crit(r, name):
    return next(c for c in r['compare'] if c['criterion'] == name)

def cell(r, name, pct=True):
    c = crit(r, name); g = c['generated']
    s = '%s / %s' % (fmt(c['real']), ' , '.join(fmt(x) for x in g)) if c['real'] > 10 else '%.3f / %s' % (c['real'], ' , '.join('%.3f' % x for x in g))
    return s + (' (%+.0f%%)' % (100 * max((x - c['real']) / c['real'] for x in g) if abs(max(g, key=lambda x: abs(x - c['real'])) - c['real']) >= 0 else '') if pct and c['real'] else '') + ('' if c['ok'] else ' **FAIL**')

def worst(r, name):
    c = crit(r, name); return '%+.1f%%' % (100 * max(((x - c['real']) / c['real'] for x in c['generated']), key=abs)) + ('' if c['ok'] else ' FAIL')

def validate(tag=''):
    rows = []
    print('| project | keys | shared tier | edges re-drawn | shape checks passed | no-op stage 5 real / gen | no-op today | source edit stage 5 (median of 30) real / gen | source today | source stage 4 | BUILD stage 5 (Go only) | verdict |')
    print('|---|---|---|---|---|---|---|---|---|---|---|---|')
    for p in ORDER:
        f = O + 'validate_%s%s.json' % (p, tag)
        if not os.path.exists(f): continue
        r = json.load(open(f)); cs = r['compare']
        shape = [c for c in cs if not c['criterion'].startswith('F6')]
        b = (worst(r, 'F6 BUILD edit stage 5 (median)') if any(c['criterion'].startswith('F6 BUILD') for c in cs) else 'n/a')
        c5 = crit(r, 'F6 source edit stage 5 (median)')
        print('| %s | %s | %.0f%% | %.1f%% | %d/%d | %s / %s | %s | %s / %s (%s) | %s | %s | %s | %s |' % (
            NAMES[p], fmt(r['real']['stats']['keys']), 100 * r['tiers']['shared'] / r['tiers']['keys'], 100 * np.mean([g['edges_redrawn'] for g in r['gen']]),
            sum(c['ok'] for c in shape), len(shape), fmt(crit(r, 'F6 no-op stage 5')['real']), ', '.join(fmt(x) for x in crit(r, 'F6 no-op stage 5')['generated']),
            worst(r, 'F6 no-op today'), fmt(c5['real']), ', '.join(fmt(x) for x in c5['generated']), worst(r, 'F6 source edit stage 5 (median)'),
            worst(r, 'F6 source edit today (median)'), worst(r, 'F6 source edit stage 4 (median)'), b, 'PASS' if r['pass'] else 'FAIL: ' + ', '.join(c['criterion'] for c in cs if not c['ok'])))

def shape():
    print('| project | keys | edges real / gen | one-parent share | depth | out-degree p50/p90/p99 | in-degree p50/p90/p99 | duplicates dropped |')
    print('|---|---|---|---|---|---|---|---|')
    for p in ORDER:
        f = O + 'validate_%s.json' % p
        if not os.path.exists(f): continue
        r = json.load(open(f)); R = r['real']['stats']; G = r['gen'][0]['stats']
        d = lambda x: '/'.join(str(x[q]) for q in ('50', '90', '99'))
        print('| %s | %s | %s / %s | %.3f / %.3f | %d / %d | %s / %s | %s / %s | %s |' % (NAMES[p], fmt(R['keys']), fmt(R['edges']), fmt(G['edges']), R['one_parent_share'], G['one_parent_share'],
              R['depth'], G['depth'], d(R['outdeg']), d(G['outdeg']), d(R['indeg']), d(G['indeg']), fmt(r['gen'][0]['duplicate_edges_dropped'])))

def goclasses(tag=''):
    print('| project | rewire | BUILD median (mean) real / gen | .bzl rule file | .bzl macro | MODULE.bazel | unread | sim_final synthetic BUILD (range) real / gen |')
    print('|---|---|---|---|---|---|---|---|')
    for p in ('bbs', 'bon'):
        for t, lab in (('', 'dirs (default)'), ('_rewire_source', 'source'), ('_rewire_exec', 'exec'), ('_rewire_all', 'all')):
            f = O + 'validate_%s%s.json' % (p, t)
            if not os.path.exists(f): continue
            r = json.load(open(f)); R = r['real']['f6']; G = [g['f6'] for g in r['gen']]
            c = lambda k: '%s / %s' % (fmt(R[k]['stage 5 median']), ', '.join(fmt(g[k]['stage 5 median']) for g in G))
            rng_ = lambda L: '%s-%s' % (fmt(min(x['stage 5'] for x in L)), fmt(max(x['stage 5'] for x in L)))
            sb = '%s / %s' % (rng_(R['sim_build']['draws']), rng_(G[0]['sim_build']['draws']))
            print('| %s | %s | %s (%s / %s) | %s | %s | %s | %s | %s |' % (NAMES[p], lab, c('BUILD'), fmt(R['BUILD']['stage 5 mean']), ', '.join(fmt(g['BUILD']['stage 5 mean']) for g in G),
                  c('bzl'), c('bzl_macro'), c('MODULE'), c('unread'), sb))

def scale(series):
    rows = []
    for s in series: rows += json.load(open(O + 'scale_%s.json' % s))
    rows.sort(key=lambda r: (r['series'], r['mix'], r['keys']))
    print('| series | keys | edges | depth | one-parent | TargetAction | ConfiguredTarget | Package | no-op st.5 | source st.5 | BUILD st.5 median (high-mode draws) | .bzl rule | .bzl macro | MODULE | unread | no-op today | gen s | model s | Go RSS MB |')
    print('|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|')
    for r in rows:
        f = r['f6']; t = r['stats']['types']; st = r['stats']
        hi = sum(1 for d in f['BUILD']['draws'] if d['stage 5'] > 1.5 * f['BUILD']['stage 5 median']) if 'BUILD' in f else 0
        print('| %s%s | %s | %s | %d | %.3f | %s | %s | %s | %s | %s | %s (%d/%d) | %s | %s | %s | %s | %s | %.0f | %.0f | %s |' % (
            r['series'], ' mix %.2f' % r['mix'] if r['mix'] else '', fmt(r['keys']), fmt(st['edges']), st['depth'], st['one_parent_share'], fmt(t.get('TargetAction', 0)), fmt(t.get('ConfiguredTarget', 0)), fmt(t.get('Package', 0)),
            fmt(f['noop']['stage 5']), fmt(f['source']['stage 5 median']), fmt(f['BUILD']['stage 5 median']), hi, len(f['BUILD']['draws']), fmt(f['bzl']['stage 5 median']), fmt(f['bzl_macro']['stage 5 median']),
            fmt(f['MODULE']['stage 5 median']), fmt(f['unread']['stage 5 median']), fmt(f['noop']['today']), r['gen_seconds'], r['f6_seconds'], r.get('children_peak_rss_mb', '')))

def law(series, mix=0.0):
    """Fitted exponent b in lookups ~ keys^b between the smallest and largest size, per edit class, and against actions."""
    rows = sorted([r for s in series for r in json.load(open(O + 'scale_%s.json' % s)) if r['mix'] == mix], key=lambda r: r['keys'])
    if len(rows) < 2: return
    print('| series | class | lookups at %s keys | at %s keys | exponent vs keys | lookups per action, small / large |' % (fmt(rows[0]['keys']), fmt(rows[-1]['keys'])))
    print('|---|---|---|---|---|---|')
    a, b = rows[0], rows[-1]
    for cls, k in (('no-op', ('noop', 'stage 5')), ('source', ('source', 'stage 5 median')), ('BUILD', ('BUILD', 'stage 5 median')), ('.bzl rule', ('bzl', 'stage 5 median')),
                   ('.bzl macro', ('bzl_macro', 'stage 5 median')), ('MODULE', ('MODULE', 'stage 5 median')), ('unread', ('unread', 'stage 5 median')), ('no-op today', ('noop', 'today'))):
        x0 = a['f6'][k[0]][k[1]]; x1 = b['f6'][k[0]][k[1]]
        e = math.log(x1 / x0) / math.log(b['keys'] / a['keys'])
        A0 = a['stats']['types'].get('TargetAction', 1); A1 = b['stats']['types'].get('TargetAction', 1)
        print('| %s | %s | %s | %s | %.2f | %.1f / %.1f |' % (a['series'], cls, fmt(x0), fmt(x1), e, x0 / A0, x1 / A1))

if __name__ == '__main__':
    c = sys.argv[1]
    if c == 'validate': validate(sys.argv[2] if len(sys.argv) > 2 else '')
    elif c == 'shape': shape()
    elif c == 'goclasses': goclasses()
    elif c == 'scale': scale(sys.argv[2:])
    elif c == 'law': law(sys.argv[2:])
