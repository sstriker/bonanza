#!/usr/bin/env python3
"""Compact graph representation shared by the generator, the statistics and the fast F6 model.

A graph is a dict of numpy arrays (saved with save()/load(), zlib-compressed .npz):
  vocab    list of type names (short form, as sim.py prints them)
  typ      uint16[n]   index into vocab
  indptr   int64[n+1]  CSR of direct dependencies (deps of key i are indices[indptr[i]:indptr[i+1]])
  indices  int32[m]
  ov, lk   bool[n]     override flag, lookup flag (sim.py: f[3], f[2])
  size     uint32[n]   value size (24 bits), as packed in the DependenciesHashRecord
  hb       uint8[n]    byte 35 of the record (sim.py's first rank component)
  u38,u36  uint16[n]   the two 16-bit fields (second and third rank components)
  fp       uint32[n]   tiebreak/identity part of the fingerprint (random for generated graphs)
Keys are integers 0..n-1; for recorded graphs the original key references are kept in 'names' when asked.
"""
import numpy as np, gzip, struct, os, io, json

def _open(p):
    return gzip.open(p, 'rt') if p.endswith('.gz') else open(p)

def short(t):
    return t.replace('bonanza.model.analysis.', '').replace('.Key', '')

def read_full(p, keep_names=False, keep_fp_hex=False):
    """Read a graph in the recorder's .full.txt format (one line per key: key type lookup override fingerprint deps)."""
    names = []; tix = {}; vocab = []; typ = []; ov = []; lk = []; fph = []; dl = []
    for line in _open(p):
        f = line.rstrip('\n').split(' ')
        names.append(f[0]); t = short(f[1])
        if t not in tix: tix[t] = len(vocab); vocab.append(t)
        typ.append(tix[t]); lk.append(f[2] == '1'); ov.append(f[3] == '1'); fph.append(f[4])
        dl.append(f[5] if len(f) > 5 else '')
    idx = {k: i for i, k in enumerate(names)}; n = len(names)
    indptr = np.zeros(n + 1, np.int64); ind = []
    for i, s in enumerate(dl):
        if s:
            ds = [idx[d] for d in sorted(set(d for d in s.split(',') if d and d != names[i] and d in idx))]
            ind.extend(ds); indptr[i + 1] = len(ds)
    np.cumsum(indptr, out=indptr)
    raw = np.frombuffer(bytes.fromhex(''.join(x[64:80] for x in fph)), np.uint8).reshape(n, 8)
    tail = np.frombuffer(bytes.fromhex(''.join(x[56:64] for x in fph)), np.uint32)
    g = dict(vocab=vocab, typ=np.array(typ, np.uint16), indptr=indptr, indices=np.array(ind, np.int32),
             ov=np.array(ov, bool), lk=np.array(lk, bool),
             size=(raw[:, 0].astype(np.uint32) | (raw[:, 1].astype(np.uint32) << 8) | (raw[:, 2].astype(np.uint32) << 16)),
             hb=raw[:, 3].copy(), u36=raw[:, 4].astype(np.uint16) | (raw[:, 5].astype(np.uint16) << 8),
             u38=raw[:, 6].astype(np.uint16) | (raw[:, 7].astype(np.uint16) << 8), fp=tail.copy())
    if keep_names: g['names'] = names
    if keep_fp_hex: g['fphex'] = fph
    return g

def n_of(g): return len(g['typ'])

def save(g, p):
    a = {k: v for k, v in g.items() if isinstance(v, np.ndarray)}
    a['_vocab'] = np.array(json.dumps(g['vocab']))
    meta = {k: v for k, v in g.items() if not isinstance(v, np.ndarray) and k not in ('vocab', 'names', 'fphex')}
    a['_meta'] = np.array(json.dumps(meta))
    np.savez_compressed(p, **a)

def load(p):
    z = np.load(p, allow_pickle=False)
    g = {k: z[k] for k in z.files if not k.startswith('_')}
    g['vocab'] = json.loads(str(z['_vocab'])); g.update(json.loads(str(z['_meta'])))
    return g

def fingerprint_hex(g, i, salt=0):
    """40-byte record as hex. Bytes 0-3: fp big-endian (so sim.py's raw-bytes tiebreak orders like fp), 4-31: derived
    from (i, salt) so a changed key (salt != 0) gets a different record with the same rank, 32-39: size/height/degree
    fields as recorded (or sampled)."""
    s = int(g['size'][i]); h = int(g['hb'][i])
    head = struct.pack('>I', int(g['fp'][i])) + struct.pack('<QQQI', (i * 0x9E3779B97F4A7C15) & (2**64 - 1), (salt * 0x632BE59BD9B4E019) & (2**64 - 1), (i ^ salt) & (2**64 - 1), salt & 0xffffffff)
    tail = struct.pack('<I', (s & 0xffffff) | (h << 24)) + struct.pack('<HH', int(g['u36'][i]), int(g['u38'][i]))
    return (head + tail).hex()

def write_full(g, p, changed=None, salt=1):
    """Write g in the .full.txt format. Keys whose 'changed' flag is set get a different fingerprint (salt)."""
    n = n_of(g); vocab = g['vocab']; ip = g['indptr']; ind = g['indices']
    kn = ['k%08x' % i for i in range(n)]
    with (gzip.open(p, 'wt', compresslevel=1) if p.endswith('.gz') else open(p, 'w')) as f:
        for i in range(n):
            ds = ind[ip[i]:ip[i + 1]]
            fph = fingerprint_hex(g, i, salt if (changed is not None and changed[i]) else 0)
            f.write('%s bonanza.model.analysis.%s.Key %d %d %s %s\n' % (kn[i], vocab[g['typ'][i]], int(g['lk'][i]), int(g['ov'][i]), fph, ','.join(kn[d] for d in ds)))

def parents_csr(g):
    n = n_of(g); ip = g['indptr']; ind = g['indices']
    src = np.repeat(np.arange(n, dtype=np.int32), np.diff(ip))
    order = np.argsort(ind, kind='stable')
    pind = src[order]; cnt = np.bincount(ind, minlength=n)
    pip = np.zeros(n + 1, np.int64); np.cumsum(cnt, out=pip[1:])
    return pip, pind

def topo_heights(g):
    """height[i] = 1 + max height of deps (leaves 1); computed by repeated relaxation in reverse topological layers (Kahn)."""
    n = n_of(g); ip = g['indptr']; ind = g['indices']
    outdeg = np.diff(ip).astype(np.int64)
    pip, pind = parents_csr(g)
    h = np.ones(n, np.int32)
    rem = outdeg.copy(); frontier = np.nonzero(rem == 0)[0]; done = 0; level = 1
    order = []
    while len(frontier):
        order.append(frontier); done += len(frontier)
        h[frontier] = level
        # parents of frontier: decrement remaining
        ps = pind[np.concatenate([np.arange(pip[k], pip[k + 1]) for k in frontier[:0]] or [np.zeros(0, np.int64)])] if False else None
        st = pip[frontier]; en = pip[frontier + 1]
        lens = en - st
        if lens.sum() == 0: break
        idxs = np.repeat(st - np.cumsum(np.concatenate([[0], lens[:-1]])), lens) + np.arange(lens.sum())
        ps = pind[idxs]
        np.subtract.at(rem, ps, 1)
        cand = np.unique(ps); frontier = cand[rem[cand] == 0]; level += 1
    assert done == n, ('cycle?', done, n)
    return h, order

def rank_sim(g):
    """sim.py's rank: position of each key when sorted by (height byte, u38, u36, size, raw record bytes)."""
    n = n_of(g)
    if 'fphex' in g:
        fh = g['fphex']; order = sorted(range(n), key=lambda i: (g['hb'][i], g['u38'][i], g['u36'][i], g['size'][i], bytes.fromhex(fh[i])))
        order = np.array(order, np.int64)
    else:
        order = np.lexsort((g['fp'], g['size'], g['u36'], g['u38'], g['hb']))
    r = np.empty(n, np.int32); r[order] = np.arange(n, dtype=np.int32); return r

def write_bin(g, p, rank=None):
    """Binary graph for the Go model (f6go): magic, n, m, vocab, typ, flags, rank, size, indptr, indices. gzip if p ends in .gz."""
    n = n_of(g); m = len(g['indices'])
    if rank is None: rank = rank_sim(g)
    f = gzip.open(p, 'wb', compresslevel=1) if p.endswith('.gz') else open(p, 'wb')
    f.write(b'F6G1' + struct.pack('<IQI', n, m, len(g['vocab'])))
    for t in g['vocab']:
        b = t.encode(); f.write(struct.pack('<H', len(b)) + b)
    f.write(np.ascontiguousarray(g['typ'], '<u2').tobytes())
    f.write((g['ov'].astype(np.uint8) | (g['lk'].astype(np.uint8) << 1)).tobytes())
    f.write(np.ascontiguousarray(rank, '<i4').tobytes()); f.write(np.ascontiguousarray(g['size'], '<u4').tobytes())
    f.write(np.ascontiguousarray(g['indptr'], '<i8').tobytes())
    ind = g['indices']
    for a in range(0, m, 1 << 24): f.write(np.ascontiguousarray(ind[a:a + (1 << 24)], '<i4').tobytes())
    f.close()

def write_changed(ch, p):
    """Changed-key set for the Go model: count then int32 indices. ch: bool array or index array."""
    ix = np.nonzero(ch)[0] if ch.dtype == bool else np.asarray(ch)
    with open(p, 'wb') as f: f.write(struct.pack('<I', len(ix)) + ix.astype('<i4').tobytes())

def changed_between(cur, prev):
    """Changed keys of cur against prev (both read with keep_names and keep_fp_hex): new keys or different record."""
    pm = dict(zip(prev['names'], prev['fphex']))
    return np.array([pm.get(k) != f for k, f in zip(cur['names'], cur['fphex'])], bool)

def back_edges(g, first=None):
    """Edges that close a cycle in an iterative DFS from `first` (the root: every key keeps its DFS-tree parent), then
    from every key in index order.
    Returns a bool mask over g['indices']. Translated graphs have a few TargetProviders<->ConfiguredTarget cycles."""
    n = n_of(g); ip = g['indptr']; ind = g['indices']
    color = np.zeros(n, np.int8); back = np.zeros(len(ind), bool)
    ipl = ip.tolist(); indl = ind.tolist(); col = color
    for r in ([first] if first is not None else []) + list(range(n)):
        if col[r]: continue
        col[r] = 1; st = [r]; pos = [ipl[r]]
        while st:
            k = st[-1]; i = pos[-1]
            if i < ipl[k + 1]:
                pos[-1] = i + 1; d = indl[i]
                c = col[d]
                if c == 1: back[i] = True
                elif c == 0: col[d] = 1; st.append(d); pos.append(ipl[d])
            else:
                col[k] = 2; st.pop(); pos.pop()
    return back

def drop_edges(g, mask):
    """Copy of g without the edges where mask is True."""
    n = n_of(g); ip = g['indptr']; ind = g['indices']
    src = np.repeat(np.arange(n), np.diff(ip)); keep = ~mask
    h = dict(g); h['indices'] = ind[keep]
    h['indptr'] = np.zeros(n + 1, np.int64); np.cumsum(np.bincount(src[keep], minlength=n), out=h['indptr'][1:])
    return h
