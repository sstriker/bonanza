# Build-time effect of storing lists as B-trees (#182 and #183, reworked)

Measured 1 and 2 January 2027, with the harness of `../20261231-btree`. That
directory's numbers for B-tree lists are for older versions of these changes.

## Result

#182 is slower than main in builds dominated by large globs, and not
measurably slower in the others. With 10 globs that each match 40,000 files,
an edit of the BUILD file takes 0.46 s more builder CPU (+17%, 95% CI +0.37 to
+0.73) and 0.19 s more server-side wall time (+8%, +0.08 to +0.40). A cold
build of it takes +0.39 CPU-s (+13%) and +0.28 s (+10%). #183 on top of #182
has the same CPU cost (+0.41 and +0.31 CPU-s). In a project with 20,000
analyzed files behind globs and in abseil-cpp, no slowdown of either was
distinguishable from noise, and builder CPU medians were 1-14% lower than
main. About 85% of the extra CPU on the glob edit is garbage collection: GC
runs 37 times per edit instead of 7. Much of that runs on idle cores, so wall
time rises less than CPU does. The regression is real but confined to an
extreme case here: about 1 microsecond of CPU per path per glob.

## Variants

| Label | Contents | Commit |
|---|---|---|
| M, M2 | upstream main; M2 is the same binary (A/A) | 9f60a450 |
| B | #182, on M | ae39bc36 |
| B83 | #183, on B | a672db01 |

## Method

8 rounds, fixed in advance, in a balanced order, with a cluster with empty
storage for each run. No run failed and none is excluded. The machine, suites and
metrics are those of `../20261231-btree`: 4 vCPUs shared by the client and the
whole demo cluster; `files` is 20,000 files behind globs, each analyzed;
`globs` is 10 globs over 40,000 files of which only the list length is used;
`abseil` is 10 library targets.

Values are medians [min-max]. Differences are of medians, with 95% bootstrap
intervals that resample whole runs; `*` means the interval excludes 0. Edit
rows pool the 3 edits of each run.

## Tables

**wall s**

| scenario | M | M2 - M (A/A) | B | B - M | B83 | B83 - M |
|---|---|---|---|---|---|---|
| files cold | 38.95 [36.24-48.64] | -0.17 (-4.98 to +4.12) -0.4% | 37.94 [35.96-46.40] | -1.02 (-5.72 to +4.34) -2.6% | 38.58 [35.03-43.54] | -0.38 (-5.37 to +2.18) -1.0% |
| files warm | 21.49 [19.56-26.56] | -0.43 (-1.95 to +2.09) -2.0% | 19.93 [19.17-24.60] | -1.57 (-2.60 to +2.35) -7.3% | 20.07 [18.29-22.34] | -1.42 (-2.99 to +0.69) -6.6% |
| files edit | 20.53 [18.72-24.29] | -0.26 (-2.56 to +2.46) -1.3% | 19.94 [18.45-21.87] | -0.59 (-3.00 to +2.04) -2.9% | 19.34 [18.17-21.22] | -1.20 (-3.39 to +0.80) -5.8% |
| globs cold | 14.20 [13.32-16.60] | -0.72 (-1.68 to +0.82) -5.1% | 14.18 [13.72-16.20] | -0.01 (-1.03 to +1.56) -0.1% | 13.93 [13.50-14.84] | -0.27 (-1.40 to +0.84) -1.9% |
| globs warm | 10.32 [9.78-12.69] | +0.09 (-0.46 to +1.12) +0.9% | 10.80 [10.11-12.11] | +0.48 (-0.21 to +1.41) +4.7% | 10.49 [9.13-11.03] | +0.17 (-0.99 to +0.59) +1.7% |
| globs edit | 12.25 [11.47-14.43] | -0.16 (-0.92 to +0.92) -1.3% | 12.62 [11.44-14.16] | +0.38 (-0.46 to +1.21) +3.1% | 12.23 [11.52-13.03] | -0.02 (-0.85 to +0.67) -0.1% |
| abseil cold | 30.14 [28.35-36.51] | +0.41 (-2.47 to +2.56) +1.4% | 31.22 [28.01-32.49] | +1.07 (-2.13 to +3.05) +3.6% | 29.05 [27.73-33.98] | -1.09 (-3.30 to +1.86) -3.6% |
| abseil warm | 3.82 [3.52-4.72] | -0.10 (-0.50 to +0.28) -2.6% | 3.96 [3.43-4.43] | +0.13 (-0.36 to +0.41) +3.5% | 3.62 [3.40-4.37] | -0.21 (-0.55 to +0.17) -5.4% |
| abseil edit | 3.38 [3.18-4.18] | +0.04 (-0.27 to +0.30) +1.2% | 3.54 [3.07-4.19] | +0.16 (-0.20 to +0.51) +4.7% | 3.25 [3.06-3.97] | -0.12 (-0.44 to +0.21) -3.7% |

**server-side wall s**

| scenario | M | M2 - M (A/A) | B | B - M | B83 | B83 - M |
|---|---|---|---|---|---|---|
| files cold | 31.69 [29.38-40.44] | +0.20 (-3.73 to +3.63) +0.6% | 30.93 [29.32-38.19] | -0.76 (-4.77 to +4.06) -2.4% | 31.29 [28.39-36.25] | -0.40 (-5.05 to +1.95) -1.3% |
| files warm | 15.91 [14.47-20.24] | -0.24 (-1.39 to +1.88) -1.5% | 14.51 [14.07-18.38] | -1.40 (-2.14 to +1.72) -8.8% | 14.48 [13.19-16.33] | -1.42 (-2.35 to +0.06) -9.0% |
| files edit | 14.89 [13.50-17.96] | -0.03 (-2.02 to +1.84) -0.2% | 14.47 [13.32-16.13] | -0.42 (-2.52 to +1.48) -2.8% | 14.01 [13.25-15.54] | -0.89 (-2.98 to +0.54) -6.0% |
| globs cold | 2.66 [2.59-3.27] | +0.00 (-0.24 to +0.19) +0.1% | 2.94 [2.63-3.49] | +0.28 (+0.02 to +0.64) +10.4%* | 2.82 [2.57-3.10] | +0.16 (-0.06 to +0.23) +6.1% |
| globs warm | 0.55 [0.51-0.69] | +0.00 (-0.06 to +0.07) +0.8% | 0.52 [0.51-0.69] | -0.03 (-0.08 to +0.06) -5.3% | 0.50 [0.48-0.59] | -0.05 (-0.11 to +0.02) -9.4% |
| globs edit | 2.29 [2.12-2.54] | -0.02 (-0.14 to +0.21) -0.7% | 2.48 [2.23-2.96] | +0.19 (+0.08 to +0.40) +8.3%* | 2.43 [2.25-2.69] | +0.14 (+0.04 to +0.22) +6.0%* |
| abseil cold | 29.29 [27.50-35.49] | +0.36 (-1.94 to +2.43) +1.2% | 30.26 [27.15-31.58] | +0.98 (-1.97 to +2.95) +3.3% | 28.16 [26.87-33.05] | -1.12 (-2.65 to +1.75) -3.8% |
| abseil warm | 3.25 [2.98-4.05] | -0.06 (-0.40 to +0.29) -1.9% | 3.37 [2.91-3.79] | +0.12 (-0.32 to +0.36) +3.8% | 3.04 [2.89-3.75] | -0.21 (-0.48 to +0.15) -6.5% |
| abseil edit | 2.81 [2.64-3.52] | +0.06 (-0.23 to +0.26) +2.0% | 2.95 [2.54-3.57] | +0.14 (-0.19 to +0.41) +4.8% | 2.69 [2.52-3.35] | -0.12 (-0.40 to +0.18) -4.2% |

**builder CPU s**

| scenario | M | M2 - M (A/A) | B | B - M | B83 | B83 - M |
|---|---|---|---|---|---|---|
| files cold | 35.12 [32.86-43.83] | -0.40 (-4.27 to +4.08) -1.1% | 33.37 [31.55-40.00] | -1.76 (-5.38 to +1.87) -5.0% | 33.05 [30.69-37.06] | -2.08 (-5.71 to +0.14) -5.9% |
| files warm | 20.95 [19.49-25.35] | -0.33 (-1.87 to +2.04) -1.6% | 18.58 [18.17-23.82] | -2.37 (-3.24 to +1.00) -11.3% | 18.12 [16.66-19.84] | -2.82 (-3.94 to -1.47) -13.5%* |
| files edit | 21.05 [19.64-25.63] | +0.23 (-2.48 to +2.61) +1.1% | 20.04 [18.47-22.13] | -1.01 (-3.43 to +1.10) -4.8% | 18.96 [18.40-20.48] | -2.09 (-4.47 to -0.75) -9.9%* |
| globs cold | 3.10 [2.96-3.65] | -0.01 (-0.30 to +0.17) -0.3% | 3.49 [3.16-4.28] | +0.39 (+0.09 to +0.99) +12.6%* | 3.41 [3.19-3.60] | +0.31 (+0.02 to +0.49) +10.0%* |
| globs warm | 0.77 [0.70-0.94] | -0.02 (-0.08 to +0.11) -2.6% | 0.73 [0.70-0.93] | -0.04 (-0.11 to +0.05) -5.2% | 0.69 [0.67-0.79] | -0.08 (-0.15 to +0.01) -9.7% |
| globs edit | 2.74 [2.55-3.08] | -0.05 (-0.15 to +0.25) -1.8% | 3.20 [2.92-3.84] | +0.46 (+0.37 to +0.73) +16.8%* | 3.15 [2.92-3.46] | +0.41 (+0.35 to +0.50) +15.0%* |
| abseil cold | 22.83 [22.29-28.32] | +0.66 (-0.98 to +1.52) +2.9% | 22.60 [20.64-23.77] | -0.23 (-2.01 to +0.91) -1.0% | 21.17 [20.46-24.25] | -1.66 (-2.75 to -0.36) -7.2%* |
| abseil warm | 3.33 [3.09-3.92] | -0.13 (-0.27 to +0.16) -3.9% | 3.23 [2.92-3.52] | -0.10 (-0.38 to +0.12) -3.0% | 2.92 [2.85-3.44] | -0.41 (-0.51 to -0.10) -12.2%* |
| abseil edit | 2.91 [2.77-3.51] | +0.09 (-0.09 to +0.25) +3.3% | 2.89 [2.60-3.34] | -0.02 (-0.20 to +0.15) -0.7% | 2.66 [2.56-3.35] | -0.25 (-0.40 to -0.05) -8.6%* |

**peak RSS MB**

| scenario | M | M2 - M (A/A) | B | B - M | B83 | B83 - M |
|---|---|---|---|---|---|---|
| files cold | 630 [599-645] | -2 (-23 to +14) -0.3% | 627 [612-639] | -3 (-19 to +11) -0.5% | 625 [601-634] | -5 (-19 to +7) -0.8% |
| files warm | 691 [647-707] | +5 (-41 to +33) +0.7% | 688 [663-706] | -3 (-20 to +32) -0.5% | 680 [635-700] | -11 (-36 to +25) -1.6% |
| files edit | 598 [576-659] | +4 (-31 to +44) +0.7% | 586 [574-663] | -11 (-38 to +18) -1.9% | 602 [574-672] | +5 (-31 to +66) +0.8% |
| globs cold | 647 [576-711] | -56 (-107 to +71) -8.7% | 643 [572-684] | -4 (-74 to +52) -0.6% | 628 [589-690] | -19 (-79 to +56) -3.0% |
| globs warm | 584 [463-660] | -49 (-82 to +67) -8.3% | 570 [487-620] | -14 (-88 to +32) -2.4% | 543 [509-582] | -41 (-79 to +9) -7.1% |
| globs edit | 448 [398-486] | -14 (-25 to -4) -3.2%* | 361 [348-381] | -87 (-94 to -78) -19.3%* | 359 [343-373] | -88 (-97 to -80) -19.8%* |
| abseil cold | 539 [530-558] | +11 (-3 to +15) +2.0% | 545 [539-553] | +6 (-4 to +13) +1.2% | 553 [539-573] | +14 (-1 to +23) +2.6% |
| abseil warm | 542 [532-559] | +3 (-10 to +22) +0.6% | 541 [534-552] | -2 (-13 to +9) -0.3% | 553 [542-566] | +11 (-1 to +23) +2.0% |
| abseil edit | 389 [361-500] | +1 (-14 to +11) +0.3% | 386 [367-462] | -3 (-13 to +4) -0.8% | 394 [365-515] | +5 (-6 to +12) +1.4% |

For `globs`, full wall time is mostly the client scanning and uploading files,
so the server-side time is the one to look at.

`results/tables.txt` also has comparisons against M and M2 pooled, and paired
by round. Those agree on the glob edit and glob cold regressions. In the
paired comparison, full wall time of `globs` warm is +0.37 s for B but -0.38 s
for B83, with both intervals excluding 0; server-side time does not rise for
either, so this is most likely client-side noise.

## Where the extra CPU on the glob edit goes

Profiles of 24 edits per variant (3 runs of 8), CPU ms per edit:

| | M | B |
|---|---|---|
| Total | 2474 | 2855 |
| GC background work | 103 | 430 |
| ... of which on idle cores | 43 | 208 |
| Building the path tree (`buildPathNodes`, inclusive) | 0 | 217 |
| Reading the path tree (`readPathNodes`, inclusive) | 0 | 167 |
| Loading the flat Glob value (`GetValue`, mostly validation) | 87 | 9 |
| Copying the flat list (`RepeatedString.ToSlice`) | 42 | 0 |

The rows are not a complete breakdown. Other rows that fell, such as the
directory walk (1441 to 1308 ms), offset most of the cost of building and
reading the trees; the code of the walk is not expected to differ, so part of
this may be noise. That makes the 85% for GC a rough figure.

Runtime counters, 24 further edits per variant:

| per edit | M | B | B83 |
|---|---|---|---|
| GC cycles | 6.8 | 37.3 | 36.9 |
| Allocated | 468 MB | 681 MB | 681 MB |
| Allocations | 5.6 M | 6.4 M | 6.4 M |
| Heap size that triggers the next GC | 115 to 302 MB, growing per edit | 37 to 46 MB | 38 to 45 MB |

So B allocates 45% more, and it keeps less in memory, so that Go collects
at a much lower heap size. On main the heap in use grows with each edit, which
makes GC rarer. The demo cluster builds one small project at a time; a builder
with a larger live heap would collect less often, and should see less of this
cost. That was not measured.

## Limits

- Outside the glob scenarios this shows no slowdown, but it does not prove
  there is none. The wall time intervals of B against M still allow up to
  +4.3 s (files cold), +2.4 s (files warm), +2.0 s (files edit), +3.1 s
  (abseil cold), +0.4 s (abseil warm) and +0.5 s (abseil edit).
- Many comparisons were made without correction. The A/A comparison has a
  false positive itself: peak RSS of the glob edit, M2 against M.
- The lower CPU in `files` is clear for B83 (warm and edit). For B, its
  interval excludes 0 only in the paired comparison.
- The Bonanza self-build was not measured.
- No unit tests were run as part of this.

## Files

- `results/`: `results.tsv` (timed), `prof-globs.tsv` (profiled),
  `gc-globs.tsv` (runs with GC counters) and `gc.txt`. Columns of the `.tsv`
  files are as in `../20261231-btree`. `gc.txt` has step, variant, run, and
  then GC cycles, bytes allocated, allocations and next GC size, before and
  after the step.
- `scripts/`: as used. `final2.py` and `md.py` make the tables. The workloads
  are in `../20261231-btree/workloads`.
- `profiles/`: text summaries; the raw profiles are not included.
