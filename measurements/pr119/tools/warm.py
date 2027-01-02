#!/usr/bin/env python3
"""warm.py <label> <bin dir> <run id> | warm.py snapshot

A follow-up on edits 2-5 of run.py's edit workload, allowing many more runs:
every run restores a snapshot taken after a cold build and edit 1, starts a
fresh cluster and performs edits 2-5. To tell a slower machine from slower
code, a fixed CPU workload is timed on all cores before every edit, and the
CPU time stolen by the hypervisor is recorded. CPU profiles of frontend 1 and
shard a0 are captured during edit 5.
"""
import hashlib, json, multiprocessing, os, shutil, subprocess, sys, threading, time, urllib.request
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import run as R
WARM = R.B + "/snapshot_warm"

def spin(_):
    b = bytes(range(256)) * 4096
    for _ in range(1500): hashlib.sha256(b).digest()
def calibrate():
    t = time.time()
    with multiprocessing.Pool(os.cpu_count()) as p: p.map(spin, range(os.cpu_count()), 1)
    return time.time() - t
def steal(): return int(open("/proc/stat").readline().split()[8]) / R.TICK

def restore(src):
    subprocess.run(["umount", "-l", R.S + "/bonanza_worker_mount"], stderr=subprocess.DEVNULL)
    shutil.rmtree(R.S, ignore_errors=True); subprocess.run(["cp", "-a", "--sparse=always", src, R.S], check=True)
    subprocess.run(["git", "checkout", "-q", "--", "."], cwd=R.SRC, check=True)
    subprocess.run(["sync"]); open("/proc/sys/vm/drop_caches", "w").write("3")

def profile(cl, out, name):
    try:
        o = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        d = o.open(f"http://127.0.0.1:{cl.ports[name]}/debug/pprof/profile?seconds=60", timeout=90).read()
        open(f"{out}/{name}.pprof", "wb").write(d)
    except Exception as e: print("profile failed", name, e, flush=True)

def main():
    snap = sys.argv[1] == "snapshot"
    label, bindir, n = ("M", R.B + "/bin/M", "snapshot") if snap else sys.argv[1:4]
    out = f"{R.B}/results/warm-{label}-{n}"; shutil.rmtree(out, ignore_errors=True); os.makedirs(out)
    restore(R.SNAP if snap else WARM)
    cl = R.Cluster(bindir, out); steps = []
    try:
        cl.up(); R.edit(1)
        if snap: r = R.build(cl, out, "edit1"); assert r["rc"] == 0
        else:
            for i in range(2, 6):
                R.edit(i); time.sleep(3); cal = calibrate(); m0 = cl.all_metrics(); s0 = steal(); ths = []
                if i == 5:
                    ths = [threading.Thread(target=profile, args=(cl, out, p)) for p in ("frontend1", "shard_a0")]
                    for t in ths: t.start()
                r = R.build(cl, out, f"edit{i}"); r.update(cal=cal, steal=steal() - s0)
                for t in ths: t.join()
                r["m0"] = m0; r["m1"] = cl.all_metrics(); steps.append(r)
                print(f"warm {label} {n} edit{i}: rc={r['rc']} wall={r['wall']:.1f} cal={cal:.2f} steal={r['steal']:.1f} " + " ".join(f"{k}={v:.1f}" for k, v in r["cpu"].items()), flush=True)
    finally:
        cl.down(); subprocess.run(["git", "checkout", "-q", "--", "."], cwd=R.SRC)
        json.dump({"label": label, "run": n, "steps": steps}, open(out + "/result.json", "w"))
    if snap:
        # Made by this script's own snapshots; the two don't fit on disk together with a run.
        shutil.rmtree(R.SNAP); os.rename(R.S, WARM); print("SNAPSHOT OK", flush=True)
if __name__ == "__main__": main()
