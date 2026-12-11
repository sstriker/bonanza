#!/usr/bin/env python3
"""lock_urls.py <MODULE.bazel.lock>   print the archive URLs of every resolved module's source.json (registryFileHashes),
so blocked github.com archives can be rebuilt (ghfetch.py --url ...) before the first build."""
import sys, json, urllib.request
lock = json.load(open(sys.argv[1]))
for u in sorted(lock.get('registryFileHashes', {})):
    if not u.endswith('/source.json'): continue
    try: s = json.load(urllib.request.urlopen(u, timeout=30))
    except Exception as e: print('#fail', u, e, file=sys.stderr); continue
    for x in ([s.get('url')] if s.get('url') else []) + s.get('mirror_urls', [])[:0]: print(x)
