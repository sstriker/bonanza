#!/usr/bin/env python3
"""Synthetic Bonanza key graphs, fitted to the corpus (template-and-rewire generator).

Model (see graph-generator.md):
  * Every key of a generated graph is an instance of a key of a template graph (a corpus project). It keeps the
    template key's type, flags, value fields (size, height, degree: a joint sample of that type's distribution) and,
    per dependency, the dependency's type and height ("label").
  * The template is split into three tiers:
      root      the requested key (BuildResult)
      shared    the infrastructure tier, never replicated: module/repository/toolchain/registration types, the
                source-tier keys that are not plain files (repository roots, environment variables, overrides,
                lookup-flag keys), keys with at least `hub` parents (hub libraries, rule .bzl files), and
                everything these depend on (downward closure)
      project   everything else: packages, targets, configured targets and their edge keys, actions, files
  * Scale s: the project tier is instantiated s times ("strata": s projects of the template's shape in one
    repository). Each dependency of a project key on another project key is re-drawn: within its class
    (parent type, child type, child height) the child ends are permuted at random, within the stratum, or across
    all strata for a fraction `mix` of the edges. In- and out-degree of every key, the type of every edge and the
    height structure are kept; which key is the child is random. Dependencies on shared keys stay as they are, so
    shared keys gain parents linearly with s. The root depends on its project-tier children in every stratum.
  * Language mix: several templates, each with its own strata; shared singletons (one per build: encoders,
    parameters, override, ...) are merged, the rest of the shared tiers are kept side by side.
At s = 1 with one template this is a degree-, type- and height-preserving random rewiring of the project tier:
the validation (validate.py) asks whether the statistics and the F6 model results survive it.

usage: gen.py <out.npz> --lib bbs[:w] [--lib ic:w ...] --keys N | --scale S  [--mix 0.0] [--hub 1000] [--seed 1]
           [--bin out.bin.gz]  (also write the Go model's input)  [--stream DIR] (10^8: write strata as chunks)
"""
import sys, os, json, time, argparse, numpy as np
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import glib

INFRA_PREFIX = ('Module', 'Repo', 'Registered', 'Compatible', 'Resolved', 'Http', 'Archive', 'CanonicalRepoName',
                'UsedModuleExtension', 'FinalBuildList', 'RootModule', 'BuiltinsModuleNames', 'StableInputRootPath')

# Loading and analysis tier: edges into these types are kept as in the template within a stratum (rewire='exec').
# Re-drawing them one by one breaks the correlations that decide what a BUILD edit costs (a target's package, the
# VisibleTarget/TargetProviders pair that both point at one dependency); validate.py shows the effect.
ANALYSIS_TYPES = ('Target', 'ConfiguredTarget', 'Package', 'TargetProviders', 'VisibleTarget', 'TargetIncomingEdgeTransition',
                  'TargetProvider', 'Select', 'ConfiguredRule', 'ConfiguredRuleUsage', 'TargetOutput', 'CompiledBzlFile',
                  'CompiledBzlFileGlobal', 'PackageTargets', 'QueryExpansion', 'ConfiguredAspect', 'AspectChain',
                  'UserDefinedTransition', 'RuleUsageIncomingEdgeTransition', 'LabelAttrAspects', 'RepoDefaultAttrs')
# Execution tier: an action's own keys and what it reads and produces. Re-drawing these (rewire='exec') moves which
# outputs an action reads and makes source edits 8-15% more expensive than on the real graph (validate.py).
EXEC_TYPES = ('TargetActionResult', 'TargetAction', 'SuccessfulActionResult', 'ActionResult', 'RawActionResult',
              'TargetActionCommand', 'TargetActionInputRoot', 'FileRoot', 'FilesRoot')
ACTION_READERS = ('TargetActionInputRoot', 'FilesRoot', 'FileRoot', 'TargetOutput', 'TargetCompletion')
HUB_TYPES = ('CompiledBzlFile', 'CompiledBzlFileGlobal', 'ConfiguredRule', 'ConfiguredRuleUsage')

def heights(g):
    h, _ = glib.topo_heights(g)
    return h

def narrow_mask(g, T):
    n = glib.n_of(g); ip, ind = g['indptr'], g['indices']; typ = g['typ']
    ST = T.get('SourceTree', -1); isST = typ == ST
    src = np.repeat(np.arange(n), np.diff(ip))
    anyST = np.zeros(n, bool); np.logical_or.at(anyST, src, isST[ind])
    bad = ~(isST[ind] | g['lk'][ind]); anybad = np.zeros(n, bool); np.logical_or.at(anybad, src, bad)
    return isST & anyST & ~anybad

def st_parent(g, T):
    """For each SourceTree key, its SourceTree dependency (the directory it is looked up in), or -1."""
    n = glib.n_of(g); ip, ind = g['indptr'], g['indices']; typ = g['typ']; ST = T.get('SourceTree', -1)
    src = np.repeat(np.arange(n), np.diff(ip)); sel = (typ[src] == ST) & (typ[ind] == ST)
    par = np.full(n, -1, np.int64); par[src[sel]] = ind[sel]
    return par

def st_repo_root(g, T):
    par = st_parent(g, T); n = len(par); r = np.where(par >= 0, par, np.arange(n))
    for _ in range(64):
        r2 = np.where(par[r] >= 0, par[r], r)
        if (r2 == r).all(): break
        r = r2
    # one more pass in case of chains longer than 2^64 (impossible) — r is the topmost SourceTree ancestor
    return r

def main_root(g, T):
    """The main repository's root SourceTree: the one every source edit changes (see graph-generator.md §5)."""
    typ = g['typ']; ip, ind = g['indptr'], g['indices']; ST = T['SourceTree']; n = glib.n_of(g)
    stp = st_parent(g, T)
    if 'recorded_changed' in g:
        c = [k for k in np.nonzero(g['recorded_changed'])[0] if typ[k] == ST and stp[k] < 0]
        if len(c) == 1: return int(c[0]), 'recorded edit'
    mer = np.nonzero(typ == T.get('ModuleExtensionRepos', -1))[0]
    cnt = {}
    for k in mer:
        for d in ind[ip[k]:ip[k + 1]]:
            if typ[d] == ST and stp[d] < 0: cnt[int(d)] = cnt.get(int(d), 0) + 1
    if cnt: return max(cnt, key=lambda d: (cnt[d], -d)), 'root-tree reader'
    # fallback: the repository root with the most files read by actions
    rr = st_repo_root(g, T)
    src = np.repeat(np.arange(n), np.diff(ip)); readers = np.isin(typ[src], [T.get('TargetActionInputRoot', -1), T.get('FilesRoot', -1)])
    files = ind[readers & (typ[ind] == ST)]
    roots, c = np.unique(rr[files], return_counts=True)
    return int(roots[np.argmax(c)]), 'most action-read files'

def analyze(g, hub=1000):
    """Template preparation: labels, tiers, edge classes. Returns a dict of arrays (the 'library')."""
    t0 = time.time()
    back = glib.back_edges(g, int(np.nonzero(np.bincount(g['indices'], minlength=glib.n_of(g)) == 0)[0][0])); g = glib.drop_edges(g, back)   # the few TargetProviders<->ConfiguredTarget cycles of translated graphs
    n = glib.n_of(g); V = g['vocab']; T = {t: i for i, t in enumerate(V)}; typ = g['typ']; ip, ind = g['indptr'], g['indices']
    lab = heights(g)
    indeg = np.bincount(ind, minlength=n)
    roots = np.nonzero(indeg == 0)[0]; assert len(roots) == 1, roots
    root = int(roots[0])
    tcount = np.bincount(typ, minlength=len(V))
    def closure(seed):
        sh = seed.copy(); frontier = np.nonzero(seed)[0]
        while len(frontier):
            st, en = ip[frontier], ip[frontier + 1]; L = en - st
            if L.sum() == 0: break
            cs = ind[np.repeat(st - np.concatenate([[0], np.cumsum(L)[:-1]]), L) + np.arange(L.sum())]
            cs = np.unique(cs); cs = cs[~sh[cs] & (cs != root)]
            sh[cs] = True; frontier = cs
        return sh
    # infrastructure types: by name, plus one-per-build singletons whose closure is small (not the top of the
    # graph such as TargetCompletion, nor an aspect that happens to be applied once)
    infra_t = np.array([t.startswith(INFRA_PREFIX) for t in V])
    for i, t in enumerate(V):
        if tcount[i] == 1 and not infra_t[i]:
            s1 = typ == i; s1[root] = False
            if s1.any() and closure(s1).sum() < 0.01 * n: infra_t[i] = True
    narrow = narrow_mask(g, T)
    ST = T['SourceTree']
    srctier = (g['lk'] | g['ov'] | ((typ == ST) & ~narrow))   # repo roots, env vars, override, lookup keys
    # .bzl files of other repositories (rule sets) and loading-tier hubs stay shared: a bigger repository loads
    # the same rules; only its own macros and packages multiply
    mr, why = main_root(g, T)
    rr = st_repo_root(g, T)
    src = np.repeat(np.arange(n), np.diff(ip))
    bzl_t = np.isin(typ, [T.get(t, -1) for t in ('CompiledBzlFile', 'CompiledBzlFileGlobal')])
    e = bzl_t[src] & (typ[ind] == ST) & (rr[ind] != mr)
    ext_bzl = np.zeros(n, bool); ext_bzl[src[e]] = True
    ext_bzl |= bzl_t & ~np.isin(np.arange(n), src[bzl_t[src] & (typ[ind] == ST)])   # no file of its own: e.g. globals
    hub_t = np.isin(typ, [T.get(t, -1) for t in HUB_TYPES])
    seed = infra_t[typ] | srctier | ext_bzl | (hub_t & (indeg >= hub))
    seed[root] = False
    sh = closure(seed)
    proj = ~sh; proj[root] = False
    assert sh[mr], 'main root SourceTree must be in the shared tier'
    # position of each key in a DFS post-order from the root (dependencies first): keys that are close in it are
    # close in the dependency structure; the generator re-draws a dependency among its neighbours in this order
    ipl = ip.tolist(); indl = ind.tolist(); seen = np.zeros(n, bool); post = []
    seen[root] = True; st = [root]; ps = [ipl[root]]
    while st:
        k = st[-1]; i = ps[-1]
        if i < ipl[k + 1]:
            ps[-1] = i + 1; d = indl[i]
            if not seen[d]: seen[d] = True; st.append(d); ps.append(ipl[d])
        else: post.append(k); st.pop(); ps.pop()
    pos = np.full(n, n, np.int64); pos[np.array(post, np.int64)] = np.arange(len(post))
    # main-repository membership (the key's "name" in a real graph): SourceTree keys under the main root, and the
    # Package, CompiledBzlFile and ModuleDotBazelContents keys that read one. Generated keys inherit it from their
    # template key, so edits pick the same kind of package or file on both graphs.
    in_main = (typ == ST) & (rr == mr)
    rd = np.isin(typ, [T.get(t, -1) for t in ('Package', 'CompiledBzlFile', 'ModuleDotBazelContents')])
    e = rd[src] & (typ[ind] == ST) & in_main[ind]
    in_main[src[e]] = True
    # anchor: the Target a key belongs to (Target itself; ConfiguredTarget -> its Target; TargetAction -> its
    # ConfiguredTarget's; TargetActionResult -> its TargetAction's; any other key -> the anchor of the root of its
    # one-parent chain). Cross-stratum mixing moves all edges between two anchors together.
    anchor = np.full(n, -1, np.int64)
    TG, CTt, TA, TAR = (T.get(t, -1) for t in ('Target', 'ConfiguredTarget', 'TargetAction', 'TargetActionResult'))
    anchor[typ == TG] = np.nonzero(typ == TG)[0]
    for pt, ct in ((CTt, TG), (TA, CTt), (TAR, TA)):
        e = (typ[src] == pt) & (typ[ind] == ct)
        es, ed = src[e][::-1], ind[e][::-1]          # first dependency wins
        anchor[es] = anchor[ed]
    pip_, pind_ = glib.parents_csr(g)
    owner = np.full(n, -1, np.int64); one = indeg == 1; owner[one] = pind_[pip_[:-1][one]]
    r = np.where(one, owner, np.arange(n))
    for _ in range(64):
        r2 = np.where(one[r], owner[r], r)
        if (r2 == r).all(): break
        r = r2
    anchor = np.where(anchor >= 0, anchor, anchor[r])
    lib = dict(g)
    lib.update(label=lab, pos=pos, in_main=in_main, anchor=anchor, shared=sh, proj=proj, root=root, main_root=mr, main_root_rule=why, hub=hub)
    lib['stats_tiers'] = dict(keys=n, shared=int(sh.sum()), project=int(proj.sum()),
                             edges=len(ind), back_edges_dropped=int(back.sum()), seconds=round(time.time() - t0, 1))
    return lib

def _mix64(x):
    x = np.asarray(x, np.uint64)
    with np.errstate(over='ignore'):  # wrapping uint64 arithmetic
        x = (x ^ (x >> np.uint64(30))) * np.uint64(0xBF58476D1CE4E5B9)
        x = (x ^ (x >> np.uint64(27))) * np.uint64(0x94D049BB133111EB)
        return x ^ (x >> np.uint64(31))

def generate(libs, weights, scale=None, keys=None, mix=0.0, seed=1, local=200.0, rewire='dirs', fixed=None, log=print):
    """libs: list of analyzed templates; weights: share of project-tier keys per template (normalised);
    scale: strata per template (int or list) or keys: total key target. Returns a glib graph dict + metadata."""
    rng = np.random.default_rng(seed)
    w = np.array(weights, float); w = w / w.sum()
    nproj = np.array([lib['proj'].sum() for lib in libs])
    nsh = sum(int(lib['shared'].sum()) for lib in libs) + 1
    if scale is None:
        # strata per template: keys ~ nsh + sum s_i * nproj_i with s_i * nproj_i proportional to w_i
        tot = keys - nsh
        S = [max(1, int(round(tot * w[i] / nproj[i]))) for i in range(len(libs))]
    else:
        S = list(scale) if isinstance(scale, (list, tuple)) else [int(scale)] * len(libs)
    # ---- merged vocabulary
    vocab = []; vix = {}
    for lib in libs:
        for t in lib['vocab']:
            if t not in vix: vix[t] = len(vocab); vocab.append(t)
    # ---- id layout: [root] [shared of lib0] [shared of lib1] ... then per lib, per stratum, its project keys
    # shared singletons merged across templates: types with one key in every template that has them
    tmap = [np.array([vix[t] for t in lib['vocab']], np.uint16) for lib in libs]
    base = 1; sh_id = []; own = []; merged = {}
    for li, lib in enumerate(libs):
        sh = lib['shared']
        tcount = np.bincount(lib['typ'], minlength=len(lib['vocab']))
        m = np.full(glib.n_of(lib), -1, np.int64); o = np.zeros(glib.n_of(lib), bool)
        for k in np.nonzero(sh)[0]:
            t = lib['vocab'][lib['typ'][k]]
            if tcount[lib['typ'][k]] == 1 and t in merged:
                m[k] = merged[t]
            else:
                m[k] = base; base += 1; o[k] = True
                if tcount[lib['typ'][k]] == 1: merged[t] = m[k]
        m[lib['root']] = 0; o[lib['root']] = li == 0
        sh_id.append(m); own.append(o)
    nshared = base
    proj_off = []; pidx = []
    for li, lib in enumerate(libs):
        pj = np.nonzero(lib['proj'])[0]; pi = np.full(glib.n_of(lib), -1, np.int64); pi[pj] = np.arange(len(pj))
        proj_off.append(base); pidx.append(pi); base += S[li] * len(pj)
    N = base
    log('strata per template %s; keys: shared %d, total %d' % (S, nshared, N))
    # ---- per-key attributes
    typ = np.zeros(N, np.uint16); ov = np.zeros(N, bool); lk = np.zeros(N, bool)
    size = np.zeros(N, np.uint32); hb = np.zeros(N, np.uint8); u36 = np.zeros(N, np.uint16); u38 = np.zeros(N, np.uint16)
    tmpl = np.zeros(N, np.int32); tlib = np.zeros(N, np.uint8); stratum = np.full(N, -1, np.int32); in_main = np.zeros(N, bool)
    def fill(dst, li, src_ix):
        lib = libs[li]
        typ[dst] = tmap[li][lib['typ'][src_ix]]; ov[dst] = lib['ov'][src_ix]; lk[dst] = lib['lk'][src_ix]
        size[dst] = lib['size'][src_ix]; hb[dst] = lib['hb'][src_ix]; u36[dst] = lib['u36'][src_ix]; u38[dst] = lib['u38'][src_ix]
        tmpl[dst] = src_ix; tlib[dst] = li; in_main[dst] = lib['in_main'][src_ix]
    for li, lib in enumerate(libs):
        ix = np.nonzero(own[li])[0]; fill(sh_id[li][ix], li, ix)
    for li, lib in enumerate(libs):
        pj = np.nonzero(lib['proj'])[0]
        for s in range(S[li]):
            dst = proj_off[li] + s * len(pj) + np.arange(len(pj)); fill(dst, li, pj); stratum[dst] = s
    # ---- edges
    src_all = []; dst_all = []; redrawn = 0; moved_n = 0
    for li, lib in enumerate(libs):
        n = glib.n_of(lib); ip, ind = lib['indptr'], lib['indices']
        es = np.repeat(np.arange(n), np.diff(ip)); ed = ind.astype(np.int64)
        sh = sh_id[li] >= 0; proj = lib['proj']; lab = lib['label']; root = lib['root']
        npj = int(proj.sum()); off = proj_off[li]
        # (a) shared/root -> shared: once
        a = sh[es] & sh[ed]
        src_all.append(sh_id[li][es[a]]); dst_all.append(sh_id[li][ed[a]])
        # (b) project -> shared: once per stratum
        b = proj[es] & sh[ed]
        for s in range(S[li]):
            src_all.append(off + s * npj + pidx[li][es[b]]); dst_all.append(sh_id[li][ed[b]])
        # shared (non-root) -> project would break the tier split
        bad = sh[es] & proj[ed] & (es != root)
        assert not bad.any(), 'shared key depends on a project key'
        # (c) project/root -> project: rewired within class (parent type, child type, child label)
        c = proj[ed]
        cs, cd = es[c], ed[c]
        ptyp = lib['typ'][cs].astype(np.int64); ctyp = lib['typ'][cd].astype(np.int64); clab = lab[cd].astype(np.int64)
        cls = (ptyp * 4096 + ctyp) * 65536 + clab
        fixed_t = fixed if fixed is not None else {'dirs': ANALYSIS_TYPES + EXEC_TYPES, 'source': ANALYSIS_TYPES + EXEC_TYPES, 'exec': ANALYSIS_TYPES, 'all': ()}[rewire]
        fx = np.isin(ctyp, [i for i, t in enumerate(lib['vocab']) if t in fixed_t])
        if rewire == 'dirs':   # also keep which files an action reads; re-draw the directory tree and the loading tier's reads
            fx |= np.isin(ptyp, [i for i, t in enumerate(lib['vocab']) if t in ACTION_READERS])
        cls = np.where(fx, -1 - np.arange(len(cls), dtype=np.int64), cls)   # a class of its own: kept as in the template
        isroot = cs == root
        E = len(cs)
        # base rank of every stub within its class: by the DFS position of the template child (in-stub and out-stub
        # of a template edge share it, so zero noise reproduces the template); the noise of width `local` (in stubs)
        # moves each child end among its neighbours; local=None draws uniformly within the class
        bo = np.lexsort((np.arange(E), lib['pos'][cd], cls)); brank = np.empty(E, np.float64)
        _, gs0, gc0 = np.unique(cls[bo], return_index=True, return_counts=True)
        brank[bo] = np.arange(E) - np.repeat(gs0, gc0)
        # class groups (stable order) for the duplicate repair
        cord = np.argsort(cls, kind='stable'); cpos = np.empty(E, np.int64); cpos[cord] = np.arange(E)
        ucls, gstart, gcnt = np.unique(cls[cord], return_index=True, return_counts=True)
        gi = np.searchsorted(ucls, cls); g_start = gstart[gi]; g_len = gcnt[gi]
        # stub arrays over all strata: stratum s, template edge e
        srcs = np.empty(S[li] * E, np.int64); dsts = np.empty(S[li] * E, np.int64)
        cross = rng.random(S[li] * E) < mix if mix > 0 else np.zeros(S[li] * E, bool)
        cross[np.tile(fx, S[li])] = False     # kept edges cross strata per anchor pair, below
        an = lib['anchor']; ga = np.where(an[cs] >= 0, an[cs], cs).astype(np.uint64); gb = np.where(an[cd] >= 0, an[cd], cd).astype(np.uint64)
        rep_left = 0
        for s in range(S[li]):
            sl = slice(s * E, (s + 1) * E)
            psrc = np.where(isroot, 0, off + s * npj + pidx[li][np.maximum(cs, 0)])
            srcs[sl] = psrc
            # child ends of the local (non-cross) stubs permuted within class
            loc = ~cross[sl]
            ei = np.nonzero(loc)[0]
            if local is None:
                k1 = rng.random(len(ei)); k2 = rng.random(len(ei))
            else:
                k1 = brank[ei] + rng.normal(0, local, len(ei)); k2 = brank[ei] + rng.normal(0, local, len(ei))
            o1 = np.lexsort((k1, cls[ei]))            # out-stubs grouped by class, ordered by noisy rank
            o2 = np.lexsort((k2, cls[ei]))            # in-stubs grouped by class, independent noise
            d = np.full(E, -1, np.int64)
            d[ei[o1]] = off + s * npj + pidx[li][cd[ei[o2]]]
            # repair: a key whose two stubs drew the same child swaps one of them with a random stub of the class
            for _ in range(30):
                o = np.lexsort((d, psrc)); dupm = np.zeros(E, bool)
                dupm[o[1:]] = (psrc[o[1:]] == psrc[o[:-1]]) & (d[o[1:]] == d[o[:-1]]) & (d[o[1:]] >= 0) & loc[o[1:]]
                du = np.nonzero(dupm)[0]
                if len(du) == 0: break
                part = cord[g_start[du] + (rng.random(len(du)) * g_len[du]).astype(np.int64)]
                ok = loc[part] & (part != du)
                du = du[ok]; part = part[ok]
                _, first = np.unique(np.concatenate([du, part]), return_index=True)   # avoid overlapping swaps
                sel = np.zeros(len(du) * 2, bool); sel[first] = True; m = sel[:len(du)] & sel[len(du):]
                du = du[m]; part = part[m]
                # only swaps that do not create another duplicate: the partner's child must be new to the key, and the
                # duplicated child new to the partner's key
                ek = np.sort(psrc * np.int64(N) + d)
                def has(a_, b_):
                    q = a_ * np.int64(N) + b_; i_ = np.searchsorted(ek, q); i_[i_ >= len(ek)] = 0; return ek[i_] == q
                good = ~has(psrc[du], d[part]) & ~has(psrc[part], d[du])
                du = du[good]; part = part[good]
                d[du], d[part] = d[part].copy(), d[du].copy()
            rep_left += len(du) if len(du) else 0
            if mix > 0 and S[li] > 1 and fx.any():
                # a kept edge goes to another stratum's copy of its child when its (source anchor, child anchor) pair
                # is drawn; the pair gets one cyclic shift of the strata, so every copy of the child keeps its number of
                # parents, and all edges between the two anchors move together (VisibleTarget and TargetProviders of one
                # dependency stay consistent)
                h = _mix64((ga * np.uint64(0x9E3779B97F4A7C15)) ^ gb ^ np.uint64(seed * 0x632BE59BD9B4E019 & 0xFFFFFFFFFFFFFFFF))
                mv = fx & ((h >> np.uint64(11)).astype(np.float64) / 2.0**53 < mix) & ~isroot
                if mv.any():
                    sh = 1 + (_mix64(h[mv]) % np.uint64(S[li] - 1)).astype(np.int64)
                    d[mv] = off + ((s + sh) % S[li]) * npj + pidx[li][cd[mv]]
            dsts[sl] = d
        if mix > 0 and cross.any():
            ci = np.nonzero(cross)[0]; e = ci % E; s = ci // E
            if local is None: k1 = rng.random(len(ci)); k2 = rng.random(len(ci))
            else: k1 = brank[e] + rng.normal(0, local, len(ci)); k2 = brank[e] + rng.normal(0, local, len(ci))
            o1 = np.lexsort((k1, cls[e])); o2 = np.lexsort((k2, cls[e]))
            dsts[ci[o1]] = off + s[o2] * npj + pidx[li][cd[e[o2]]]
        src_all.append(srcs); dst_all.append(dsts)
        moved = float((dsts[:E] != off + pidx[li][cd]).mean()) if S[li] else 0.0
        redrawn += int((~fx).sum()) * S[li]; moved_n += int(round(moved * E)) * S[li]
        log('template %s: %d strata, %d rewired edges per stratum, mix %.3f, local %s; %.1f%% of stratum-0 edges moved' % (lib['name'], S[li], E, mix, local, 100 * moved))
    src = np.concatenate(src_all); dst = np.concatenate(dst_all); del src_all, dst_all
    # CSR, dropping duplicate edges (two stubs of one key matched to the same child)
    o = np.lexsort((dst, src)); src = src[o]; dst = dst[o]
    keep = np.ones(len(src), bool); keep[1:] = (src[1:] != src[:-1]) | (dst[1:] != dst[:-1])
    dup = int((~keep).sum()); src = src[keep]; dst = dst[keep]
    indptr = np.zeros(N + 1, np.int64); np.cumsum(np.bincount(src, minlength=N), out=indptr[1:])
    fp = rng.permutation(np.uint32(min(N * 4, 2**32 - 1)))[:N].astype(np.uint32) if N < 2**30 else rng.integers(0, 2**32, N, dtype=np.uint32)
    gg = dict(vocab=vocab, typ=typ, indptr=indptr, indices=dst.astype(np.int32), ov=ov, lk=lk, size=size, hb=hb, u36=u36, u38=u38,
              fp=fp, tmpl=tmpl, tlib=tlib, stratum=stratum, in_main=in_main,
              main_root=[int(sh_id[li][lib['main_root']]) for li, lib in enumerate(libs)],
              templates=[lib['name'] for lib in libs], strata=S, mix=mix, seed=seed, local=local, rewire=rewire, duplicate_edges_dropped=dup,
              shared_keys=int(nshared), edges_redrawn=redrawn / max(1, len(dst)), edges_moved=moved_n / max(1, len(dst)), hub=[int(lib['hub']) for lib in libs])
    log('generated %d keys, %d edges (%d duplicate edges dropped)' % (N, len(dst), dup))
    return gg

def load_lib(name, hub=1000):
    G = os.path.dirname(os.path.abspath(__file__)) + '/'
    p = G + 'lib/%s.h%d.lib.npz' % (name, hub)
    if os.path.exists(p): return glib.load(p)
    lib = analyze(glib.load(G + 'lib/%s.npz' % name), hub=hub)
    glib.save(lib, p); return lib

if __name__ == '__main__':
    ap = argparse.ArgumentParser()
    ap.add_argument('out'); ap.add_argument('--lib', action='append', required=True)
    ap.add_argument('--keys', type=float); ap.add_argument('--scale', type=int)
    ap.add_argument('--mix', type=float, default=0.0); ap.add_argument('--hub', type=int, default=1000)
    ap.add_argument('--seed', type=int, default=1); ap.add_argument('--bin')
    ap.add_argument('--local', type=float, default=200.0, help='locality window in stubs; <0: uniform within class')
    ap.add_argument('--rewire', default='dirs', choices=('dirs', 'source', 'exec', 'all'),
                    help='which project-tier edges are re-drawn within a stratum: dirs (default: the directory tree and the loading tier\'s reads of it; the target graph, the action graph and the files each action reads are the template\'s), source (also which files actions read), exec (also the execution tier), all (every project edge)')
    a = ap.parse_args()
    libs = []; ws = []
    for x in a.lib:
        nm, _, w = x.partition(':'); libs.append(load_lib(nm, a.hub)); ws.append(float(w or 1))
    t = time.time()
    gg = generate(libs, ws, scale=a.scale, keys=int(a.keys) if a.keys else None, mix=a.mix, seed=a.seed, local=None if a.local < 0 else a.local, rewire=a.rewire)
    print('generation %.0fs' % (time.time() - t))
    glib.save(gg, a.out)
    if a.bin: glib.write_bin(gg, a.bin)
