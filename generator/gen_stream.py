#!/usr/bin/env python3
"""10^8-key graphs: gen.py's model, one template, written stratum by stratum to a compact format without holding
the graph in memory. Differences from gen.py: rewire=dirs only, no cross-stratum pool for re-drawn edges (mixing only moves kept
analysis-tier edges, by anchor pair, which is computed per stratum), one template.

Output directory:
  meta.json        vocab, key layout ([root + shared keys][stratum 0 project keys][stratum 1] ...), template name
  template.npz     the analysed template (gen.load_lib): per-key attributes of every generated key follow from it
                   (shared key i -> template key shared_ix[i]; stratum s, project key j -> template key proj_ix[j])
  outdeg.u16.gz    out-degree per key, uint16
  deps.i32.gz      dependency ids, int32, rows in key order
  stats.json       counts, degree distributions, one-parent share (streamed)
usage: gen_stream.py <outdir> --lib bbs --scale 500 [--mix 0] [--seed 1] [--local 200]
"""
import sys, os, json, gzip, time, argparse, shutil, numpy as np
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import glib, gen

def main():
    ap = argparse.ArgumentParser(); ap.add_argument('out'); ap.add_argument('--lib', required=True); ap.add_argument('--scale', type=int, required=True)
    ap.add_argument('--mix', type=float, default=0.0); ap.add_argument('--seed', type=int, default=1); ap.add_argument('--local', type=float, default=200.0)
    a = ap.parse_args(); os.makedirs(a.out, exist_ok=True); t0 = time.time()
    lib = gen.load_lib(a.lib); S = a.scale; rng = np.random.default_rng(a.seed)
    n = glib.n_of(lib); ip, ind = lib['indptr'], lib['indices']; V = lib['vocab']; typ = lib['typ']
    root = lib['root']; sh = lib['shared'].copy(); proj = lib['proj']
    shared_ix = np.concatenate([[root], np.nonzero(sh)[0]]); sid = np.full(n, -1, np.int64); sid[shared_ix] = np.arange(len(shared_ix))
    proj_ix = np.nonzero(proj)[0]; pidx = np.full(n, -1, np.int64); pidx[proj_ix] = np.arange(len(proj_ix))
    nsh = len(shared_ix); npj = len(proj_ix); N = nsh + S * npj; off = nsh
    es = np.repeat(np.arange(n), np.diff(ip)); ed = ind.astype(np.int64); shm = sid >= 0
    # rows of shared keys (root's project edges added per stratum below)
    a_ = shm[es] & shm[ed]
    c = proj[ed]; cs, cd = es[c], ed[c]
    isroot = cs == root
    ptyp = typ[cs].astype(np.int64); ctyp = typ[cd].astype(np.int64); clab = lib['label'][cd].astype(np.int64)
    cls = (ptyp * 4096 + ctyp) * 65536 + clab
    fx = np.isin(ctyp, [i for i, t in enumerate(V) if t in gen.ANALYSIS_TYPES + gen.EXEC_TYPES])   # rewire='dirs' (gen.py's default)
    fx |= np.isin(ptyp, [i for i, t in enumerate(V) if t in gen.ACTION_READERS])
    cls = np.where(fx, -1 - np.arange(len(cls), dtype=np.int64), cls)
    E = len(cs)
    bo = np.lexsort((np.arange(E), lib['pos'][cd], cls)); brank = np.empty(E)
    _, gs0, gc0 = np.unique(cls[bo], return_index=True, return_counts=True); brank[bo] = np.arange(E) - np.repeat(gs0, gc0)
    cord = np.argsort(cls, kind='stable'); ucls, gstart, gcnt = np.unique(cls[cord], return_index=True, return_counts=True)
    gi = np.searchsorted(ucls, cls); g_start = gstart[gi]; g_len = gcnt[gi]
    an = lib['anchor']; ga = np.where(an[cs] >= 0, an[cs], cs).astype(np.uint64); gb = np.where(an[cd] >= 0, an[cd], cd).astype(np.uint64)
    b_ = proj[es] & shm[ed]; bsrc = pidx[es[b_]]; bdst = sid[ed[b_]]
    nonroot = ~isroot; csrc_local = pidx[np.where(isroot, proj_ix[0], cs)]
    # streamed statistics
    indeg = np.zeros(N, np.int32); outdeg_hist = np.zeros(65536, np.int64); dup_total = 0; edges = 0
    fo = gzip.open(a.out + '/outdeg.u16.gz', 'wb', compresslevel=1); fd = gzip.open(a.out + '/deps.i32.gz', 'wb', compresslevel=1)
    # shared rows: shared->shared edges, plus the root's project children in every stratum
    root_proj = []
    def stratum_edges(s):
        loc = np.ones(E, bool)
        k1 = brank + rng.normal(0, a.local, E); k2 = brank + rng.normal(0, a.local, E)
        o1 = np.lexsort((k1, cls)); o2 = np.lexsort((k2, cls))
        d = np.empty(E, np.int64); d[o1] = off + s * npj + pidx[cd[o2]]
        psrc = np.where(isroot, -1, off + s * npj + csrc_local)
        ek_n = np.int64(N)
        for _ in range(30):
            o = np.lexsort((d, psrc)); dupm = np.zeros(E, bool)
            dupm[o[1:]] = (psrc[o[1:]] == psrc[o[:-1]]) & (d[o[1:]] == d[o[:-1]])
            du = np.nonzero(dupm)[0]
            if len(du) == 0: break
            part = cord[g_start[du] + (rng.random(len(du)) * g_len[du]).astype(np.int64)]
            ok = part != du; du = du[ok]; part = part[ok]
            _, first = np.unique(np.concatenate([du, part]), return_index=True)
            sel = np.zeros(len(du) * 2, bool); sel[first] = True; m = sel[:len(du)] & sel[len(du):]
            du = du[m]; part = part[m]
            ek = np.sort(psrc * ek_n + d)
            def has(a_, b_):
                q = a_ * ek_n + b_; i_ = np.searchsorted(ek, q); i_[i_ >= len(ek)] = 0; return ek[i_] == q
            good = ~has(psrc[du], d[part]) & ~has(psrc[part], d[du]); du = du[good]; part = part[good]
            d[du], d[part] = d[part].copy(), d[du].copy()
        if a.mix > 0 and S > 1:
            h = gen._mix64((ga * np.uint64(0x9E3779B97F4A7C15)) ^ gb ^ np.uint64(a.seed * 0x632BE59BD9B4E019 & 0xFFFFFFFFFFFFFFFF))
            mv = fx & ((h >> np.uint64(11)).astype(np.float64) / 2.0**53 < a.mix) & ~isroot
            sh_ = 1 + (gen._mix64(h[mv]) % np.uint64(S - 1)).astype(np.int64)
            d[mv] = off + ((s + sh_) % S) * npj + pidx[cd[mv]]
        return psrc, d
    # first pass for the root row needs every stratum's root edges: the root's project children are fixed classes or
    # re-drawn classes with a single member in practice; draw them up front with their own generator
    rs = np.random.default_rng(a.seed + 1)
    for s in range(S):
        rp = cd[isroot]; root_proj.append(off + s * npj + pidx[rp])
    rows_sh = [[] for _ in range(nsh)]
    for x, y in zip(sid[es[a_]], sid[ed[a_]]): rows_sh[x].append(y)
    rows_sh[0].extend(np.concatenate(root_proj).tolist())
    for r in rows_sh:
        r = np.unique(np.array(r, np.int64)); fo.write(np.array([len(r)], '<u2').tobytes()); fd.write(r.astype('<i4').tobytes())
        np.add.at(indeg, r, 1); outdeg_hist[len(r)] += 1; edges += len(r)
    for s in range(S):
        psrc, d = stratum_edges(s)
        m = ~isroot
        src = np.concatenate([off + s * npj + bsrc, psrc[m]]); dst = np.concatenate([bdst, d[m]])
        o = np.lexsort((dst, src)); src = src[o]; dst = dst[o]
        keep = np.ones(len(src), bool); keep[1:] = (src[1:] != src[:-1]) | (dst[1:] != dst[:-1]); dup_total += int((~keep).sum())
        src = src[keep]; dst = dst[keep]
        od = np.bincount(src - (off + s * npj), minlength=npj)
        fo.write(od.astype('<u2').tobytes()); fd.write(dst.astype('<i4').tobytes())
        np.add.at(indeg, dst, 1); outdeg_hist[:od.max() + 1] += np.bincount(od); edges += len(dst)
        if s % 50 == 0: print('stratum %d/%d %.0fs' % (s, S, time.time() - t0), flush=True)
    fo.close(); fd.close()
    shutil.copy(gen.os.path.dirname(gen.os.path.abspath(gen.__file__)) + '/lib/%s.h%d.lib.npz' % (a.lib, lib['hub']), a.out + '/template.npz')
    tc = np.bincount(typ[shared_ix], minlength=len(V)) + S * np.bincount(typ[proj_ix], minlength=len(V))
    def pct_hist(h, qs=(50, 90, 99, 100)):
        c = np.cumsum(h); tot = c[-1]; return {str(q): int(np.searchsorted(c, tot * q / 100 if q < 100 else tot)) for q in qs}
    ih = np.bincount(indeg)
    st = dict(keys=int(N), edges=int(edges), duplicate_edges_dropped=dup_total, one_parent_share=float((indeg == 1).mean()), roots=int((indeg == 0).sum()),
              outdeg_mean=edges / N, outdeg=pct_hist(outdeg_hist), indeg=pct_hist(ih), depth_bound=int(lib['label'].max()),
              types={V[i]: int(tc[i]) for i in np.argsort(-tc) if tc[i]}, seconds=round(time.time() - t0),
              bytes={f: os.path.getsize(a.out + '/' + f) for f in ('outdeg.u16.gz', 'deps.i32.gz')})
    json.dump(dict(vocab=V, keys=int(N), shared=int(nsh), project_per_stratum=int(npj), strata=S, template=a.lib, mix=a.mix, seed=a.seed, local=a.local,
                   layout='[root + shared keys (template ids in shared_ix of template.npz order: root first, then shared keys in template order)] then S strata of the template project keys in template order'),
              open(a.out + '/meta.json', 'w'))
    json.dump(st, open(a.out + '/stats.json', 'w'), indent=1)
    print(json.dumps({k: v for k, v in st.items() if k != 'types'}))

if __name__ == '__main__':
    main()
