#!/usr/bin/env python3
# phases.py <samples.tsv>...: when evaluation ended (last key completed) and how long uploading went on afterwards.
import sys
for p in sys.argv[1:]:
    L=[l.split('\t') for l in open(p).read().splitlines()]; h=L[0]; R=[dict(zip(h,map(float,r))) for r in L[1:] if len(r)==len(h)]
    c=R[-1]['completed_total']; ev=next(r['t'] for r in R if r['completed_total']>=c)
    u=R[-1]['uploads']; u99=next(r['t'] for r in R if r['uploads']>=u*.99)
    print(f"{p.split('/out/')[-1].split('out/')[-1]:32} end {R[-1]['t']:6.1f}  eval done {ev:6.1f}  99% uploaded {u99:6.1f}  awaiting at eval end {next(r['awaiting'] for r in R if r['completed_total']>=c):.0f}")
