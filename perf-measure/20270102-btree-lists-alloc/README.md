# Removing the slowdown of #182 on large globs

Measured 2 January 2027, with the harness of `../20261231-btree`.

## Result

With `prototype.patch` on top of #182, the slowdown on large globs is no longer
measurable. Differences from main, with 95% bootstrap intervals:

| scenario | metric | main | A/A | #182 | prototype |
|---|---|---|---|---|---|
| glob edit | builder CPU s | 2.69 | +0.14 (-0.05 to +0.35) | +0.46 (+0.32 to +0.64) | -0.00 (-0.11 to +0.14) |
| glob edit | server-side wall s | 2.23 | +0.13 (-0.03 to +0.25) | +0.20 (+0.07 to +0.32) | -0.01 (-0.13 to +0.07) |
| glob cold | builder CPU s | 3.10 | +0.12 (-0.08 to +0.41) | +0.40 (+0.12 to +0.77) | -0.05 (-0.19 to +0.27) |
| glob cold | server-side wall s | 2.68 | +0.16 (-0.17 to +0.33) | +0.18 (-0.06 to +0.46) | -0.07 (-0.29 to +0.09) |

The intervals do not rule out a remaining slowdown of up to about 5% of CPU on
the glob edit and 9% on the cold glob build. No slowdown was measurable in
`files` or `abseil` either (`tables.txt`).

Median per glob edit: main 467 MB allocated and 5 GCs, #182 679 MB and 10, the
prototype 432 MB and 6. Peak RSS: 445, 353 and 337 MB.

## Variants and method

M and M2: main, 9f60a450 (M2 is the same binary, A/A). B: #182, ae39bc36.
A: ae39bc36 with `prototype.patch`. 8 rounds, fixed in advance, in a balanced
order (`scripts/loop4.sh`), with an empty cluster for each run. B was not run
on `abseil`. No run failed and none is excluded. Medians; the 3 edits of each
run are pooled and the bootstrap resamples whole runs (`scripts/ana4.py`).

## What the prototype changes

- Packages are evaluated from the start whenever a dependency is missing, so
  with 10 globs #182 reads lists of paths 55 times per build. They are now kept
  in an object associated with the value of Glob, as Starlark strings, and read
  once. `native.subpackages()` is unchanged.
- PatchedMessageList and prollyChunker keep their storage when elements are
  removed from the front. In BenchmarkBuilder this allocates 33% less for
  10,000 paths, but 11% more for 1,000 (317 to 352 KB).

All 23 test targets of //pkg/model/..., //pkg/bazelclient/... and //cmd/...
pass, including the ones that pin digests of trees. The prototype adds no tests.

## How much of the slowdown was garbage collection

#182 minus main with the same raised GC target, 6 runs each, without an A/A
variant (`gc-target/`). The setting applied to the whole cluster and the client.

| setting | scenario | builder CPU s | server-side wall s |
|---|---|---|---|
| GOGC=400 | glob edit | +0.19 (+0.11 to +0.23) | +0.14 (+0.06 to +0.17) |
| GOGC=400 | glob cold | +0.14 (+0.04 to +0.27) | +0.15 (+0.04 to +0.34) |
| GOGC=off, GOMEMLIMIT=2GiB | glob edit | +0.05 (-0.02 to +0.14) | +0.10 (+0.04 to +0.18) |
| GOGC=off, GOMEMLIMIT=2GiB | glob cold | +0.21 (+0.09 to +0.38) | +0.27 (-0.10 to +0.60) |

`results.tsv` columns: suite, step, variant, run, exit code, wall s, builder
CPU s, CPU s of the other processes, peak builder RSS MB, server-side wall s.
`gc.txt`: step, variant, run, then GC count, bytes allocated, mallocs and GC
target before and after the step.
