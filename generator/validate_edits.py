#!/usr/bin/env python3
"""Check the edit model against the recorded commits of the two Go walks (refgraphs/step1/an/{bbs,bon}).

For each chosen step: the recorded changed set (this build against the previous one) and R edit-model draws of
the step's class, on the same graph; F6 stage 5 and today for each, by the Go model.
usage: validate_edits.py [R]    -> out/validate_edits.json, printed table
"""
import sys, os, json, glob, subprocess, re, numpy as np, collections
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import glib, edits
G = os.path.dirname(os.path.abspath(__file__)) + '/'; W = G + 'work/ve/'; os.makedirs(W, exist_ok=True); os.makedirs(G + 'out', exist_ok=True)
A = '/home/user/bench92/refgraphs/step1/an/'
R = int(sys.argv[1]) if len(sys.argv) > 1 else 5
STEPS = {'bbs': ['s01_build_37e65fd', 's04_build_dc369a9', 's08_build_aaf8042', 's05_src_9d99423', 's09_src_b1c48c7', 's11_src_42d3649',
                 's07_module_12a331c', 's06_module_9944493', 's12_bzl_rev8b8786c', 's14_bzl_synth_comment'],
         'bon': ['s01_build_4a006c74', 's06_build_fdedd1eb', 's05_src_812c21c4', 's08_src_cb6d95eb', 's09_module_3eb694de', 's20_bzl_rev67dbaccc']}
CLS = {'build': 'BUILD', 'src': 'source', 'module': 'MODULE', 'bzl': 'bzl', 'dep': 'MODULE'}
CLS_STEP = {'bbs/s12_bzl_rev8b8786c': 'bzl_macro', 'bbs/s14_bzl_synth_comment': 'bzl'}
RX = re.compile(r'^(today|stage 4|stage 5)\S*.*? resolves=\s*(\d+)')

def run_go(binp, scen):
    args = [G + 'f6', '-only', 'today,stage 5'] + sum([['-scen', '%s=%s' % (k, v)] for k, v in scen], []) + [binp]
    out = subprocess.run(args, capture_output=True, text=True, check=True).stdout
    res = {}; cur = None
    for l in out.split('\n'):
        if l.startswith('--- '): cur = l[4:]; res[cur] = {}
        m = RX.match(l)
        if m and cur is not None: res[cur][m.group(1)] = int(m.group(2))
    return res

def main():
    out = {}
    for walk, steps in STEPS.items():
        allsteps = sorted(os.path.basename(p)[:-len('.full.txt.gz')] for p in glob.glob(A + walk + '/*.full.txt.gz'))
        for st in steps:
            i = allsteps.index(st); prev = allsteps[i - 1]
            g = glib.read_full(A + walk + '/' + st + '.full.txt.gz', keep_names=True, keep_fp_hex=True)
            p = glib.read_full(A + walk + '/' + prev + '.full.txt.gz', keep_names=True, keep_fp_hex=True)
            ch = glib.changed_between(g, p); del p
            g['rank'] = glib.rank_sim(g); g['recorded_changed'] = ch
            binp = W + walk + '.bin.gz'; glib.write_bin(g, binp, rank=g['rank'])
            names = g.pop('names'); g.pop('fphex')
            cls = CLS_STEP.get(walk + '/' + st, CLS[st.split('_')[1]])
            em = edits.EditModel(g)
            scen = [('recorded', W + 'rec.ch')]; glib.write_changed(ch, W + 'rec.ch')
            sizes = {}
            for r in range(R):
                c, info = em.edit(cls, seed=r)
                f = W + 'e%d.ch' % r; glib.write_changed(c, f); scen.append(('model%d' % r, f)); sizes['model%d' % r] = int(c.sum())
            res = run_go(binp, scen)
            rec = res['recorded']; mod = [res['model%d' % r]['stage 5'] for r in range(R)]
            typ = g['typ']; V = g['vocab']
            row = dict(walk=walk, step=st, cls=cls, recorded_changed=int(ch.sum()), recorded_stage5=rec['stage 5'], recorded_today=rec['today'],
                       model_stage5=mod, model_stage5_median=float(np.median(mod)), model_today_median=float(np.median([res['model%d' % r]['today'] for r in range(R)])),
                       model_changed=[sizes['model%d' % r] for r in range(R)],
                       recorded_by_type=dict(collections.Counter(V[t] for t in typ[ch]).most_common(10)))
            c0, _ = em.edit(cls, seed=0)
            row['model_by_type'] = dict(collections.Counter(V[t] for t in typ[c0]).most_common(10))
            out['%s/%s' % (walk, st)] = row
            print('%-4s %-22s %-7s recorded changed %4d stage5 %7d | model changed %s stage5 median %7d range %d-%d' % (
                walk, st, cls, row['recorded_changed'], row['recorded_stage5'], row['model_changed'], row['model_stage5_median'], min(mod), max(mod)), flush=True)
            del g, names
    json.dump(out, open(G + 'out/validate_edits.json', 'w'), indent=1)

if __name__ == '__main__':
    main()
