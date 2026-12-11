#!/usr/bin/env python3
"""corpus_analyze.py <name> <top label> [--models=K] [--workspace=<dir name>] [--suffix=_full] [--rec=<recording or profile>]
                  [--touch-repo=<canonical repo of the git tree>] [--no-touch]
Post-processing of corpus.sh output (corpus/out_<name>):
  per step: translate the dump twice into corpus/out_<name>/tr/
     lo  action results change only when an execution node says so; analysis-only dumps have none, so a source
         edit stops at the input roots of the actions that read the file (lower bound)
     hi  --assume-outputs-change: every action downstream of a changed input changes (upper bound)
     files touched by the commits so far are salted per commit (--touch), because analysis-only Bazel has no
     FILE node for source files
  shape statistics of the first and last step (graphstats.py)
  F6 model (run_model.py) for the first K source-only commits whose files are keys of the graph, lo and hi
  churn/<name>.jsonl.gz: per commit the changed/new/removed keys with type, repo and readable name
"""
import sys, os, subprocess, json, gzip, collections, re, shutil
R = '/home/user/bench92/refgraphs/'; sys.path.insert(0, R); from classify import kind
name, top = sys.argv[1], sys.argv[2]
K = int(next((a.split('=')[1] for a in sys.argv if a.startswith('--models=')), 3))
ws = next((a.split('=')[1] for a in sys.argv if a.startswith('--workspace=')), name)
SUF = next((a.split('=', 1)[1] for a in sys.argv if a.startswith('--suffix=')), '')        # e.g. _full (corpus_full.sh output)
REC = next((a.split('=', 1)[1] for a in sys.argv if a.startswith('--rec=')), '/home/user/bench92/graphs/bbs2/edit2.full.txt')   # recording or rec_profile.py output
TREPO = next((a.split('=', 1)[1] for a in sys.argv if a.startswith('--touch-repo=')), '')  # repository that holds the git tree's files ('' = main)
NOTOUCH = '--no-touch' in sys.argv   # full builds: FILE nodes carry real digests, so touched files are not salted
W = R + 'corpus/' + name; O = R + 'corpus/out_' + name + SUF; T = O + '/tr'; os.makedirs(T, exist_ok=True)
steps = []
for l in open(O + '/steps.txt'):
    s, c, d = l.split()
    if os.path.exists(f'{O}/{s}.sky.pkl.gz') and (not steps or steps[-1][0] != s): steps.append((s, c, d))
git = lambda *a: subprocess.run(['git', '-C', W] + list(a), capture_output=True, text=True).stdout
touch = {}; info = []
def load(p):
    g = {}
    for line in open(p):
        f = line.rstrip('\n').split(' ')
        g[f[0]] = (f[1].replace('bonanza.model.analysis.', '').replace('.Key', ''), f[4])
    return g
def repo_of(nm):
    t, _, ident = nm.partition('|')
    m = re.search(r'@@([^/|>]*)//', ident)
    if t == 'SourceTree': return ident.split('//')[0]
    if t in ('FileRoot', 'TargetOutput'): return ident.split('/')[1] if ident.startswith('external/') else ('' if not ident.startswith('bazel-out') else (ident.split('/external/')[1].split('/')[0] if '/external/' in ident else ''))
    return m.group(1) if m else ''
prev = None; models = 0; rows = []
churn = gzip.open(f'{R}churn/{name}{SUF}.jsonl.gz', 'wt')
for i, (s, c, d) in enumerate(steps):
    files = [f for f in git('diff', '--name-only', steps[i - 1][1], c).split('\n') if f] if i else []
    ks = collections.Counter(kind(f) for f in files)
    cls = 'base' if not i else 'dep' if ks['dep'] else 'bzl' if ks['bzl'] else 'BUILD' if ks['BUILD'] else 'src' if ks['src'] else 'doc/ci'
    for f in files: touch[f] = c[:12]
    tf = f'{T}/{s}.touch'; open(tf, 'w').write('' if NOTOUCH else ''.join(f'{TREPO + "//" if TREPO else ""}{f}\t{x}\n' for f, x in touch.items()))
    for v, extra in (('lo', []), ('hi', ['--assume-outputs-change'])):
        out = f'{T}/{s}.{v}.full.txt'
        if not os.path.exists(out) and not os.path.exists(out + '.gz'):
            r = subprocess.run(['python3', R + 'translate.py', f'{O}/{s}.sky.pkl.gz', f'{O}/aq_{s}.json.gz', REC, out, '--top=' + top, '--workspace=' + ws,
                                '--touch=' + tf, '--report', f'{T}/{s}.{v}.report.json'] + ([f'--names={T}/{s}.names.tsv.gz'] if v == 'lo' else []) + extra, capture_output=True, text=True)
            open(f'{T}/{s}.{v}.log', 'w').write(r.stdout[-3000:] + r.stderr[-3000:])
            if r.returncode: print(s, v, 'TRANSLATION FAILED', r.stderr[-400:]); sys.exit(1)
        elif not os.path.exists(out): subprocess.check_call(['gzip', '-dk', out + '.gz'])
    row = {'step': s, 'commit': c, 'date': d, 'class': cls, 'files': len(files)}
    bep = json.load(open(f'{O}/bep_{s}.json'))
    bm = next((x['buildMetrics'] for x in bep if 'buildMetrics' in x), {})
    row['skyframe_nodes'] = bm.get('buildGraphMetrics', {}).get('postInvocationSkyframeNodeCount')
    row['bazel_changed'] = {x['skyfunctionName']: int(x['count']) for x in bm.get('buildGraphMetrics', {}).get('changedValues', [])}
    row['bazel_built'] = {x['skyfunctionName']: int(x['count']) for x in bm.get('buildGraphMetrics', {}).get('builtValues', [])}
    if i in (0, len(steps) - 1) and not os.path.exists(f'{T}/{s}.stats.json'):
        open(f'{T}/{s}.stats.txt', 'w').write(subprocess.run(['python3', R + 'graphstats.py', f'{T}/{s}.lo.full.txt', '--json', f'{T}/{s}.stats.json'], capture_output=True, text=True).stdout)
    if i:
        ps = steps[i - 1][0]
        names = dict(l.rstrip('\n').split('\t', 1) for l in gzip.open(f'{T}/{s}.names.tsv.gz', 'rt'))
        pnames = dict(l.rstrip('\n').split('\t', 1) for l in gzip.open(f'{T}/{ps}.names.tsv.gz', 'rt'))
        g = load(f'{T}/{s}.lo.full.txt'); pg = load(f'{T}/{ps}.lo.full.txt'); gh = load(f'{T}/{s}.hi.full.txt'); pgh = load(f'{T}/{ps}.hi.full.txt')
        keys = []
        for k, v in g.items():
            st = 'n' if k not in pg else 'c' if pg[k][1] != v[1] else 'u' if (k in pgh and k in gh and pgh[k][1] != gh[k][1]) else None
            if st: keys.append([k, v[0], st, repo_of(names[k]), names[k]])
        keys += [[k, v[0], 'r', repo_of(pnames[k]), pnames[k]] for k, v in pg.items() if k not in g]
        cnt = collections.Counter(x[2] for x in keys)
        row.update(keys=len(g), changed=cnt['c'], new=cnt['n'], removed=cnt['r'], changed_upper_only=cnt['u'],
                   changed_by_type=dict(collections.Counter(x[1] for x in keys if x[2] == 'c').most_common(12)),
                   upper_by_type=dict(collections.Counter(x[1] for x in keys if x[2] == 'u').most_common(8)),
                   touched_in_graph=sum(1 for x in keys if x[1] == 'SourceTree' and x[2] == 'c'))
        churn.write(json.dumps({'project': name, 'step': s, 'commits': [{'hash': c, 'date': d, 'class': cls, 'files': files, 'subject': git('log', '-1', '--format=%s', c).strip()}],
                                'note': 'translated from Bazel analysis (no execution). status c: changed (lower bound), u: changed only if action outputs change (upper bound), n: new, r: removed. For BUILD/.bzl/dep commits c on Package, CompiledBzlFile and ConfiguredTarget means recomputed, not necessarily changed.',
                                'keys_total': len(g), 'keys': keys}) + '\n')
        if cls == 'src' and cnt['c'] + cnt['u'] > 0 and models < K:
            models += 1
            for v in ('lo', 'hi'):
                mo = f'{T}/{s}.{v}.model.txt'
                if not os.path.exists(mo):
                    r = subprocess.run(['python3', R + 'run_model.py', f'{T}/{s}.{v}.full.txt', f'{T}/{ps}.{v}.full.txt', f'{T}/model_wd'], capture_output=True, text=True)
                    open(mo, 'w').write(r.stdout + r.stderr[-3000:]); shutil.rmtree(f'{T}/model_wd', ignore_errors=True)
                sc = None
                for l in open(mo):
                    if l.startswith('--- '): sc = 'noop' if 'NO-OP' in l else 'edit' if 'SOURCE EDIT' in l else None
                    m = re.match(r'(today|stage 2|stage 4|stage 5)\b.*? resolves=\s*(\d+)', l)
                    if m and sc: row[f'{sc} {m.group(1)} {v}'] = int(m.group(2))
        del g, pg, gh, pgh
        if i >= 2:
            for v in ('lo', 'hi'):
                p = f'{T}/{steps[i-2][0]}.{v}.full.txt'
                if os.path.exists(p):
                    if not os.path.exists(p + '.gz'): subprocess.check_call(['gzip', '-1', p])
                    else: os.remove(p)
    rows.append(row); print(json.dumps({k: v for k, v in row.items() if k not in ('bazel_built',)})[:600], flush=True)
    json.dump(rows, open(f'{O}/rows.json', 'w'), indent=1)
churn.close()
