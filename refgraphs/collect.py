#!/usr/bin/env python3
"""collect.py <corpus dir> <name> [<name> ...]
Markdown tables for docs/refgraph-envoy-llvm.md from corpus_analyze.py, skystats.py, skychurn.py and aquery_stats.py
output: per walk (out_<name> analysis-only, out_<name>_full full builds) the Skyframe and translated shape, the F6
model per commit, and the changed sets per commit. Everything printed is read from files; nothing is estimated here.
"""
import sys, os, json, glob, statistics
C = sys.argv[1]
def j(p):
    try: return json.load(open(p))
    except Exception: return None
def q(v, p): v = sorted(v); return v[min(len(v) - 1, int(len(v) * p))] if v else None
for name in sys.argv[2:]:
    for suf, label in (('', 'analysis only'), ('_full', 'full build')):
        O = f'{C}/out_{name}{suf}'
        if not os.path.isdir(O): continue
        rows = j(f'{O}/rows.json') or []
        steps = [l.split() for l in open(f'{O}/steps.txt')]
        s0 = steps[0][0]; sl = steps[-1][0]
        sky = j(f'{O}/stats/s00.sky.json'); aq = j(f'{O}/stats/s00.aquery.json')
        tr = j(f'{O}/tr/{s0}.stats.json')
        tgt = open(f'{O}/targets.txt').read().strip() if os.path.exists(f'{O}/targets.txt') else '(see corpus.sh call)'
        print(f'\n### {name}, {label}: `{O}`\n')
        print(f'targets: {tgt}; commits {steps[0][1][:12]} ({steps[0][2]}) .. {steps[-1][1][:12]} ({steps[-1][2]}), {len(steps) - 1} steps\n')
        if sky:
            print('| graph | nodes/keys | edges | one-parent | depth | out-deg p50/p90/p99/max | in-deg p50/p90/p99/max |')
            print('|---|---|---|---|---|---|---|')
            print(f"| Skyframe ({s0}) | {sky['nodes']:,} | {sky['edges']:,} | {sky['one_parent_share']:.3f} | {sky['depth_max']} | {'/'.join(str(x) for x in sky['outdeg'].values())} | {'/'.join(str(x) for x in sky['indeg'].values())} |")
            if tr:
                print(f"| translated ({s0}, lo) | {tr['keys']:,} | {tr['edges']:,} | {tr['one_parent_share']:.3f} | {tr['depth_max']} | {'/'.join(str(x) for x in tr['outdeg'].values())} | {'/'.join(str(x) for x in tr['indeg'].values())} |")
            print()
            top = list(sky['functions'].items())[:8]
            print('Skyframe nodes per function (top 8): ' + ', '.join(f'{f} {v["count"]:,}' for f, v in top) + '\n')
        if tr:
            print('Translated keys per type (top 12): ' + ', '.join(f'{t} {v["count"]:,}' for t, v in sorted(tr['types'].items(), key=lambda x: -x[1]['count'])[:12]) + '\n')
        if aq:
            print(f"aquery: {aq['steps']:,} actions, {aq['files']:,} artifacts, depth {aq['depth_steps_max']} actions; kinds " + ', '.join(f'{k} {v:,}' for k, v in list(aq['kinds'].items())[:8]) + '\n')
        if rows:
            print('| step | commit | class | files | Bazel built/changed (Skyframe) | keys changed (lo) | upper-only | new/removed | F6 stage 5 edit (lo/hi) | stage 4 edit | changed types (top) |')
            print('|---|---|---|---|---|---|---|---|---|---|---|')
            for r in rows[1:]:
                bc = sum(r.get('bazel_changed', {}).values())
                bb = sum(r.get('bazel_built', {}).values())
                e5 = f"{r.get('edit stage 5 lo', '')}/{r.get('edit stage 5 hi', '')}" if 'edit stage 5 lo' in r else '–'
                e4 = r.get('edit stage 4 lo', '–')
                ct = ', '.join(f'{k} {v}' for k, v in list((r.get('changed_by_type') or {}).items())[:4])
                print(f"| {r['step'][:3]} | {r['commit'][:9]} | {r['class']} | {r['files']} | {bb}/{bc} | {r.get('changed', '')} | {r.get('changed_upper_only', '')} | {r.get('new', '')}/{r.get('removed', '')} | {e5} | {e4} | {ct} |")
            no5 = [r['noop stage 5 lo'] for r in rows if 'noop stage 5 lo' in r]; no4 = [r['noop stage 4 lo'] for r in rows if 'noop stage 4 lo' in r]
            ed5 = [r['edit stage 5 lo'] for r in rows if 'edit stage 5 lo' in r]; ed5h = [r['edit stage 5 hi'] for r in rows if 'edit stage 5 hi' in r]
            print()
            if no5: print(f'F6 no-op (stage 5 / stage 4): {no5[0]:,} / {no4[0]:,} (identical across the {len(no5)} model runs: {len(set(no5)) == 1})')
            if ed5: print(f'F6 source edit, stage 5, {len(ed5)} real commits: lo min/median/max {min(ed5):,}/{int(statistics.median(ed5)):,}/{max(ed5):,}; hi max {max(ed5h):,}')
            cls = {}
            for r in rows[1:]: cls[r['class']] = cls.get(r['class'], 0) + 1
            print(f'commit classes: {cls}; commits with no translated key changed: {sum(1 for r in rows[1:] if not r.get("changed") and not r.get("new") and not r.get("removed"))}')
        sc = j(f'{O}/stats/skychurn_{"full" if suf else "analysis"}.json')
        if sc:
            print(f'\nSkyframe-level churn (skychurn.py): changed by digest per step ' + ', '.join(f"{x['step'][:3]}:{x['changed']}" for x in sc))
