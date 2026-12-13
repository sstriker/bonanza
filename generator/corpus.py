#!/usr/bin/env python3
"""The real graphs the generator is calibrated on, converted once to glib's compact format (lib/<name>.npz).

usage: corpus.py [name ...]     (default: all)
Each entry: graph file, the previous graph of a recorded edit if there is one (for the changed set), kind.
"""
import sys, os, numpy as np, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__))); import glib
R = '/home/user/bench92/refgraphs/'; E = '/home/user/bench92/refgraphs-envoy-llvm/refgraphs/results/'
G = os.path.dirname(os.path.abspath(__file__)) + '/'
CORPUS = {
    # name: (graph, previous graph or None, kind, language family, what it is)
    'bbs':      ('/home/user/bench92/graphs/bbs2/edit2.full.txt', '/home/user/bench92/graphs/bbs2/edit1.full.txt', 'recorded', 'Go', 'bb-storage //cmd/bb_storage (gate recording)'),
    'bon':      (R + 'step1/an/bon/s05_src_812c21c4.full.txt.gz', R + 'step1/an/bon/s04_build_1a9fcfcd.full.txt.gz', 'recorded', 'Go', 'Bonanza //cmd/bonanza_builder (step 1 walk, source commit 812c21c4)'),
    'bazel':    (R + 'corpus/out_bazel/tr/s00_71e2e775c.lo.full.txt.gz', None, 'translated', 'Java', 'Bazel //src:bazel, analysis'),
    'ic':       (R + 'corpus/out_ic/tr/s00_9b216c58c.lo.full.txt.gz', None, 'translated', 'Rust', 'dfinity/ic //rs/replica:replica, analysis'),
    'selenium': (R + 'corpus/out_selenium/tr/s00_9eeb3cf11.lo.full.txt.gz', None, 'translated', 'polyglot', 'Selenium, five targets, analysis'),
    'envoy':    (G + 'work/envoy_s00.lo.full.txt.gz', None, 'translated', 'C++', 'Envoy //source/exe:envoy-static, analysis (re-translated here)'),
    'envoy_full': (E + 'envoy_full/tr/s00_4d4bc6155.lo.full.txt.gz', None, 'translated', 'C++', 'Envoy, six libraries, full build'),
    'llvm':     (E + 'llvm/tr/s00_c23b95fa7.lo.full.txt.gz', None, 'translated', 'C++', 'LLVM @llvm-project//clang:clang, analysis'),
    'llvm_full': (E + 'llvm_full/tr/s00_c23b95fa7.lo.full.txt.gz', None, 'translated', 'C++', 'LLVM Object + InstCombine, full build'),
}
def prepare(name):
    path, prevp, kind, lang, desc = CORPUS[name]
    out = G + 'lib/' + name + '.npz'
    if os.path.exists(out): return glib.load(out)
    t = time.time()
    g = glib.read_full(path, keep_names=prevp is not None, keep_fp_hex=True)
    g['rank'] = glib.rank_sim(g)
    g['fp'] = np.array([int(x[:8], 16) for x in g['fphex']], np.uint32)
    if prevp:
        p = glib.read_full(prevp, keep_names=True, keep_fp_hex=True)
        g['recorded_changed'] = glib.changed_between(g, p)
        del p
    g.pop('names', None); g.pop('fphex', None)
    g.update(name=name, kind=kind, lang=lang, desc=desc, source=path)
    os.makedirs(G + 'lib', exist_ok=True); glib.save(g, out)
    print(name, glib.n_of(g), 'keys', len(g['indices']), 'edges', '%.0fs' % (time.time() - t), flush=True)
    return g
if __name__ == '__main__':
    for nm in (sys.argv[1:] or [k for k in CORPUS if os.path.exists(CORPUS[k][0])]): prepare(nm)
