# MEASUREMENT ONLY: gate of F1 and F3 on #92

Not maintained tools, and not meant to be merged. This is the harness
and the results of the gate of the read-path prototypes F1 (index of
graphlet hits in the initial lookup result) and F3 (builder-local cache
of resolved tags) after they were ported onto #92 (`debaba88`). It is
derived from the query-measurement scripts in `9d66dcf0`
(`tools/query-measurements`).

## Trees

| variant | branch | commit |
|---|---|---|
| base | `sstriker/20261215-pr92` | `debaba88` |
| f1 | `sstriker/20261215-proto-f1` | `2335ca38` |
| f3 | `sstriker/20261215-proto-f3` | `307f905e` (measured); now `3f8471a7`, which only renumbers `tag_resolution_cache` to 28 and renames `Resolver.epoch` |

F3 ran with `BONANZA_PROTO_F3=1` (`refreshInterval` 60 s,
`maximumAge` 1800 s, `maximumEntries` 2,000,000, from the demo
configuration).

## Setup

All paths are under `$GATE_DIR` (default `/home/user/gate`):

| path | contents |
|---|---|
| `bin/<variant>` | `demo`, `demo.runfiles` and `bonanza_bazel`, copied (dereferenced) from `bazel-bin` after `bazel build //deployments/demo:demo //cmd/bonanza_bazel` |
| `bb-storage` | bb-storage `eschouten/bonanza` (`e96be66`), with `tools/platforms/BUILD.bazel`'s `exec` platform changed locally from `osx`/`aarch64` to `linux`/`x86_64` (the demo worker) |
| `venv` | a virtualenv with `mitmproxy` |
| `distdir` | the distdir archives of `claude/refgraph-tools` (`distdir/` and `refgraphs/distdir/v0.25.1.tar.gz`); github.com archive downloads of the fetcher are answered from here, as some return 403 in the sandbox |
| `results/<variant>` | output of `gate.sh` |

The worker needs `fusermount` (`apt-get install fuse3`). The demo runs
with both storage replicas (four shards each): upstream main's
frontend has no single-replica mode, unlike the perf base of 12-11.

## Procedure

`gate.sh <variant> [0|1]` (the second argument sets `BONANZA_PROTO_F3`)
starts a fresh cluster and builds `//cmd/bb_storage` four times: cold;
edit1 and edit2, each appending a declaration to
`pkg/util/error_logger.go`; and a no-op. One run per variant, on a
4-core machine with nothing else running.

- `qrun.py` records the wall time, the CPU time per cluster process
  during the build, and the metrics of builder, frontend, fetcher and
  worker before and after.
- `settle.py` then waits until the builder's `ResolveTag` count has not
  changed for 80 s (60 s for base and f1, which defer nothing), so that
  F3's background re-resolves are counted, and records metrics and CPU
  again (`*.settled.*`).
- `summarize.py results/<variant>...` prints the table below.

Definitions:

- resolves: `grpc_client_handled_total{grpc_method="ResolveTag"}` of
  the builder (builder to frontend).
- `fe_tag_writes_to_shards`: `UpdateTag` calls of the frontend to the
  shards. The frontend mirrors, so tag writes are half of this.
- keys: the client's 🌍 (completed keys) of the last progress line. It
  is a final count for cold builds only; for warm builds it is a
  sample, and is not comparable.

## Results

`results/summary.txt` is the output of `summarize.py`;
`results/<variant>/` holds `runs.jsonl`, `settle.jsonl` and the
builder's and frontend's metrics (`metrics.tar.gz`).

| step | variant | wall s | CPU-s builder / frontend / shards (build) | resolves | tag writes |
|---|---|---|---|---|---|
| cold | base | 681 | 328 / 511 / 810 | 403,068 | 467,195 |
| cold | f1 | 694 | 320 / 500 / 795 | 403,068 | 467,195 |
| cold | f3 | 787 | 359 / 568 / 910 | 403,068 | 467,195 |
| edit1 | base | 112 | 77 / 145 / 171 | 370,946 | 91 |
| edit1 | f1 | 80 | 62 / 95 / 116 | 185,687 | 159 |
| edit1 | f3 | 145 | 95 / 170 / 210 | 370,946 (cache empty after cold) | 91 |
| edit2 | base | 94 | 66 / 126 / 150 | 370,940 | 88 |
| edit2 | f1 | 60 | 48 / 75 / 93 | 185,686 | 158 |
| edit2 | f3 | 14 | 23 / 5 / 10; 83 / 143 / 186 incl. background | 292 + 370,648 in the background | 88 |
| no-op | base | 83 | 57 / 111 / 129 | 370,780 | 0 |
| no-op | f1 | 57 | 45 / 69 / 85 | 185,390 | 0 |
| no-op | f3 | 11.5 | 18 / 4 / 8; 78 / 142 / 184 incl. background | 140 + 370,640 in the background | 0 |

- F1: 185,327 index hits and 70 misses per edit; 185,390 hits on the
  no-op. Index-only updates of initial lookup results add about 68 tag
  writes per edit.
- F3: on edit2, 370,648 hits, 215 misses and 77 bypasses; on the no-op,
  370,640 hits and 140 misses. Every background re-resolve found the
  tag unchanged.
- The first cold run of f1 failed on a `504 Gateway Timeout` from
  github.com in the fetcher (a sandbox network failure) and was redone
  on a fresh cluster; it is not included.

## Caveats

One run per variant. Only a source edit whose binary does not change.
Two storage replicas, so absolute numbers differ from those of 12-11,
which used one.

## F1 and F3 on first-value-wins

A second gate compared first-value-wins on #92 with F1 and F3 on top
of it, with their adaptations:

| variant | branch | commit |
|---|---|---|
| fvw92 | `sstriker/20261215-fvw92-8-replacement` | `97f50502` |
| f1f3fvw | `sstriker/20261215-f1f3-fvw92` | `20de1965` (measured); now `403d3eaf`, which only changes when a metric of the tag cache is incremented |

Both ran with `writeEvaluationCacheResults: true` added to the copied
`bonanza_builder.jsonnet`, so that graphlets and values are written as
results; f1f3fvw also ran with `BONANZA_PROTO_F3=1`. The procedure is
the same as above. Output of `summarize.py` is in
`results/summary-fvw92.txt`.

| step | variant | wall s | CPU-s builder / frontend / shards (build) | resolves | tag writes |
|---|---|---|---|---|---|
| cold | fvw92 | 707 | 330 / 636 / 888 | 403,068 | 606,627 |
| cold | f1f3fvw | 787 | 388 / 795 / 1,075 | 604,602 | 807,956 |
| edit1 | fvw92 | 107 | 72 / 139 / 166 | 370,946 | 161 |
| edit1 | f1f3fvw | 68 | 54 / 84 / 102 | 186,294 | 236 |
| edit2 | fvw92 | 82 | 57 / 111 / 134 | 370,940 | 159 |
| edit2 | f1f3fvw | 12 | 19 / 5 / 9; 48 / 72 / 96 incl. background | 367 + 185,924 in the background | 234 |
| no-op | fvw92 | 94 | 66 / 125 / 154 | 370,780 | 0 |
| no-op | f1f3fvw | 12.6 | 21 / 4 / 8; 50 / 70 / 92 incl. background | 70 + 185,920 in the background | 0 |

- Cold builds pay for adding graphlet hits to the index after the cache
  confirms them: 200,899 updates were stored (635 skipped because the
  initial lookup result had changed), each costing one resolve that
  bypasses the tag cache and one more write of the initial lookup
  result.
- On edits, F1's index serves 184,727 graphlets (70 misses), and 75
  index updates are stored per edit.
