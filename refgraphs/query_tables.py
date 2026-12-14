#!/usr/bin/env python3
"""Predict Bonanza query key counts before and after "one PackageDependencies table per package".

usage:
  query_tables.py sky <name> <s00_*.sky.pkl.gz> <top label> [--narrow <label>] [--lib <label>]
                  [--src <repo>,<ls-tree listing>,<checkout>[,<overlay prefix>]] [--universe-repo <repo> --ignore <dir>...]
                  [--edges query|all] [--candidates <label prefix>] [--json out.json]
  query_tables.py rec <name> <recording .full.txt[.gz]> [--json out.json]

`sky` reads a parsed Skyframe dump (parse_dump.py format) of an analysis of <top label>. It collapses the
CONFIGURED_TARGET graph reachable from the top by label (configurations ignored) into an unconfigured graph,
and reports targets followed, packages, package sizes and the keys outside the query for deps(top), deps(top, 2)
(the shape of bb-storage's Q4, `deps(//cmd/bb_storage, 2)`), deps(narrow) and rdeps(deps(top), lib).

`rec` reads a Bonanza recording (graphs/bbs2/*.full.txt) whose keys are hashed: it follows
TargetProviders -> ConfiguredTarget edges from the build's TargetCompletion, maps each ConfiguredTarget to its
Target through TargetIncomingEdgeTransition, and Target to Package. It is the calibration on bb-storage.

Key accounting (see docs/query-tables-corpus.md):
  before = Target + TargetDirectDependencies (one each per target whose dependencies are followed) + rest
  after  = PackageDependencies (one per package of those targets)
           + rule definitions (CompiledBzlFileGlobal) of the other targets in those packages + rest
Edges that only toolchain resolution creates are not followed by an unconfigured query; `sky` drops edges into
toolchain implementations (the `toolchain` attribute targets of the toolchain() targets that
REGISTERED_TOOLCHAINS depends on) and reports both variants.
"""
import sys, re, gzip, pickle, collections, json, argparse

P_CT = re.compile(r'^CONFIGURED_TARGET:ConfiguredTargetKey\{label=(.*?), config=(.*)\}$')
P_BZL = re.compile(r'label=(.*?), isBuildPrelude')


def split_label(lab):
    """'@@repo//pkg:name' or '//pkg:name' -> (repo, pkg, name); repo '' is the main repository."""
    lab = lab.lstrip('@')
    repo, _, rest = lab.partition('//')
    pkg, _, name = rest.partition(':')
    return repo, pkg, name


def pkg_of(lab):
    r, p, _ = split_label(lab)
    return r + '//' + p


def q(v, f):
    v = sorted(v)
    return v[min(len(v) - 1, int(f * len(v)))] if v else 0


def dist(v):
    return dict(n=len(v), sum=sum(v), median=q(v, .5), p90=q(v, .9), max=max(v) if v else 0,
                mean=round(sum(v) / len(v), 2) if v else 0)


# ---------------------------------------------------------------------------------------------- Skyframe dumps
P_GLOB = re.compile(r'GlobRequest: (\S+) (FILES|DIRS|FILES_AND_DIRS)')
P_FILE = re.compile(r'^FILE:\[(.*?)\]/\[(.*)\]$')


def load_sky(path):
    d = pickle.load(gzip.open(path))
    return d['names'], d['fn'], d['deps']


def glob_re(pat):
    """Bazel glob pattern -> regex over paths relative to the package."""
    out = ''
    parts = pat.split('/')
    for n, part in enumerate(parts):
        last = n == len(parts) - 1
        if part == '**':
            out += '(?:[^/]+/)*' if not last else '.*'
            continue
        out += ''.join('[^/]*' if c == '*' else '[^/]' if c == '?' else re.escape(c) for c in part)
        if not last: out += '/'
    return re.compile(out + '$')


class Source:
    """A file listing of a source tree (git ls-tree) plus BUILD file text, for package-size estimates."""
    def __init__(self, listing, root, prefix=''):
        self.root = root; self.prefix = prefix
        self.files = [l.rstrip('\n') for l in open(listing)]
        self.pkgdirs = set(f.rpartition('/')[0] for f in self.files
                           if f.rpartition('/')[2] in ('BUILD', 'BUILD.bazel'))
        if prefix:   # overlay: BUILD files live under <prefix>/<pkg>
            self.pkgdirs = set(d[len(prefix) + 1:] if d.startswith(prefix + '/') else ('' if d == prefix else None)
                               for d in self.pkgdirs) - {None}
        self.bydir = collections.defaultdict(list)
        for f in self.files: self.bydir[f.rpartition('/')[0]].append(f)

    def build_text(self, pkg):
        import os
        for b in ('BUILD.bazel', 'BUILD'):
            p = os.path.join(self.root, self.prefix, pkg, b)
            if os.path.exists(p): return open(p, errors='replace').read()
        return ''

    def owner(self, path):
        d = path.rpartition('/')[0]
        while True:
            if d in self.pkgdirs: return d
            if not d: return None
            d = d.rpartition('/')[0]

    def glob(self, pkg, pats):
        res = set(); base = pkg + '/' if pkg else ''
        rx = [glob_re(p) for p in pats]
        for d, fs in self.bydir.items():
            if not (d == pkg or d.startswith(base) or pkg == ''): continue
            for f in fs:
                rel = f[len(base):]
                if any(r.match(rel) for r in rx) and self.owner(f) == pkg: res.add(rel)
        return res


def sky(args):
    names, fn, deps = load_sky(args.dump)
    byfn = collections.defaultdict(list)
    for i, f in enumerate(fn): byfn[f].append(i)
    norm = lambda l: l[2:] if l.startswith('@@//') else l
    lab = {}
    for i in byfn['CONFIGURED_TARGET']:
        m = P_CT.match(names[i])
        if m: lab[i] = (norm(m.group(1)), m.group(2))

    def kids(i, seen=None):
        out = []
        for d in deps[i]:
            if fn[d] == 'CONFIGURED_TARGET': out.append(d)
            elif fn[d] == 'ASPECT':
                seen = seen if seen is not None else set()
                if d not in seen: seen.add(d); out.extend(kids(d, seen))
        return out

    # toolchain implementations: CT children of the toolchain() targets REGISTERED_TOOLCHAINS depends on
    tcdecl = set(d for i in byfn['REGISTERED_TOOLCHAINS'] for d in deps[i] if fn[d] == 'CONFIGURED_TARGET')
    tcimpl = set(lab[d][0] for t in tcdecl for d in kids(t) if d in lab)

    E_all = collections.defaultdict(set); E_q = collections.defaultdict(set)
    for i, (l, c) in lab.items():
        for d in kids(i):
            if d not in lab: continue
            dl = lab[d][0]
            if dl == l: continue
            E_all[l].add(dl)
            if dl not in tcimpl or l in tcimpl: E_q[l].add(dl)
    E = E_q if args.edges == 'query' else E_all
    all_labels = set(l for l, _ in lab.values())
    seen_pp = collections.defaultdict(set)
    for l in all_labels: seen_pp[pkg_of(l)].add(l)
    pk_node = {}
    for i in byfn['PACKAGE']:
        p = names[i].split(':', 1)[1]
        pk_node[pkg_of(p + ':x' if not p.startswith('//') and '//' in p else p + ':x')] = i

    # bzl files loaded transitively by a package; files (SourceTree analogues) read to load it
    bzl_memo = {}
    def bzl_closure(i):
        if i in bzl_memo: return bzl_memo[i]
        s = set(); st = [d for d in deps[i] if fn[d] == 'BZL_LOAD']
        while st:
            x = st.pop()
            if x in s: continue
            s.add(x); st.extend(d for d in deps[x] if fn[d] == 'BZL_LOAD')
        bzl_memo[i] = s
        return s
    def files_of(i, bzls):
        # BUILD file, package lookups and .bzl files; not glob matches: in Bonanza a glob reads the
        # package directory's SourceTree, which covers everything below it
        out = set(); st = [d for d in deps[i] if fn[d] == 'FILE']
        st += [d for b in bzls for d in deps[b] if fn[d] == 'FILE']
        seen = set()
        while st:
            x = st.pop()
            if x in seen: continue
            seen.add(x)
            if fn[x] == 'FILE':
                m = P_FILE.match(names[x])
                if m: out.add((m.group(1), m.group(2)))
            elif fn[x] == 'PACKAGE_LOOKUP' and x in (deps[i]):
                st.extend(d for d in deps[x] if fn[d] == 'FILE')
        # a SourceTree key per path component (the translator's source_tree() does the same)
        st_keys = set()
        for r, p in out:
            while True:
                st_keys.add((r, p))
                if '/' not in p: break
                p = p.rpartition('/')[0]
        return st_keys

    src = {}
    for spec in args.src or []:
        repo, listing, root, prefix = (spec.split(',') + [''])[:4]
        src[repo] = Source(listing, root, prefix)
    glob_req = collections.defaultdict(set)
    for i in byfn['GLOBS']:
        m = re.search(r'packageIdentifier = (\S+?), globRequests', names[i])
        if m:
            p = pkg_of(norm(m.group(1)) + ':x')
            glob_req[p] |= set(g for g, kind in P_GLOB.findall(names[i]) if kind != 'DIRS')
    size_memo = {}
    def package_size(p):
        """(estimate, method) of the number of targets of package p."""
        if p in size_memo: return size_memo[p]
        repo, pkg = p.split('//', 1)
        n_seen = len(seen_pp[p]); r = (n_seen, 'seen')
        s = src.get(repo)
        if s is not None:
            names_decl = set(re.findall(r'\bname\s*=\s*"([^"]+)"', s.build_text(pkg)))
            files = s.glob(pkg, glob_req.get(p, ())) if glob_req.get(p) else set()
            have = set(split_label(l)[2] for l in seen_pp[p])
            r = (n_seen + len(names_decl - have) + len(files - have), 'build-text')
        size_memo[p] = r
        return r

    def bfs(roots, maxdepth=None, edges=None):
        edges = edges or E
        depth = {r: 0 for r in roots}; fr = list(roots); levels = [list(roots)]
        while fr and (maxdepth is None or len(levels) - 1 < maxdepth):
            nf = []
            for x in fr:
                for y in sorted(edges.get(x, ())):
                    if y not in depth: depth[y] = depth[x] + 1; nf.append(y)
            if not nf: break
            fr = nf; levels.append(nf)
        return depth, levels

    out = dict(name=args.name, dump=args.dump, top=args.top, edges=args.edges, labels_in_dump=len(all_labels),
               toolchain_impl_labels=len(tcimpl), queries={})

    def account(tag, expr, roots, maxdepth=None, universe=None):
        if universe is None:
            depth, levels = bfs(roots, maxdepth)
            fol = set(l for l, d in depth.items() if maxdepth is None or d < maxdepth)
            res = set(depth)
        else:   # rdeps(universe, roots): the search follows every target of the universe
            udepth, _ = bfs(universe)
            rev = collections.defaultdict(set)
            for a in udepth:
                for b in E.get(a, ()): rev[b].add(a)
            rd, levels = bfs(roots, edges=rev)
            fol = set(udepth); res = set(x for x in rd if x in udepth); depth = udepth
        P = sorted(set(pkg_of(l) for l in fol))
        reached = collections.Counter(pkg_of(l) for l in fol)
        sizes = {p: package_size(p) for p in P}
        bzls = set(); stree = set()
        for p in P:
            i = pk_node.get(p)
            if i is None: continue
            b = bzl_closure(i); bzls |= b; stree |= files_of(i, b)
        repos = set(p.split('//')[0] for p in P)
        F = len(fol); nP = len(P)
        rest = dict(Package=nP, SourceTree=len(stree), CompiledBzlFile=len(bzls),
                    repo_and_module_keys=round(args.per_repo * len(repos)))
        rest_sum = sum(rest.values())
        est = [sizes[p][0] for p in P]
        meth = collections.Counter(sizes[p][1] for p in P)
        rows_read = sum(est)
        r = dict(expr=expr, results=len(res), followed=F, packages=nP, repos=len(repos),
                 depth=max(depth.values()) if depth else 0,
                 reached_per_package=dist([reached[p] for p in P]),
                 size_per_package=dist(est), size_method=dict(meth),
                 reached_share=round(F / rows_read, 3) if rows_read else None,
                 rest=rest, rest_sum=rest_sum,
                 before=dict(Target=F, TargetDirectDependencies=F, rest=rest_sum, total=2 * F + rest_sum),
                 after=dict(PackageDependencies=nP, rest=rest_sum, total=nP + rest_sum,
                            plus_rule_definitions='+ dR (see doc)'),
                 saved=2 * F - nP,
                 top_packages=sorted(((reached[p], sizes[p][0], p) for p in P), reverse=True)[:15])
        out['queries'][tag] = r

    account('deps', 'deps(%s)' % args.top, [args.top])
    account('deps2', 'deps(%s, 2)' % args.top, [args.top], maxdepth=2)
    if args.narrow:
        account('narrow', 'deps(%s)' % args.narrow, [args.narrow])
    if args.lib:
        account('rdeps', 'rdeps(deps(%s), %s)' % (args.top, args.lib), [args.lib], universe=[args.top])
    if args.universe_repo is not None:
        # rdeps(<repo>//..., lib): the universe is deps() of every target in the repository's packages.
        # Packages come from the source listing (minus --ignore); targets of the packages the top does not
        # reach are estimated from the names declared in their BUILD files, scaled by the ratio of reached
        # labels to declared names in the packages it does reach (rules plus their source files).
        s = src.get(args.universe_repo); ign = tuple(x.rstrip('/') + '/' for x in (args.ignore or []))
        if s is not None:
            pk_u = sorted(d for d in s.pkgdirs if not (d + '/').startswith(ign) and d not in [x[:-1] for x in ign])
            depth, _ = bfs([args.top])
            reached_pk = collections.Counter(pkg_of(l) for l in depth)
            r = args.universe_repo
            decl = {d: len(set(re.findall(r'\bname\s*=\s*"([^"]+)"', s.build_text(d)))) for d in pk_u}
            hit = [d for d in pk_u if reached_pk.get(r + '//' + d)]
            ratio = sum(reached_pk[r + '//' + d] for d in hit) / max(1, sum(decl[d] for d in hit))
            miss = [d for d in pk_u if not reached_pk.get(r + '//' + d)]
            est_miss = sum(decl[d] for d in miss) * ratio
            out['universe'] = dict(pattern=(('@' + r) if r else '') + '//...', packages=len(pk_u),
                                   packages_reached_by_top=len(hit), labels_per_declared_name=round(ratio, 2),
                                   declared_names_not_reached=sum(decl[d] for d in miss),
                                   est_targets_not_reached=round(est_miss))
    if args.candidates:
        depth, _ = bfs([args.top]); rev = collections.defaultdict(set)
        for a in depth:
            for b in E.get(a, ()): rev[b].add(a)
        cand = []
        for l in depth:
            if not l.startswith(args.candidates) or '.' in split_label(l)[2]: continue
            cand.append((len(bfs([l], edges=rev)[0]), len(bfs([l])[0]), l))
        out['candidates'] = sorted(cand, reverse=True)[:60]
    if args.json: json.dump(out, open(args.json, 'w'), indent=1)
    return out


# ---------------------------------------------------------------------------------------------- Bonanza recording
def rec(args):
    op = gzip.open if args.rec.endswith('.gz') else open
    typ = {}; deps = {}
    for line in op(args.rec, 'rt'):
        p = line.split()
        typ[p[0]] = p[1].replace('bonanza.model.analysis.', '').replace('.Key', '')
        deps[p[0]] = p[5].split(',') if len(p) > 5 and p[5] != '-' else []
    T = lambda k, t: [d for d in deps[k] if typ.get(d) == t]
    owner = {}; rule = collections.defaultdict(set)
    for k, t in typ.items():
        if t == 'TargetProviders':
            cs, ti = T(k, 'ConfiguredTarget'), T(k, 'TargetIncomingEdgeTransition')
            if len(cs) == 1 and ti and len(T(ti[0], 'Target')) == 1: owner[cs[0]] = T(ti[0], 'Target')[0]
        elif t == 'TargetIncomingEdgeTransition':
            ts = T(k, 'Target')
            if len(ts) == 1: rule[ts[0]].update(T(k, 'CompiledBzlFileGlobal'))
    tc = [k for k, t in typ.items() if t == 'TargetCompletion'][0]
    tps = T(T(tc, 'TargetProvider')[0], 'TargetProviders')[0]
    top = T(tps, 'ConfiguredTarget')[0]; owner[top] = T(T(tps, 'TargetIncomingEdgeTransition')[0], 'Target')[0]

    def kids(c, toolchains):
        out = []
        for d in deps[c]:
            if typ.get(d) == 'TargetProviders': out += T(d, 'ConfiguredTarget')
            elif typ.get(d) == 'ConfiguredTarget': out.append(d)
            elif toolchains and typ.get(d) == 'TargetProvider':
                for x in T(d, 'TargetProviders'): out += T(x, 'ConfiguredTarget')
        return out
    pkg = lambda t: T(t, 'Package')[0]
    pp_all = collections.defaultdict(set)
    for k, t in typ.items():
        if t == 'Target': pp_all[pkg(k)].add(k)
    out = dict(name=args.name, recording=args.rec, keys=len(typ),
               types={t: n for t, n in collections.Counter(typ.values()).most_common() if t in (
                   'Target', 'Package', 'ConfiguredTarget', 'CompiledBzlFileGlobal', 'CompiledBzlFile', 'SourceTree')})
    for variant, tcs in (('no_toolchain_edges', False), ('all_edges', True)):
        depth = {top: 0}; fr = [top]; levels = [[top]]
        while fr:
            nf = []
            for c in fr:
                for x in kids(c, tcs):
                    if x not in depth: depth[x] = depth[c] + 1; nf.append(x)
            if nf: levels.append(nf)
            fr = nf
        for tag, n in (('deps', len(levels)), ('narrow2', 2)):
            fol = set(owner[c] for L in levels[:n] for c in L if c in owner)
            res = set(owner[c] for L in levels[:n + (0 if tag == 'deps' else 1)] for c in L if c in owner)
            P = set(pkg(t) for t in fol)
            rT = set(g for t in fol for g in rule.get(t, ()))
            rP = set(g for p in P for t in pp_all[p] for g in rule.get(t, ()))
            rpp = collections.Counter(pkg(t) for t in fol)
            out[variant + ':' + tag] = dict(results=len(res), followed=len(fol), packages=len(P),
                                            reached_per_package=dist(list(rpp.values())),
                                            seen_per_package=dist([len(pp_all[p]) for p in P]),
                                            rules_of_followed=len(rT), rules_of_seen_in_packages=len(rP))
    json.dump(out, open(args.json, 'w'), indent=1) if args.json else None
    return out


if __name__ == '__main__':
    ap = argparse.ArgumentParser()
    ap.add_argument('mode', choices=['sky', 'rec'])
    ap.add_argument('name')
    ap.add_argument('dump')
    ap.add_argument('top', nargs='?')
    ap.add_argument('--lib'); ap.add_argument('--narrow'); ap.add_argument('--json')
    ap.add_argument('--edges', choices=['query', 'all'], default='query',
                    help='query: drop edges into toolchain implementations (default)')
    ap.add_argument('--src', action='append', help='repo,ls-tree listing,checkout root[,overlay prefix]')
    ap.add_argument('--universe-repo', help='repo whose //... is the rdeps universe (estimate)')
    ap.add_argument('--ignore', action='append', help='directories of that repo //... skips (.bazelignore)')
    ap.add_argument('--per-repo', type=float, default=3.0, help='repository and module keys per repo (E)')
    ap.add_argument('--candidates', help='list library candidates with this label prefix')
    a = ap.parse_args()
    if a.mode == 'rec': a.rec = a.dump
    r = sky(a) if a.mode == 'sky' else rec(a)
    print(json.dumps(r, indent=1)[:12000])
