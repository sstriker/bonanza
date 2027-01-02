#!/usr/bin/env python3
"""Measure one run against a fresh cluster with two storage frontends.

usage: run.py <scenario: edit|incarnation|cold> <label> <bin dir> <run id>

edit:        empty storage; cold build, then 5 incremental builds after edits.
incarnation: storage restored from the 'cold' snapshot; an edit build during
             which one shard of replica A is SIGKILLed and restarted, after
             which the same build is retried until it succeeds.
cold:        empty storage; cold build, clean shutdown, store snapshot.
"""
import glob, json, os, re, shutil, signal, subprocess, sys, threading, time, urllib.request

B = "/home/user/bench"; S = B + "/state"; SNAP = B + "/snapshot"
SRC = B + "/src"; F = "pkg/util/error_logger.go"; TARGET = "//cmd/bb_storage"
CONF = B + "/conf"
TICK = os.sysconf("SC_CLK_TCK")
SHARDS = [(r, s) for r in "ab" for s in range(4)]
PROXY = "http://127.0.0.1:41400"; CA = B + "/mitm/ca.pem"


class Cluster:
    def __init__(self, bindir, out):
        self.bindir, self.out, self.procs, self.dead = bindir, out, {}, {}
        self.env = dict(os.environ, STATE_PATH=S, OS="Linux", USER_ID="0", GROUP_ID="0",
                        NCPU=str(os.cpu_count()), HOSTNAME="bench", HTTPS_PROXY=PROXY, https_proxy=PROXY,
                        NO_PROXY="127.0.0.1,localhost", no_proxy="127.0.0.1,localhost", SSL_CERT_FILE=CA)
        self.ports = {"builder": 9980, "frontend1": 9981, "frontend2": 9987}
        self.ports.update({f"shard_{r}{s}": 9990 + i for i, (r, s) in enumerate(SHARDS)})

    def start(self, name, binary, conf, **env):
        m = glob.glob(f"{self.bindir}/demo.runfiles/*/cmd/{binary}/{binary}_/{binary}")
        assert len(m) >= 1, binary
        log = open(f"{self.out}/{name}.log", "a")
        self.procs[name] = subprocess.Popen([m[0], f"{CONF}/{conf}.jsonnet"], stdout=log, stderr=log, stdin=subprocess.DEVNULL,
                                            env=dict(self.env, **env), start_new_session=True)

    def start_shard(self, r, s):
        n = f"shard_{r}{s}"
        os.makedirs(f"{S}/bonanza_storage_shard_{r}{s}/persistent_state", exist_ok=True)
        self.start(n, "bonanza_storage_shard", "m_shard", REPLICA=r, SHARD=str(s), DIAG_PORT=str(self.ports[n]))

    def up(self):
        subprocess.run(["umount", "-l", S + "/bonanza_worker_mount"], stderr=subprocess.DEVNULL)
        os.makedirs(S + "/bonanza_worker_mount", exist_ok=True)
        for f in glob.glob(S + "/*filepool"): os.remove(f)
        for r, s in SHARDS: self.start_shard(r, s)
        # Start the frontends half a poll interval apart.
        self.start("frontend1", "bonanza_storage_frontend", "m_frontend", FRONTEND="1", DIAG_PORT="9981")
        time.sleep(5)
        self.start("frontend2", "bonanza_storage_frontend", "m_frontend", FRONTEND="2", DIAG_PORT="9987")
        self.start("scheduler", "bonanza_scheduler", "m_scheduler")
        self.start("runner", "bb_runner", "bb_runner")
        time.sleep(1)
        self.start("builder", "bonanza_builder", "m_builder")
        self.start("fetcher", "bonanza_fetcher", "m_fetcher")
        self.start("worker", "bonanza_worker", "m_worker")
        for _ in range(60):
            if S + "/bonanza_worker_mount" in open("/proc/mounts").read(): break
            time.sleep(0.5)
        time.sleep(3)
        bad = [n for n, p in self.procs.items() if p.poll() is not None]
        assert not bad, f"failed to start: {bad}"

    def down(self):
        for group in (["builder", "fetcher", "worker"], ["runner", "scheduler", "frontend1", "frontend2"],
                      [f"shard_{r}{s}" for r, s in SHARDS]):
            ps = [self.procs[n] for n in group if n in self.procs]
            for p in ps:
                if p.poll() is None: p.terminate()
            for p in ps:
                try: p.wait(60)
                except subprocess.TimeoutExpired: print("forced kill", p.args); p.kill(); p.wait()
        subprocess.run(["umount", "-l", S + "/bonanza_worker_mount"], stderr=subprocess.DEVNULL)

    def one_cpu(self, p):
        try: f = open(f"/proc/{p.pid}/stat").read().rsplit(")", 1)[1].split()
        except OSError: return 0
        return (int(f[11]) + int(f[12])) / TICK

    def cpu(self):
        c = {n: self.one_cpu(p) + self.dead.get(n, 0) for n, p in self.procs.items()}
        o = {"builder": c["builder"], "frontends": c["frontend1"] + c["frontend2"],
             "shards": sum(v for k, v in c.items() if k.startswith("shard"))}
        o["storage"] = o["frontends"] + o["shards"]
        o["other"] = sum(c.values()) - o["builder"] - o["storage"]
        return o

    def kill_restart(self, r, s):
        n = f"shard_{r}{s}"; p = self.procs[n]
        self.dead[n] = self.dead.get(n, 0) + self.one_cpu(p)
        p.kill(); p.wait(); t = time.time()
        self.start_shard(r, s)
        return t

    def metrics(self, name):
        try:
            with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(f"http://127.0.0.1:{self.ports[name]}/metrics", timeout=10) as r:
                t = r.read().decode()
        except Exception: return {}
        m = {}
        for l in t.splitlines():
            if l.startswith("#") or "_bucket{" in l: continue
            k, _, v = l.rpartition(" ")
            if k.startswith(("bonanza_", "buildbarn_", "grpc_", "process_cpu", "process_resident")): m[k] = float(v)
        return m

    def all_metrics(self):
        return {n: self.metrics(n) for n in self.ports}


def build(cl, out, name):
    cmd = [cl.bindir + "/bonanza_bazel", "build",
           f"--remote_cache=unix://{S}/frontend2.sock", f"--remote_executor=unix://{S}/bonanza_scheduler_clients.sock",
           "--remote_encryption_seed=3njt9k7EEh+PgsV5Y14XNtJfSTQrWcdiYBdEvJCuN1s=",
           "--remote_executor_builder_pkix_public_key=MCowBQYDK2VuAyEAE+onXE9lGj+1ykKMdYJ7ORbbGvDg6mXwX9H90afmdDI=",
           "--remote_executor_fetcher_pkix_public_key=MCowBQYDK2VuAyEA4TFZl07r2DStbhdLuI3C6zU36syOXo0K9WXFOthelW4=",
           f"--remote_executor_client_private_key={B}/m/deployments/demo/bonanza_bazel.key.pem",
           f"--remote_executor_client_certificate_chain={B}/m/deployments/demo/bonanza_bazel.cert.pem",
           "--repo_platform=linux",
           "--repo_platform_exec_pkix_public_key=linux=MCowBQYDK2VuAyEAM6QayAzb9lMiEsUBmrMV3ICThaM5NLGv0QnyC3H9hWw=",
           "--repo_platform_os_arch=linux=amd64", "--repo_platform_os_name=linux=linux", "--repo_strategy=linux",
           "--repo_env=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin",
           f"--repo_env=HTTPS_PROXY={PROXY}", f"--repo_env=GIT_SSL_CAINFO={CA}", f"--repo_env=SSL_CERT_FILE={CA}",
           TARGET]
    c0 = cl.cpu(); t0 = time.time()
    with open(f"{out}/build_{name}.log", "w") as f:
        rc = subprocess.run(cmd, cwd=SRC, stdout=f, stderr=f, stdin=subprocess.DEVNULL, timeout=3600).returncode
    t1 = time.time(); c1 = cl.cpu()
    return {"step": name, "rc": rc, "start": t0, "end": t1, "wall": t1 - t0, "cpu": {k: c1[k] - c0[k] for k in c1}}


def edit(n):
    with open(f"{SRC}/{F}", "a") as f: f.write(f'\nvar _ = "edit{n}"\n')


class Sampler(threading.Thread):
    """Samples the metrics of the frontends and shards, to time polls and raises."""
    def __init__(self, cl): super().__init__(daemon=True); self.cl, self.s, self.stop = cl, [], False
    def run(self):
        while not self.stop:
            d = {"t": time.time()}
            for n in ("frontend1", "frontend2"):
                m = self.cl.metrics(n)
                for k, v in m.items():
                    if k.startswith("grpc_client_handled_total") or (k.startswith("grpc_server_handled_total") and 'grpc_code="OK"' not in k):
                        x = re.search(r'grpc_code="(\w+)".*grpc_method="(\w+)"', k)
                        kk = f"{n}/{k[5:11]}/{x[2]}/{x[1]}"; d[kk] = d.get(kk, 0) + v
            self.s.append(d); time.sleep(0.25)


def main():
    scenario, label, bindir, run = sys.argv[1:]
    out = f"{B}/results/{scenario}-{label}-{run}"
    shutil.rmtree(out, ignore_errors=True); os.makedirs(out)
    subprocess.run(["umount", "-l", S + "/bonanza_worker_mount"], stderr=subprocess.DEVNULL)
    shutil.rmtree(S, ignore_errors=True)
    if scenario == "incarnation": subprocess.run(["cp", "-a", "--sparse=always", SNAP, S], check=True)
    os.makedirs(S, exist_ok=True)
    subprocess.run(["git", "checkout", "-q", "--", "."], cwd=SRC, check=True)
    subprocess.run(["sync"]); open("/proc/sys/vm/drop_caches", "w").write("3")
    cl = Cluster(bindir, out); steps = []; res = {"scenario": scenario, "label": label, "run": run, "steps": steps}

    def step(name, kill=None):
        m0 = cl.all_metrics(); r = build(cl, out, name); r["m0"] = m0; r["m1"] = cl.all_metrics()
        steps.append(r)
        print(f"{scenario} {label} {run} {name}: rc={r['rc']} wall={r['wall']:.1f} " + " ".join(f"{k}={v:.1f}" for k, v in r["cpu"].items()), flush=True)
        return r
    try:
        cl.up()
        if scenario in ("cold", "edit"):
            step("cold")
            for i in range(1, 6 if scenario == "edit" else 1):
                time.sleep(5); edit(i); step(f"edit{i}")
        else:
            n = int(run)
            sam = Sampler(cl); sam.start(); time.sleep(1)
            edit(1)
            shard = n % 4                       # rotate over the shards of replica A
            delay = KILL_DELAYS[n % len(KILL_DELAYS)]
            def kill():
                t = time.time(); cl.kill_restart("a", shard); res.update(killed_at=t, restarted_at=time.time())
            th = threading.Timer(delay, kill)
            res.update(shard=shard, delay=delay); th.start()
            r = step("kill"); th.join()
            # Like a user would, run the same build again until it succeeds.
            attempt = 0
            while r["rc"] != 0 and attempt < 100:
                time.sleep(1); attempt += 1; r = step(f"retry{attempt}")
            res.update(attempts=attempt + 1, recovered=r["rc"] == 0, recovery=r["end"] - res["killed_at"])
            print(f"  recovered={res['recovered']} attempts={attempt + 1} recovery={res['recovery']:.1f}s", flush=True)
            sam.stop = True; sam.join(); res["samples"] = sam.s
    finally:
        cl.down(); subprocess.run(["git", "checkout", "-q", "--", "."], cwd=SRC)
        ev = []
        for f in glob.glob(out + "/*.log"):
            for l in open(f, errors="replace"):
                if "MEASURE" in l: ev.append([os.path.basename(f)[:-4], l.strip()])
        res["events"] = ev
        json.dump(res, open(out + "/result.json", "w"))
    if scenario == "cold" and steps[0]["rc"] == 0:
        shutil.rmtree(SNAP, ignore_errors=True); subprocess.run(["cp", "-a", "--sparse=always", S, SNAP], check=True)


KILL_DELAYS = [20, 35, 50, 65, 80]
if __name__ == "__main__": main()
