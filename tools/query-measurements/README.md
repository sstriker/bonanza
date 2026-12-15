# MEASUREMENT ONLY: scripts behind docs/query-tables-results.md

Not maintained tools, and not meant to be merged. Ported from the
scripts of `docs/query-measurements.md` (commit 409a431b), and adapted to
`sstriker/wip`: streamed tag operations are counted, and the demo
deployment's two storage replicas are taken into account.

| path | contents |
|---|---|
| `$QM_DIR` (default `/home/user/qm`) | `cluster.log`, `venv` (a virtualenv with `mitmproxy`), `selfhost` (mitmproxy state), `bb-storage` (bb-storage `eschouten/bonanza`, e96be66) |
| `$QM_BIN` | `demo`, `demo.runfiles` and `bonanza_bazel`, copied (dereferenced) from `bazel-bin` of the tree under test |

- `cluster.sh fresh|start|stop` starts or stops the demo cluster of
  `$QM_BIN` through `run_cluster.sh`. Fetcher downloads of github.com
  archives are answered from `/tmp/distdir` by a local mitmproxy.
- `qrun.py` runs one `bonanza_bazel` command and records wall time,
  stdout, CPU per process, Prometheus metrics before and after, the peak
  of the builder's heap, and the builder's `MEASUREMENT ONLY` log lines.
- `analyze.py` turns a directory of runs into `summary.json` and a table.
- `variant.sh` runs every experiment of the step 1 gate once for one
  tree; `step1.sh` alternates control and candidate.
- `gate.py` applies the thresholds of step 1 to a gate directory.

The gate in `docs/query-tables-results.md` ran as `step1.sh` does, with
all phases per run. Control run 1 also ran phase D, for step 0.
- `kg.sh`, `kgate.sh` and `kgate.py` are the gate of step K3 of `docs/query-keep-going.md`; results in `docs/query-keep-going-results.md`.
