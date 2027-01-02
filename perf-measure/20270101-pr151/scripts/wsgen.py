#!/usr/bin/env python3
"""MEASUREMENT ONLY. Workspace generator for step 7 of docs/query-design.md (§5.4).

usage: wsgen.py <generator dir> <template> <strata> <out dir> [--mix F] [--seed N]

Reads a template of the graph generator (<generator dir>/lib/<template>.h1000.lib.npz, branch
sstriker/20261213-graph-generator) and writes a workspace with one package per Package key and one
target per Target key, with the edges between targets that the template holds:

- Target graph. A ConfiguredTarget belongs to the Target it reads that the fewest ConfiguredTargets
  read (a ConfiguredTarget that reads two Targets reads its own and, for example, a platform). Its
  target depends on every Target that its VisibleTarget keys point to, directly or through a Select.
  Edges through TargetProviders alone are not followed: those include toolchain resolution, which a
  query does not follow (with them, the closure of bb-storage's top-level targets grows from 4,556 to
  10,904 labels, the Go SDK's file groups included).
- Tiers. The template's shared tier (gen.py) is written once under //x/; the project tier is written
  once per stratum under //s<k>/. A package that holds targets of both tiers is written in both places,
  each copy holding the targets of its tier.
- Coupling: with --mix F, a fraction F of the (source, dependency) pairs between project targets point
  to the copy of the dependency in the next stratum (cyclically). Default 0, as gen.py.
- Rules. A target with dependencies is a rule `n` (defined in //rules:defs.bzl, no actions) whose
  `deps` holds the dependencies. A target without dependencies is a source file, declared with
  exports_files() (the file itself is not written).
- Output: the workspace, and meta.json with the top-level targets of every stratum (the proj-tier
  targets the template's BuildResult depends on), the edit target (the stratum 0 copy of the rule that
  most rules of the top-level closure depend on) and sizes.
"""
import argparse, collections, json, os, sys

import numpy as np

ap = argparse.ArgumentParser()
ap.add_argument('gendir'); ap.add_argument('template'); ap.add_argument('strata', type=int); ap.add_argument('out')
ap.add_argument('--mix', type=float, default=0.0); ap.add_argument('--seed', type=int, default=1)
a = ap.parse_args()
sys.path.insert(0, a.gendir)
from glib import load  # noqa: E402

L = load(os.path.join(a.gendir, 'lib', a.template + '.h1000.lib.npz'))
V = L['vocab']; typ = L['typ']; T = {t: i for i, t in enumerate(V)}
ip = L['indptr'].tolist(); ix = L['indices'].tolist(); typl = typ.tolist()
TG, CT, VT, SEL, PK = (T[x] for x in ('Target', 'ConfiguredTarget', 'VisibleTarget', 'Select', 'Package'))
shared = L['shared']


def ch(k):
    return ix[ip[k]:ip[k + 1]]


targets = np.nonzero(typ == TG)[0].tolist()
pkg_of = {}
for t in targets:
    p = [d for d in ch(t) if typl[d] == PK]
    assert len(p) == 1, (t, p)
    pkg_of[t] = p[0]
ctpar = collections.Counter(d for c in np.nonzero(typ == CT)[0].tolist() for d in ch(c) if typl[d] == TG)
deps = collections.defaultdict(set)
for c in np.nonzero(typ == CT)[0].tolist():
    ts = [d for d in ch(c) if typl[d] == TG]
    if not ts:
        continue
    t = min(ts, key=lambda d: (ctpar[d], d))
    for d in ch(c):
        if typl[d] == VT:
            deps[t].update(e for e in ch(d) if typl[e] == TG)
        elif typl[d] == SEL:
            for e in ch(d):
                if typl[e] == VT:
                    deps[t].update(x for x in ch(e) if typl[x] == TG)
                elif typl[e] == TG:
                    deps[t].add(e)
for t in list(deps):
    deps[t].discard(t)
    if not deps[t]:
        del deps[t]

root = int(L['root'])
top = {d for d in ch(root) if typl[d] == TG}
for d in ch(root):
    if typl[d] == VT:
        top.update(e for e in ch(d) if typl[e] == TG)
top = sorted(t for t in top if not shared[t])

# Dense names: packages p<j>, rules t<i>, source files f<i>.
pkgs = sorted(set(pkg_of.values()))
pname = {p: 'p%d' % j for j, p in enumerate(pkgs)}
tname = {t: ('t%d' if t in deps else 'f%d') % i for i, t in enumerate(targets)}


def label(t, k):
    """Label of target t as seen from stratum k."""
    base = ('x' if shared[t] else 's%d' % k) + '/' + pname[pkg_of[t]]
    return '//%s:%s' % (base, tname[t])


rng = np.random.default_rng(a.seed)
# Coupled (source, dependency) pairs, drawn once for the template, so that every stratum has the same shape.
coupled = set()
if a.mix > 0 and a.strata > 1:
    for t, ds in deps.items():
        if shared[t]:
            continue
        for d in ds:
            if not shared[d] and rng.random() < a.mix:
                coupled.add((t, d))

# Closure of the top-level targets in one stratum: edit target and self-check numbers.
seen = set(top); fr = list(top); levels = 0
while fr:
    nf = []
    for t in fr:
        for d in deps.get(t, ()):
            if d not in seen:
                seen.add(d); nf.append(d)
    fr = nf; levels += 1
indeg = collections.Counter(d for t in seen for d in deps.get(t, ()) if d in deps and not shared[d])
edit = max(indeg, key=lambda d: (indeg[d], -d))

os.makedirs(a.out, exist_ok=True)


def write(path, text):
    full = os.path.join(a.out, path)
    os.makedirs(os.path.dirname(full), exist_ok=True)
    with open(full, 'w') as f:
        f.write(text)


write('MODULE.bazel', 'module(name = "qmws")\n\nbazel_dep(name = "platforms", version = "1.0.0")\n\nregister_execution_platforms("//platforms:exec")\n')
write('platforms/BUILD.bazel', """platform(
    name = "exec",
    constraint_values = [
        "@platforms//cpu:x86_64",
        "@platforms//os:linux",
    ],
    exec_properties = {"pkix_public_key": "MCowBQYDK2VuAyEAM6QayAzb9lMiEsUBmrMV3ICThaM5NLGv0QnyC3H9hWw="},
)
""")
write('.bonanza/hoisted_keys', '# Matches no key: #143 cannot upload an empty set.\nERASED_KEY 0000000000000001\n')
write('rules/BUILD.bazel', '')
write('rules/defs.bzl', """Info = provider(fields = ["files"])

def _impl(ctx):
    # One local action per target whose contents list the direct dependencies, and a depset of the
    # outputs of all transitive dependencies, as libraries of most languages have.
    out = ctx.actions.declare_file(ctx.label.name + ".out")
    content = [ctx.attr.stamp] + [str(d.label) for d in ctx.attr.deps]
    ctx.actions.write(out, "\\n".join(content))
    return [
        DefaultInfo(files = depset([out])),
        Info(files = depset([out], transitive = [d[Info].files for d in ctx.attr.deps if Info in d])),
    ]

n = rule(
    implementation = _impl,
    attrs = {"deps": attr.label_list(allow_files = True), "stamp": attr.string()},
)
""")
write('zz/BUILD.bazel', 'load("//rules:defs.bzl", "n")\n\n' + ''.join('n(name = "%s")\n' % c for c in 'abcdefghij'))

members = collections.defaultdict(list)   # (tier, package) -> targets
for t in targets:
    members[(bool(shared[t]), pkg_of[t])].append(t)


def build_file(ts, k):
    rules = [t for t in ts if t in deps]
    files = [t for t in ts if t not in deps]
    out = ['load("//rules:defs.bzl", "n")\n\npackage(default_visibility = ["//visibility:public"])\n']
    if files:
        out.append('\nexports_files([\n' + ''.join('    "%s",\n' % tname[t] for t in files) + '])\n')
    for t in rules:
        ls = []
        for d in sorted(deps[t]):
            kk = (k + 1) % a.strata if (t, d) in coupled else k
            ls.append(label(d, kk))
        out.append('\nn(\n    name = "%s",\n    deps = [\n%s    ],\n)\n' % (tname[t], ''.join('        "%s",\n' % x for x in sorted(ls))))
    return ''.join(out)


n_targets = n_rules = n_packages = 0
for (sh, p), ts in sorted(members.items()):
    for k in ([0] if sh else range(a.strata)):
        base = ('x' if sh else 's%d' % k) + '/' + pname[p]
        write(base + '/BUILD.bazel', build_file(ts, k))
        n_packages += 1; n_targets += len(ts); n_rules += sum(1 for t in ts if t in deps)

meta = dict(template=a.template, strata=a.strata, mix=a.mix, seed=a.seed, packages=n_packages, targets=n_targets,
            rules=n_rules, edges_per_stratum=sum(len(v) for t, v in deps.items() if not shared[t]),
            top=[label(t, k) for k in range(a.strata) for t in top], top_stratum0=[label(t, 0) for t in top],
            edit_target=label(edit, 0), edit_build_file='s0/%s/BUILD.bazel' % pname[pkg_of[edit]],
            edit_name=tname[edit], one_stratum_closure=len(seen), one_stratum_closure_with_deps=sum(1 for t in seen if t in deps),
            one_stratum_closure_edges=sum(len(deps.get(t, ())) for t in seen), one_stratum_levels=levels,
            edit_target_rdeps_in_closure=indeg[edit])
write('meta.json', json.dumps(meta, indent=1) + '\n')
print(json.dumps({k: v for k, v in meta.items() if k not in ('top',)}))
