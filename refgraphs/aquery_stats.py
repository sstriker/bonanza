#!/usr/bin/env python3
"""aquery_stats.py <aquery jsonproto (.json.gz)> [--json out.json]
The action graph from `bazel aquery --output=jsonproto`, measured the way ninja_stats.py measures a Ninja graph:
files and steps (actions), inputs per step (depsets expanded; split into declared headers and the rest),
consumers per file, one-consumer share, depth in steps, and per-mnemonic counts. C++ compile actions are split into
object compiles (.o/.pic.o output) and header parses (.processed output, from parse_headers/layering_check).
"""
import sys, gzip, json, collections
sys.path.insert(0, __import__('os').path.dirname(__import__('os').path.abspath(__file__)))
from graphstats import pct, hist

def main(p):
    a = json.load(gzip.open(p))
    pf = {x['id']: x for x in a.get('pathFragments', [])}
    pc = {}
    def path(i):
        if i in pc: return pc[i]
        s = []; j = i
        while j: x = pf[j]; s.append(x['label']); j = x.get('parentId')
        pc[i] = '/'.join(reversed(s)); return pc[i]
    art = {x['id']: path(x['pathFragmentId']) for x in a.get('artifacts', [])}
    ds = {x['id']: x for x in a.get('depSetOfFiles', [])}
    memo = {}
    def expand(d):
        if d in memo: return memo[d]
        out = set(ds[d].get('directArtifactIds', []))
        for t in ds[d].get('transitiveDepSetIds', []): out |= expand(t)
        memo[d] = frozenset(out); return memo[d]
    sys.setrecursionlimit(100000)
    acts = a.get('actions', []); producer = {}; ins = []
    for k, x in enumerate(acts):
        for o in x.get('outputIds', []): producer[o] = k
        s = set()
        for d in x.get('inputDepSetIds', []): s |= expand(d)
        ins.append(s)
    consumers = collections.Counter()
    for s in ins:
        for f in s: consumers[f] += 1
    files = set(art)
    deps = [{producer[f] for f in s if f in producer} for s in ins]
    depth = [0] * len(acts); seen = [0] * len(acts)
    for r in range(len(acts)):
        if seen[r]: continue
        seen[r] = 1; st = [(r, iter(deps[r]))]
        while st:
            k, it = st[-1]
            for d in it:
                if not seen[d]: seen[d] = 1; st.append((d, iter(deps[d]))); break
            else: depth[k] = 1 + max((depth[d] for d in deps[k]), default=0); st.pop()
    def kind(k):
        m = acts[k].get('mnemonic', '?')
        if m == 'CppCompile':
            outs = [art[o] for o in acts[k].get('outputIds', [])]
            return 'CppCompile(object)' if any(o.endswith('.o') for o in outs) else 'CppCompile(header parse)' if any('.processed' in o for o in outs) else 'CppCompile(other)'
        return m
    kinds = collections.Counter(kind(k) for k in range(len(acts)))
    hdr = lambda f: art[f].endswith(('.h', '.hpp', '.inc', '.def', '.td', '.hh', '.inl', '.gen'))
    n_in = [len(s) for s in ins]; n_in_nohdr = [sum(1 for f in s if not hdr(f)) for s in ins]
    src = [f for f in files if f not in producer]
    obj = [k for k in range(len(acts)) if kind(k) == 'CppCompile(object)']
    return {'files': len(files), 'source_files': len(src), 'generated_files': len(files) - len(src), 'steps': len(acts),
            'input_edges': sum(n_in), 'input_edges_without_headers': sum(n_in_nohdr), 'output_edges': sum(len(x.get('outputIds', [])) for x in acts),
            'depth_steps_max': max(depth, default=0),
            'inputs_per_step': pct(n_in), 'inputs_per_step_without_headers': pct(n_in_nohdr), 'inputs_per_step_hist': hist(n_in),
            'declared_headers_per_object_compile': pct([sum(1 for f in ins[k] if hdr(f)) for k in obj]),
            'declared_headers_per_object_compile_mean': sum(sum(1 for f in ins[k] if hdr(f)) for k in obj) / max(1, len(obj)),
            'consumers_per_file': pct([consumers[f] for f in files]), 'consumers_hist': hist([consumers[f] for f in files]),
            'one_consumer_share': sum(1 for f in files if consumers[f] == 1) / max(1, len(files)),
            'kinds': dict(kinds.most_common())}

if __name__ == '__main__':
    o = main(sys.argv[1])
    if '--json' in sys.argv: json.dump(o, open(sys.argv[sys.argv.index('--json') + 1], 'w'), indent=1)
    print(json.dumps(o, indent=1))
