#!/usr/bin/env python3
"""Edit model: which keys change for an edit of a given class, on any graph in glib format (real or generated).

An edit = seed keys (forced to change) + upward propagation. Seeds per class:
  every edit   the build specification (Override), the main repository's ModuleWithLocalOverrideRootDirectory and
               its root SourceTree change (the root tree's hash moves with any file)
  unread       nothing else (a file that no key of the build reads)
  source       k source files read by actions (SourceTree keys with a TargetActionInputRoot or FilesRoot parent,
               under the main root) and their directories up to the root
  BUILD        the BUILD file of one package (the Package's SourceTree dependency) and its directories, the
               Package, n_t of its Target keys (the rules the commit edits; Target>Package alone is 0.01), plus
               k_src source files (Go BUILD commits come with source changes)
  bzl          a rule file: one CompiledBzlFile that configured targets load (main repository first), its file
               and directories (the recorded Bonanza rule-file edit)
  bzl_macro    a macro file: a CompiledBzlFile that only packages load, plus one of those Packages (the recorded
               bb-storage macro edit: one Package value changes, no target)
  MODULE       the main repository's MODULE.bazel (the SourceTree a ModuleDotBazelContents key reads under the
               main root)
Propagation: a parent changes with probability p(parent type, child type, class) for each changed child,
independently (1 - prod(1 - p)), in topological order. p is the pooled P(parent changed | child changed) of the
recorded Go walks (refgraphs/step1/an/changeprob_pooled.json, both projects), per class; an edge type seen fewer
than MIN_OBS times in the class falls back to the pool over all classes (not for source edits: 34 edge types were
observed there, and the pool's Package>SourceTree = 0.88 belongs to BUILD files), then to `unknown` (default 0).
SourceTree>SourceTree, SourceTree>ModuleWithLocalOverrideRootDirectory and ModuleWithLocalOverrideRootDirectory>
Override are not propagated: the seeds already hold the path from the touched file to the root.
"""
import sys, os, json, numpy as np
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import glib, gen

CP = '/home/user/bench92/refgraphs/step1/an/changeprob_pooled.json'
CLASS_KEY = {'source': 'source', 'BUILD': 'BUILD', 'bzl': '.bzl', 'bzl_macro': '.bzl', 'MODULE': 'MODULE', 'unread': 'source', 'dependency': 'dependency'}
MIN_OBS = 2
PATH_EDGES = {('SourceTree', 'SourceTree'), ('SourceTree', 'ModuleWithLocalOverrideRootDirectory'), ('ModuleWithLocalOverrideRootDirectory', 'Override')}

def ptable(vocab, cls, unknown=0.0, path=CP):
    d = json.load(open(path)); c = d.get('both|' + CLASS_KEY[cls], {}); a = d['both|all']
    T = {t: i for i, t in enumerate(vocab)}; P = np.full((len(vocab), len(vocab)), unknown, np.float64)
    src = {}
    for e in set(c) | set(a):
        p_, _, c_ = e.partition('>')
        if p_ not in T or c_ not in T: continue
        v = c.get(e, [0] * 5)
        if v[0] >= MIN_OBS: P[T[p_], T[c_]] = v[1] / v[0]; src[e] = 'class'
        elif cls in ('source', 'unread'): continue      # well observed class: an edge type never seen changing stays at `unknown`
        elif a.get(e, [0])[0] >= MIN_OBS: w = a[e]; P[T[p_], T[c_]] = w[1] / w[0]; src[e] = 'all'
    for p_, c_ in PATH_EDGES:
        if p_ in T and c_ in T: P[T[p_], T[c_]] = 0.0
    return P, src

class EditModel:
    def __init__(self, g, main_roots=None):
        self.g = g; n = glib.n_of(g); self.n = n
        V = g['vocab']; self.T = T = {t: i for i, t in enumerate(V)}; typ = g['typ']
        ip, ind = g['indptr'], g['indices']
        # propagation order: heights of the acyclic version (translated graphs have a few 2-cycles)
        indeg = np.bincount(ind, minlength=n); root = int(np.nonzero(indeg == 0)[0][0])
        try:
            self.h, _ = glib.topo_heights(g); self.ga = g
        except AssertionError:
            self.ga = glib.drop_edges(g, glib.back_edges(g, root)); self.h, _ = glib.topo_heights(self.ga)
        ga = self.ga; self.src = np.repeat(np.arange(n), np.diff(ga['indptr'])); self.dst = ga['indices']
        o = np.argsort(self.h[self.src], kind='stable'); self.src = self.src[o]; self.dst = self.dst[o]
        self.lev_bounds = np.searchsorted(self.h[self.src], np.arange(1, self.h.max() + 2))
        ST = T['SourceTree']; self.stp = gen.st_parent(g, T); self.rr = gen.st_repo_root(g, T)
        if main_roots is None: main_roots = [gen.main_root(g, T)[0]]
        self.main_roots = list(main_roots)
        # main MWLORD and override
        self.ov = np.nonzero(g['ov'])[0]
        mw = T.get('ModuleWithLocalOverrideRootDirectory', -1)
        self.base_seeds = set(int(x) for x in self.ov)
        for mr in self.main_roots:
            self.base_seeds.add(int(mr))
            for d in ind[ip[mr]:ip[mr + 1]]:
                if typ[d] == mw: self.base_seeds.add(int(d))
        # main-repository membership: carried by generated graphs (from their template keys); derived here otherwise
        inmain = g['in_main'] if 'in_main' in g else None
        if inmain is None:
            inmain = np.isin(self.rr, self.main_roots) & (typ == ST)
            rd = np.isin(typ, [T.get(t, -1) for t in ('Package', 'CompiledBzlFile', 'ModuleDotBazelContents')])
            a_ = np.repeat(np.arange(n), np.diff(ip)); e_ = rd[a_] & (typ[ind] == ST) & inmain[ind]; inmain = inmain.copy(); inmain[a_[e_]] = True
        allsrc = np.repeat(np.arange(n), np.diff(ip))
        readers = np.isin(typ[allsrc], [T.get('TargetActionInputRoot', -1), T.get('FilesRoot', -1)])
        f = ind[readers & (typ[ind] == ST)]
        self.files = np.unique(f[inmain[f]])
        if len(self.files) == 0: self.files = np.unique(f)
        PK = T.get('Package', -1)
        e = (typ[allsrc] == PK) & (typ[ind] == ST)
        pk_st = {}
        for s_, d_ in zip(allsrc[e], ind[e]):
            if inmain[s_]: pk_st.setdefault(int(s_), []).append(int(d_))
        self.pkg_build = pk_st   # Package -> its SourceTree deps under the main root
        BZ = T.get('CompiledBzlFile', -1)
        e = (typ[allsrc] == BZ) & (typ[ind] == ST)
        self.bzl_main = sorted(set(int(s_) for s_ in allsrc[e] if inmain[s_]))
        self.bzl_file = {}
        for s_, d_ in zip(allsrc[e], ind[e]): self.bzl_file.setdefault(int(s_), int(d_))
        MD = T.get('ModuleDotBazelContents', -1)
        e = (typ[allsrc] == MD) & (typ[ind] == ST) & inmain[allsrc] & inmain[ind] & np.isin(self.stp[ind], self.main_roots)
        self.module_files = sorted(set(int(d_) for d_ in ind[e]))
        self.pip, self.pind = glib.parents_csr(g)
        # candidate order: template key, then stratum, for generated graphs (so draw r picks the same template package or
        # file on the real graph and on its s = 1 rewiring); key index for real graphs
        if 'tmpl' in g:
            o = np.lexsort((g['stratum'], g['tmpl'], g['tlib'])); self.ordr = np.empty(n, np.int64); self.ordr[o] = np.arange(n)
        else: self.ordr = np.arange(n)
        srt = lambda xs: sorted(xs, key=lambda x: self.ordr[x])
        self.files = np.array(srt(self.files), np.int64)
        self.pkg_build = {k: self.pkg_build[k] for k in srt(self.pkg_build)}
        self.bzl_main = srt(self.bzl_main)
        self.bzl_file = {k: self.bzl_file[k] for k in srt(self.bzl_file)}
        self._P = {}

    def path(self, k):
        out = []
        while k >= 0: out.append(int(k)); k = self.stp[k]
        return out

    def targets_of(self, pk):
        TG = self.T.get('Target', -1); pp = self.pip; ps = self.pind
        return sorted([int(x) for x in ps[pp[pk]:pp[pk + 1]] if self.g['typ'][x] == TG], key=lambda x: self.ordr[x])

    def seeds(self, cls, rng, k=3, k_src=2, n_t=2):
        s = set(self.base_seeds); info = {}
        typ = self.g['typ']
        if cls == 'source':
            fs = rng.choice(self.files, size=min(k, len(self.files)), replace=False)
            for f in fs: s.update(self.path(f))
            info['files'] = len(fs)
        elif cls == 'BUILD':
            # a package of the main repository that has targets; its BUILD file (the deepest of the Package's
            # SourceTree dependencies) and n_t of its targets change (the edited rules)
            cand = [p for p in self.pkg_build if self.targets_of(p)]
            pk = int(rng.choice(cand))
            st = max(self.pkg_build[pk], key=lambda x: len(self.path(x)))
            s.update(self.path(st)); s.add(pk)
            tg = self.targets_of(pk)
            s.update(int(t) for t in rng.choice(tg, size=min(n_t, len(tg)), replace=False))
            if k_src:
                fs = rng.choice(self.files, size=min(k_src, len(self.files)), replace=False)
                for f in fs: s.update(self.path(f))
            info['package'] = int(pk)
        elif cls in ('bzl', 'bzl_macro'):
            # bzl: a rule file (a CompiledBzlFile that configured targets load), main repository first;
            # bzl_macro: a file only packages load, and one loading Package changes (the recorded macro edit)
            CT = self.T.get('ConfiguredTarget', -1); PK = self.T.get('Package', -1); typ = self.g['typ']
            def loaders(b, t): return [int(x) for x in self.pind[self.pip[b]:self.pip[b + 1]] if typ[x] == t]
            BZ = self.T.get('CompiledBzlFile', -1)
            def only_pk(b):   # loaded by packages only: no configured target and no other .bzl file loads it
                ps = self.pind[self.pip[b]:self.pip[b + 1]]
                return len(ps) > 0 and all(typ[x] == PK for x in ps if typ[x] in (PK, CT, BZ)) and any(typ[x] == PK for x in ps)
            pool = [b for b in self.bzl_file if (loaders(b, CT) if cls == 'bzl' else only_pk(b))]
            main = [b for b in pool if b in set(self.bzl_main)]
            cand = main or pool
            b = int(rng.choice(cand)); s.update(self.path(self.bzl_file[b])); s.add(b)
            if cls == 'bzl_macro': s.add(int(rng.choice(sorted(loaders(b, PK), key=lambda x: self.ordr[x]))))
            info['bzl'] = b; info['main'] = bool(main); info['candidates'] = len(cand)
        elif cls == 'MODULE':
            if self.module_files: s.update(self.path(self.module_files[0]))
            info['module_files'] = len(self.module_files)
        elif cls == 'unread':
            pass
        else:
            raise ValueError(cls)
        return s, info

    def propagate(self, cls, seeds, rng, unknown=0.0):
        key = (cls, unknown)
        if key not in self._P: self._P[key] = ptable(self.g['vocab'], cls, unknown)[0]
        P = self._P[key]; typ = self.g['typ'].astype(np.int64)
        ch = np.zeros(self.n, bool); ch[list(seeds)] = True
        for L in range(2, len(self.lev_bounds)):
            a, b = self.lev_bounds[L - 1], self.lev_bounds[L]
            if a == b: continue
            s_ = self.src[a:b]; d_ = self.dst[a:b]
            m = ch[d_]
            if not m.any(): continue
            s_ = s_[m]; d_ = d_[m]
            p = P[typ[s_], typ[d_]]
            hit = rng.random(len(p)) < p
            ch[s_[hit]] = True
        return ch

    def edit(self, cls, seed=0, k=3, k_src=2, n_t=2, unknown=0.0):
        rng = np.random.default_rng(seed)
        s, info = self.seeds(cls, rng, k=k, k_src=k_src, n_t=n_t)
        return self.propagate(cls, s, rng, unknown), info

if __name__ == '__main__':
    g = glib.load(sys.argv[1]); em = EditModel(g, g.get('main_root'))
    import collections
    for cls in ('unread', 'source', 'BUILD', 'bzl', 'bzl_macro', 'MODULE'):
        ch, info = em.edit(cls, seed=1)
        print(cls, info, ch.sum(), collections.Counter(g['vocab'][t] for t in g['typ'][ch]).most_common(12))
