#!/usr/bin/env python3
"""MEASUREMENT ONLY. scale_table.py <outdir>...: one row per run of scale.sh (after analyze.py), and the
QueryExpansion share of builder CPU samples in the profile of the new query (pprof -focus)."""
import json, os, re, subprocess, sys
hdr = ('workspace', 'run', 'rc', 'wall s', 'results', 'builder CPU s', 'QE s', 'QE/builder CPU', 'deps restarts',
       'QE restarts', 'all restarts', 'keys', 'Package', 'PackageDependencies', 'resolves', 'tag writes', 'peak heap MB')
print('| ' + ' | '.join(hdr) + ' |'); print('|' + '---|' * len(hdr))
for O in sys.argv[1:]:
    for r in json.load(open(f'{O}/summary.json')):
        c = r['created_by_type']
        print('| ' + ' | '.join(str(x) for x in (os.path.basename(O.rstrip('/')), r['name'], r['rc'], r['wall'], r['lines'],
              r['cpu'].get('bonanza_builder', 0), r['qe_seconds'], r['qe_share_of_builder_cpu'], r['deps_restarts'],
              r['qe_restarts'], r['restarts'], r['keys_created'], c.get('Package', 0), c.get('PackageDependencies', 0),
              r['resolve_tag'], r['tags_written'], r['heap_peak_mb'])) + ' |')
    p = f'{O}/A.deps.new.pprof'
    if os.path.exists(p):
        out = subprocess.run(['go', 'tool', 'pprof', '-top', '-cum', '-nodecount=400', p], capture_output=True, text=True).stdout
        tot = re.search(r'Total samples = ([\d.]+)(m?s)', out)
        sec = lambda v, u: float(v) / (1000 if u == 'ms' else 1)
        qe = next((l.split() for l in out.splitlines() if 'ComputeQueryExpansionValue' in l), None)
        if tot and qe:
            q = sec(re.match(r'([\d.]+)(m?s)', qe[3]).group(1), re.match(r'([\d.]+)(m?s)', qe[3]).group(2))
            print(f'\n{os.path.basename(O.rstrip("/"))}: profile of A.deps.new: {sec(*tot.groups()):.2f} s of builder CPU samples; '
                  f'ComputeQueryExpansionValue (cumulative) {q:.2f} s = {qe[4]}\n')
