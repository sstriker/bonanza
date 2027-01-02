#!/usr/bin/env python3
"""analyze.py <scenario>: medians [min-max] per variant over results/<scenario>-*/result.json."""
import glob, json, re, sys
from collections import defaultdict
from statistics import median
B = "/home/user/bench/results"

def delta(step, procs, pat):
    t = 0
    for p in procs:
        a, b = step["m0"].get(p, {}), step["m1"].get(p, {})
        for k, v in b.items():
            if re.search(pat, k):
                o = a.get(k, 0); t += v - o if v >= o else v  # counters restart along with the shard
    return t

def metrics(step):
    fe = ["frontend1", "frontend2"]; sh = [p for p in step["m1"] if p.startswith("shard")]
    U = r'^bonanza_object_uploader_duration_seconds_count\{.*'
    d = {"wall s": step["wall"]}
    for k in ("builder", "frontends", "shards", "storage"): d[f"cpu {k} s"] = step["cpu"][k]
    d["IgnoredOlder puts"] = delta(step, sh, r'hash_map_put_iterations_count\{.*LeasesMap.*IgnoredOlder')
    d["lease puts"] = delta(step, sh, r'hash_map_put_iterations_count\{.*LeasesMap.*(Inserted|Updated)')
    d["AttachLeases"] = delta(step, sh, U + 'AttachLeases')
    d["Check Incomplete"] = delta(step, sh, U + r'operation="Check",outcome="Incomplete"')
    d["Attach/Write Incomplete"] = delta(step, sh, U + r'operation="(AttachLeases|Write)",outcome="Incomplete"')
    d["objects written"] = delta(step, sh, U + 'operation="Write"')
    d["ResolveTag"] = delta(step, sh, r'^grpc_server_handled_total\{.*ResolveTag')
    d["GetWatermark"] = delta(step, sh, r'^grpc_server_handled_total\{.*GetWatermark')
    d["Announce"] = delta(step, sh, r'^grpc_server_handled_total\{.*AnnounceIncarnationsHash')
    for c in ("FailedPrecondition", "Unavailable", "Internal"):
        d[f"{c} FE->shard"] = delta(step, fe, r'^grpc_client_handled_total\{grpc_code="%s"' % c)
        d[f"{c} by FE"] = delta(step, fe, r'^grpc_server_handled_total\{grpc_code="%s"' % c)
    d["failed builds"] = int(step["rc"] != 0)
    return d

def fmt(v):
    f = (lambda x: f"{x:.1f}") if any(x != int(x) for x in v) else (lambda x: f"{int(x)}")
    return f"{f(median(v)) if median(v)!=int(median(v)) or '.' in f(v[0]) else int(median(v))} [{f(min(v))}-{f(max(v))}]"

def main():
    sc = sys.argv[1]; runs = defaultdict(list)
    for f in sorted(glob.glob(f"{B}/{sc}-*/result.json")):
        r = json.load(open(f)); runs[r["label"]].append(r)
    agg = defaultdict(lambda: defaultdict(list))
    for v, rs in runs.items():
        for r in rs:
            if sc == "edit" and len(r["steps"]) < 6: continue
            g = defaultdict(list)
            for s in r["steps"]:
                name = s["step"]; g["edits 2-5 (median per run)" if name in ("edit2","edit3","edit4","edit5") else name].append(metrics(s))
            for name, ms in g.items():
                for k in ms[0]:
                    x = [m[k] for m in ms]
                    agg[name][k].append((v, sum(x) if k == "failed builds" else median(x)))
            inv = [e for e in r["events"] if "InvalidateLeases" in e[1]]
            agg["whole run"]["InvalidateLeases calls"].append((v, len(inv)))
            for e in ("RenewRejected", "RenewRetry"):
                agg["whole run"][e].append((v, sum(e in x[1] for x in r["events"])))
    vs = [v for v in "MAP" if v in runs]
    print("runs:", {v: len(runs[v]) for v in vs})
    for name, ks in agg.items():
        print(f"\n### {name}\n| metric | " + " | ".join(vs) + " |\n|---" * 1 + "|---" * len(vs) + "|")
        for k, xs in ks.items():
            row = [[x for w, x in xs if w == v] for v in vs]
            if any(any(r) for r in row): print(f"| {k} | " + " | ".join(fmt(r) if r else "-" for r in row) + " |")
main()
