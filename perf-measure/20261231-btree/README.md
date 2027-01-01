# Build-time effect of the B-tree performance changes

Measured 31 December 2026 and 1 January 2027, to answer whether protorecord
validation and B-tree iteration/building are a bottleneck, and how many
seconds #189 and #192 take off a build.

## Result

On main, these code paths (protorecord validation, B-tree iteration and
B-tree building, without encryption and upload) take about 4-16% of the
builder's CPU, depending on the build: 11% in a cold build of
`//cmd/bonanza_builder` and 15% in a cold build of ten abseil-cpp targets. So
they are visible in a profile, but they are not what determines how long a
build takes. #189 and #192 together lower the builder CPU medians by 1-8%,
about 1 CPU-second of 24 on the cold abseil build, and much of that is close
to the measurement noise. No wall-clock saving was measurable in any
scenario: the differences are about as large as those between two sets of runs
of the same binary. These changes are small CPU savings, not a fix for a
bottleneck.

- The rest of the stack (S+) shows no gain over #189 and #192 (S).
- B-tree lists (#182, #183; B) cost measurable time only when globs dominate:
  +0.45 CPU-s (95% CI +0.28 to +0.53) and +0.15 s server-side wall time
  (+0.04 to +0.24) per edit of a BUILD file with 10 globs over 40,000 files.
  In the files and abseil scenarios, B's builder CPU medians are 2-12% below
  main.
- B+ against B on that edit: -0.13 CPU-s (-0.25 to +0.03) in the timed runs
  and -0.02 (-0.15 to +0.22) in the profiled runs, so not distinguishable
  from zero.

## Variants

| Label | Contents | Commit |
|---|---|---|
| M, M2 | upstream main; M2 is the same binary (A/A) | 3c2fe90e |
| S | M + #189 + #192 | f2b8dec1 |
| Sp (S+) | S + shape validation, typed readers, chunker fixes, builder arena | 523e3316 |
| B | M + #182 + #183 | c138d81f |
| Bp (B+) | B + everything in S+ | ec7aefe5 |

The merge commits are not pushed. `merges/` has their graphs, and the conflict
resolutions as `git show --remerge-diff`. B+ has one extra local commit,
applying the builder arena and typed leaf reading to the lists of paths of
#182 (`pkg/model/analysis/path_tree.go`).

## Method

- VM with 4 vCPUs (Intel Xeon 2.10 GHz), 15 GB RAM, no swap. The client and
  the whole `//deployments/demo` cluster share it. Cold builds download from
  the network.
- Each run starts a cluster with empty storage. Variants are interleaved, and
  their order rotates per round.
- CPU is user+system time of `bonanza_builder`; RSS is its peak per step.
- Confidence intervals are 95% bootstrap intervals of the difference of
  medians, resampling whole runs, as the edits in a run are not independent.
- Suites: `stress` (`files_*`: 20,000 files behind globs, each analyzed;
  `globs_*`: 10 globs over 40,000 files, only the list length used), `abseil`
  (10 library targets) and `bonanza` (`//cmd/bonanza_builder`).

## Profile of the glob edit: CPU ms per edit

24 edits per variant.

| | M | B | B+ |
|---|---|---|---|
| Total | 2480 | 2897 | 2925 |
| GC background work | 96 | 450 | 446 |
| Building the path tree (`buildPathNodes`, inclusive) | 0 | 226 | 198 |
| Reading the path tree (`readPathNodes`, inclusive) | 0 | 174 | 107 |
| Validation | 68 | 15 | 12 |

The rows are not a complete breakdown. GC is the largest part of B's extra
cost, and B+ does not reduce it. About half of the GC increase is idle-time
GC work on otherwise unused cores. A likely but untested reason is that the
smaller heap of B (peak RSS 357 MB against 429 MB) makes GC run more often.

## Limits

- The Bonanza self-build has one timed run per variant, and supports no
  conclusion by itself: two runs of the same binary differ by 27 s (cold).
- For the `files_*` scenarios the wall time intervals reach several seconds
  either way, so a saving of 1-2 s there cannot be ruled out.
- Many comparisons were made without correction. A single interval that just
  excludes 0 is weak evidence.
- Five abseil runs are excluded in full (B 1, 4, 5; Bp 1; S 4), because the
  first build was sent before the builder had registered with the scheduler.
  They are still in `results.tsv` as rows with a nonzero exit code; rows after
  those are mislabeled (an "edit" may really be a cold build). `cluster.sh` is
  the fixed version, waiting 30 s instead of 2 s. It was used for abseil
  rounds 6-8, Bonanza round 1 except S, and the glob profiles.
- The profile shares other than `globsprof` come from a single run each.
- No unit tests were run on the merged trees.

## Files

- `results/tables.txt`: all medians, ranges and intervals (output of
  `final.py`; `*` means the interval excludes 0).
- `results/results.tsv`: the timed runs. `prof.tsv` and `prof-globs.tsv`: the
  profiled runs. `results-pre.tsv`: trial and profiled runs; not used.
  Columns: suite, step, variant, run, exit code, wall s, builder CPU s, CPU s
  of other cluster processes, builder peak RSS MB, server-side wall s.
- `profiles/`: summaries by `shares.py` and `cum.py`. The raw profiles are
  not included. In the `shares-*` files, "affected paths" is the share used
  above; the categories listed next to it include encryption and upload.
- `scripts/`: as used, with absolute paths of the machine they ran on.
  `run1.sh` is one run, `loop.sh` the interleaving, `runp.sh` the glob
  profiles. `report.py` treats the edits in a run as independent; use
  `final.py`.
- `workloads/`: `generate.py` recreates `stress` and `globs`. `abseil.patch`
  applies to abseil-cpp 20250814.1 (d38452e), which also needs Bonanza's
  `patches/` and the platform in `abseil.BUILD.bonanza_platforms`.
  `bonanza.patch` applies to 3c2fe90e.
