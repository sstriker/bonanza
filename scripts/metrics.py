#!/usr/bin/env python3
# metrics.py <dir> <step>...: per-step deltas of storage frontend and builder metrics (cumulative counters).
import sys, re, os
def load(d, step, port):
    m = {}
    p = f"{d}/metrics_{step}_{port}.txt"
    if not os.path.exists(p): return m
    for l in open(p):
        if l.startswith('#'): continue
        k, _, v = l.rpartition(' ')
        try: m[k] = float(v)
        except ValueError: pass
    return m
def tot(m, pat):
    return sum(v for k, v in m.items() if re.search(pat, k))
d = sys.argv[1]; prev = None
print("step uploaded_objects uploaded_MB downloaded_objects downloaded_MB builder_tag_resolves builder_object_downloads")
for step in sys.argv[2:]:
    f = load(d, step, 9981); b = load(d, step, 9980)
    cur = (tot(f, r'^bonanza_object_uploader_contents_size_bytes_count'), tot(f, r'^bonanza_object_uploader_contents_size_bytes_sum'),
           tot(f, r'^bonanza_object_downloader_contents_size_bytes_count'), tot(f, r'^bonanza_object_downloader_contents_size_bytes_sum'),
           tot(b, r'^grpc_client_handled_total\{.*ResolveTag'), tot(b, r'^grpc_client_handled_total\{.*DownloadObject'))
    dlt = cur if prev is None or any(c < p for c, p in zip(cur, prev)) else tuple(c - p for c, p in zip(cur, prev))
    print(step, int(dlt[0]), round(dlt[1]/1e6, 1), int(dlt[2]), round(dlt[3]/1e6, 1), int(dlt[4]), int(dlt[5]))
    prev = cur
