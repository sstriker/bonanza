#!/usr/bin/env python3
"""burst.py <label> <bin dir> <run id>: the window right after an incarnation change.

Like run.py's incarnation scenario, but a build is considered to have recovered
once it has run for 30 s (or completes), after which the run ends. This leaves
out the rebuild, which takes minutes and is the same work for all variants, so
that many more trials can be done. The moment of the kill is varied relative to
the frontends' poll timers, by using a different delay for every run.
"""
import glob, json, os, shutil, subprocess, sys, threading, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import run as R

def main():
    label, bindir, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
    out = f"{R.B}/results/burst-{label}-{n}"; shutil.rmtree(out, ignore_errors=True); os.makedirs(out)
    subprocess.run(["umount", "-l", R.S + "/bonanza_worker_mount"], stderr=subprocess.DEVNULL)
    shutil.rmtree(R.S, ignore_errors=True); subprocess.run(["cp", "-a", "--sparse=always", R.SNAP, R.S], check=True)
    subprocess.run(["git", "checkout", "-q", "--", "."], cwd=R.SRC, check=True)
    cl = R.Cluster(bindir, out); res = {"label": label, "run": n, "attempts": []}
    real = subprocess.run
    def bounded(cmd, **kw):  # stop builds that survive for 30 s after the kill
        if not cmd[0].endswith("bonanza_bazel"): return real(cmd, **kw)
        kw.pop("timeout", None); p = subprocess.Popen(cmd, **kw); t0 = time.time()
        while p.poll() is None:
            if "killed_at" in res and time.time() - max(t0, res["killed_at"]) > 30:
                p.kill(); p.wait(); p.returncode = 0; break
            time.sleep(0.02)
        return p
    R.subprocess.run = bounded
    try:
        cl.up(); sam = R.Sampler(cl); sam.start(); time.sleep(1); R.edit(1)
        shard, delay = n % 4, 15 + (n * 3.7) % 10
        def kill():
            t = time.time(); cl.kill_restart("a", shard); res["killed_at"] = t
        th = threading.Timer(delay, kill); th.start(); i = 0
        m0 = cl.all_metrics()
        while i < 100:
            r = R.build(cl, out, f"attempt{i}"); res["attempts"].append(r); i += 1
            if r["rc"] == 0: break
            time.sleep(0.5)
        th.join(); sam.stop = True; sam.join()
        res.update(shard=shard, delay=delay, samples=sam.s, m0=m0, m1=cl.all_metrics())
        k = res["killed_at"]; print(f"burst {label} {n}: failed={i-1} recovered_after={r['start']-k:.1f}s", flush=True)
    finally:
        cl.down(); real(["git", "checkout", "-q", "--", "."], cwd=R.SRC)
        res["events"] = [[os.path.basename(f)[:-4], l.strip()] for f in glob.glob(out + "/*.log") for l in open(f, errors="replace") if "MEASURE" in l]
        res["errors"] = [[r["step"], r["start"], r["end"], open(f"{out}/build_{r['step']}.log").read().strip().splitlines()[-1]] for r in res["attempts"] if r["rc"]]
        json.dump(res, open(out + "/result.json", "w"))
main()
