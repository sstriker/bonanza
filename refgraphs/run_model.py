#!/usr/bin/env python3
"""Run the F6 model (readcost/f6/sim.py + sim_final.py, unmodified sources) on any pair of graphs.

usage: run_model.py <current.full.txt> <previous.full.txt> <workdir>
The model scripts hard-code the recorded bb-storage paths and cache #92 layouts as hn*.pkl in the current directory;
this wrapper substitutes the two paths in memory and runs in <workdir> so every graph pair has its own caches.
"""
import sys, os
F6 = '/home/user/bench92/readcost/f6/'
cur, prev, wd = os.path.abspath(sys.argv[1]), os.path.abspath(sys.argv[2]), sys.argv[3]
os.makedirs(wd, exist_ok=True); os.chdir(wd)
stamp = '%s %d %d\n%s %d %d\n' % (cur, os.path.getsize(cur), os.path.getmtime(cur), prev, os.path.getsize(prev), os.path.getmtime(prev))
if not os.path.exists('inputs.txt') or open('inputs.txt').read() != stamp:   # the hn*.pkl caches belong to one graph
    for f in os.listdir('.'):
        if f.startswith('hn') and f.endswith('.pkl'): os.remove(f)
    open('inputs.txt', 'w').write(stamp)
sim = open(F6 + 'sim.py').read()
old = "g=load(B+'edit2.full.txt'); prev=load(B+'edit1.full.txt')"
assert old in sim
sim = sim.replace(old, "g=load(%r); prev=load(%r)" % (cur, prev))
fin = open(F6 + 'sim_final.py').read()
old = "exec(open('sim.py').read())"
assert old in fin
ns = {'__name__': '__main__', '__SIM__': sim}
exec(compile(fin.replace(old, "exec(__SIM__)"), 'sim_final.py', 'exec'), ns)
n = ns['n']; typ = ns['typ']; ch = ns['changed']
import collections
print('graph: keys=%d changed=%d by type=%s' % (n, len(ch), dict(collections.Counter(typ[k] for k in ch).most_common())))
