# Bonanza read-path and reference-graph tooling (working branch)

Scripts used for the Bonanza read-path, F6 and reference-graph work. They are snapshots from a working machine, not polished tools. Many hard-code absolute paths of that machine under two prefixes, called `<bench>` and `<tmp>` here (`grep -rnE '/(home|tmp)/' scripts readcost refgraphs selfhost` lists them). Replace the prefixes, or symlink them to the directories here:

| directory in scripts | contents |
|---|---|
| `<bench>/refgraphs/` | `refgraphs/` here (translator, statistics, churn extraction, Bazel runners) |
| `<bench>/readcost/` | `readcost/` here (profiling scripts, F6 model under `f6/`) |
| `<bench>/scripts/` | `scripts/` here (cluster build, record and replay) |
| `<tmp>/selfhost/` | `selfhost/` here (demo-cluster launcher, distdir proxy addon) |
| `<tmp>/distdir/` | `distdir/` here |
| `<bench>/graphs/bbs2/` | `graphs/bbs2/` here, gunzipped (bb-storage recordings read by the translator and the F6 model) |

- `distdir/` and `refgraphs/distdir/`: source archives that some environments cannot download from github.com (HTTP 403). Each was rebuilt from a git clone and verified against the hash in its BCR or MODULE.bazel entry. Pass them with `--distdir`.
- `refgraphs/bazel-patch/skyframe-dump-value-digest.diff`: a local patch to Bazel 9.3.3 that makes `bazel dump --skyframe=deps` print a digest of each node's value. Build it from the 9.3.3 dist archive (`bazel-9.3.3-dist.zip`, GitHub release asset) with `compile.sh`; see `refgraph-gate` notes in the translator header. Use the patched binary only for graph dumps, in its own output base.
- `selfhost/run_cluster.sh` expects a `mitmdump` (from PyPI `mitmproxy`) in `../venv/` and generates its own CA in `selfhost/mitmconf/` on first start; no CA keys are included here.
- Demo-cluster keys and seeds in the scripts are the public demo values from `deployments/demo` in the Bonanza repository.

- Envoy and LLVM (plan step 5): report `docs/refgraph-envoy-llvm.md`, results `refgraphs/results/`, per-commit changed keys `refgraphs/churn/`. Blocked github.com archives are rebuilt with `refgraphs/ghfetch.py` (and `override_zip.py` for `.zip`).
