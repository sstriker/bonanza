#!/usr/bin/env python3
"""rec_profile.py <recorded.full.txt> <profile.json>
The parts of a Bonanza recording that translate.py reads: per-type counts and edge-type counts (fixed singleton
dependencies), the size/height/degree tail of every fingerprint per type (sampled into translated keys), and the
types that carry the lookup flag. A few MB instead of the recording; pass it to translate.py in its place."""
import sys, os, json, collections
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__))); import graphstats
st = graphstats.stats(graphstats.load(sys.argv[1]))
tails = collections.defaultdict(list); lkt = set()
for line in open(sys.argv[1]):
    f = line.split(' ', 5); t = f[1].replace('bonanza.model.analysis.', '').replace('.Key', '')
    tails[t].append(f[4][64:80])
    if f[2] == '1': lkt.add(t)
json.dump({'source': os.path.basename(sys.argv[1]), 'types': {t: {'count': v['count']} for t, v in st['types'].items()},
           'edge_types': st['edge_types'], 'tails': tails, 'lookup_types': sorted(lkt)}, open(sys.argv[2], 'w'))
