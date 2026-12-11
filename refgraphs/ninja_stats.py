#!/usr/bin/env python3
"""ninja_stats.py <ninja -t graph output (.dot or .dot.gz)> [--deps <ninja -t deps output>] [--json out.json]
Shape statistics of a Ninja build graph, for comparison with the Bazel overlay of the same tree.

`ninja -t graph <target>` prints files as boxes and build statements either as an ellipse node (several inputs or
outputs) or as a labelled file->file edge (one input, one output). Both become one build step here, so the graph is
bipartite: file -> step (input; dotted = order-only), step -> file (output).
Reported: files, steps, per-rule counts, input edges per step, consumers per file (one-parent share = files read by
exactly one step), depth (longest file->step->file chain, counted in steps), and with --deps the discovered header
dependencies per object from the deps log (`ninja -t deps`, exists only for objects that were built).
"""
import sys, re, gzip, json, collections
sys.path.insert(0, __import__('os').path.dirname(__import__('os').path.abspath(__file__)))
from graphstats import pct, hist
NODE = re.compile(r'^"(0x[0-9a-f]+)" \[label="(.*?)"(, shape=ellipse)?\]$')
EDGE = re.compile(r'^"(0x[0-9a-f]+)" -> "(0x[0-9a-f]+)"(?: \[(.*)\])?$')

def load(p):
    f = gzip.open(p, 'rt') if p.endswith('.gz') else open(p)
    label = {}; step = {}; e = []
    for l in f:
        l = l.rstrip('\n'); m = NODE.match(l)
        if m:
            label[m.group(1)] = m.group(2)
            if m.group(3): step[m.group(1)] = m.group(2)
            continue
        m = EDGE.match(l)
        if m: e.append((m.group(1), m.group(2), m.group(3) or ''))
    # steps: ellipse nodes plus one per labelled direct edge
    ins = collections.defaultdict(set); oo = collections.defaultdict(set); outs = collections.defaultdict(set); rule = {}
    for a, b, attr in e:
        if b in step: (oo if 'dotted' in attr else ins)[b].add(a)
        elif a in step: outs[a].add(b)
        else:
            s = ('d', a, b); rule[s] = re.search(r'label=" ?([^"]*)"', attr).group(1).strip() if 'label=' in attr else '?'
            (oo if 'dotted' in attr else ins)[s].add(a); outs[s].add(b)
    for s, r in step.items(): rule[s] = r
    return label, rule, ins, oo, outs

def stats(label, rule, ins, oo, outs):
    files = set(label) - {s for s in rule if not isinstance(s, tuple)}
    steps = list(rule); producer = {}
    for s in steps:
        for f in outs[s]: producer[f] = s
    consumers = collections.Counter()
    for s in steps:
        for f in ins[s] | oo[s]: consumers[f] += 1
    phony = [s for s in steps if rule[s] == 'phony']
    # depth in steps: longest chain step <- file <- step ...
    def depths(sdeps):
        depth = {}
        for r in steps:
            if r in depth: continue
            st = [(r, iter(sdeps[r]))]; depth[r] = -1
            while st:
                k, it = st[-1]
                for d in it:
                    if d not in depth: depth[d] = -1; st.append((d, iter(sdeps[d]))); break
                else:
                    depth[k] = 1 + max((depth[d] for d in sdeps[k] if depth[d] >= 0), default=0); st.pop()
        return depth
    depth = depths({s: {producer[f] for f in ins[s] | oo[s] if f in producer} for s in steps})
    # without order-only edges and without counting phony steps (CMake chains phony targets through order-only deps)
    real = depths({s: {producer[f] for f in ins[s] if f in producer} for s in steps})
    def real_depth():
        dd = {}
        sd = {s: {producer[f] for f in ins[s] if f in producer} for s in steps}
        for s in sorted(steps, key=lambda s: real[s]):
            dd[s] = (0 if rule[s] == 'phony' else 1) + max((dd[d] for d in sd[s]), default=0)
        return dd
    src = [f for f in files if f not in producer]
    rc = collections.Counter(rule[s] for s in steps)
    def rkind(r):
        return 'phony' if r == 'phony' else 'CXX_COMPILER' if r.startswith('CXX_COMPILER') else 'C_COMPILER' if r.startswith('C_COMPILER') else \
               'STATIC_LIBRARY_LINKER' if 'STATIC_LIBRARY_LINKER' in r else 'EXECUTABLE_LINKER' if 'EXECUTABLE_LINKER' in r else \
               'SHARED_LIBRARY_LINKER' if 'SHARED_LIBRARY_LINKER' in r else 'CUSTOM_COMMAND' if r.startswith('CUSTOM_COMMAND') else r
    kinds = collections.Counter(rkind(rule[s]) for s in steps)
    nin = [len(ins[s]) for s in steps]
    return {'files': len(files), 'source_files': len(src), 'generated_files': len(files) - len(src), 'steps': len(steps),
            'steps_non_phony': len(steps) - len(phony),
            'input_edges': sum(nin), 'order_only_edges': sum(len(oo[s]) for s in steps), 'output_edges': sum(len(outs[s]) for s in steps),
            'depth_steps_max': max(depth.values(), default=0),
            'depth_steps_max_inputs_only_non_phony': max(real_depth().values(), default=0),
            'inputs_per_step': pct(nin), 'inputs_per_step_hist': hist(nin), 'inputs_per_step_mean': sum(nin) / max(1, len(steps)),
            'consumers_per_file': pct([consumers[f] for f in files]), 'consumers_hist': hist([consumers[f] for f in files]),
            'one_consumer_share': sum(1 for f in files if consumers[f] == 1) / max(1, len(files)),
            'rule_kinds': dict(kinds.most_common()), 'rules_distinct': len(rc),
            'depth_by_kind': {k: pct([depth[s] for s in steps if rkind(rule[s]) == k]) for k in kinds}}

def deps_stats(p):
    per = {}; cur = None
    for l in (gzip.open(p, 'rt') if p.endswith('.gz') else open(p)):
        if l and not l.startswith(' ') and ': #deps' in l:
            cur = l.split(':')[0]; per[cur] = 0
        elif l.startswith('    ') and cur: per[cur] += 1
    v = list(per.values()); hdr = collections.Counter()
    return {'objects_with_deps': len(per), 'deps_edges': sum(v), 'deps_per_object': pct(v), 'deps_per_object_mean': sum(v) / max(1, len(v))}

if __name__ == '__main__':
    o = stats(*load(sys.argv[1]))
    if '--deps' in sys.argv: o['deps_log'] = deps_stats(sys.argv[sys.argv.index('--deps') + 1])
    if '--json' in sys.argv: json.dump(o, open(sys.argv[sys.argv.index('--json') + 1], 'w'), indent=1)
    print(json.dumps(o, indent=1))
