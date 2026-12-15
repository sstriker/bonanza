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

Step 7 (scale), `docs/query-scale-results.md`:

- `wsgen.py` writes a workspace from a template of the graph generator
  (`generator/lib/<name>.h1000.lib.npz` on `sstriker/20261213-graph-generator`):
  one package per `Package` key, one target per `Target` key, the edges between
  targets that the template holds, and a stratum per copy of the project tier.
- `scale.sh` runs `deps` and `rdeps` over the top-level targets of every stratum:
  cold, repeated, as a new query (with a CPU profile of the builder) and after an
  edit of one `BUILD` file.
- `scale_table.py` turns `summary.json` (from `analyze.py`) into the tables;
  `profile_share.py` gives the share of a CPU profile under `QueryExpansion`.
- Without `$Q/venv` (no mitmproxy), `run_cluster.sh` starts the cluster with the
  sandbox's own proxy. The worker needs `/bin/fusermount` (package `fuse`).

Step 8 (closure nodes), `docs/query-closure-results.md`:

- `make_cycle_workspace.sh` writes the workspace whose targets form cycles.
- `step8.sh` runs the control (step 1 + #92) and the candidate (closure
  nodes + #92) on bb-storage and on a workspace whose targets form
  cycles, and the candidate at 10^6 with `scale.sh`. `step8_rerun.sh`
  runs the candidate again after a change ("cand2").
- `buildgate.sh` builds `//cmd/bb_storage` cold, again and after the edit,
  for both trees.
- `step8/` holds the per-run summaries.
