#!/usr/bin/env python3
"""MEASUREMENT ONLY. profile_share.py <pprof>...: per CPU profile of the builder, the total samples and the
cumulative samples under ComputeQueryExpansionValue, and that share."""
import re, subprocess, sys


def sec(t):
    m = re.match(r'([\d.]+)(m?s)', t)
    return float(m.group(1)) / (1000 if m.group(2) == 'ms' else 1)


for p in sys.argv[1:]:
    out = subprocess.run(['go', 'tool', 'pprof', '-top', '-cum', '-nodecount=400', p], capture_output=True, text=True).stdout
    tot = sec(re.search(r'Total samples = (\S+)', out).group(1))
    qe = next(l.split() for l in out.splitlines() if 'ComputeQueryExpansionValue' in l)
    print(f'{p}\t{tot:.2f}\t{sec(qe[3]):.2f}\t{100 * sec(qe[3]) / tot:.2f}%')
