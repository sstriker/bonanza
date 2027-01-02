# Build time of the final #182 against main

Measured 2 January 2027, with the harness of `../20261231-btree`.
M and M2: upstream main, 2211a719 (M2 is the same binary, A/A).
F: #182, 1a730df1, which is based on that commit.

## Result

#182 is not measurably slower than main in any scenario. Builder CPU is 5-10%
lower in all of them except the glob edit, where the difference is within noise.
Differences from main, with 95% bootstrap intervals:

| scenario | metric | main | A/A | #182 |
|---|---|---|---|---|
| glob edit | builder CPU s | 2.26 | -0.03 (-0.15 to +0.04) | -0.04 (-0.14 to +0.05) |
| glob edit | server-side wall s | 1.89 | -0.01 (-0.10 to +0.03) | -0.05 (-0.14 to +0.01) |
| glob cold | builder CPU s | 2.63 | +0.00 (-0.12 to +0.10) | -0.12 (-0.20 to -0.03) |
| glob cold | server-side wall s | 2.28 | -0.02 (-0.14 to +0.07) | -0.11 (-0.23 to -0.03) |
| files cold | builder CPU s | 27.68 | -0.38 (-1.22 to +0.62) | -2.31 (-3.12 to -1.06) |
| files edit | builder CPU s | 16.73 | -0.31 (-1.36 to +0.48) | -1.36 (-2.39 to -0.56) |
| abseil cold | builder CPU s | 18.96 | -0.38 (-1.32 to +0.15) | -1.68 (-2.57 to -1.18) |
| abseil edit | builder CPU s | 2.43 | -0.09 (-0.15 to +0.01) | -0.23 (-0.28 to -0.13) |

Median per glob edit: 467 MB allocated and 5 GCs on main, 419 MB and 6 on #182;
peak builder RSS 452 and 343 MB. Per cold glob build: 489 and 442 MB allocated.
All other metrics are in `tables.txt`. Which commits of #182 cause the lower CPU
usage was not measured.

## Method

8 rounds, fixed in advance, interleaved (`scripts/loop5.sh`), with an empty
cluster for each run. The orders are balanced over 6 rounds, and rounds 7 and 8
repeat the first two. No run failed and none is excluded. Medians; the 3 edits
of each run are pooled and the bootstrap resamples whole runs
(`scripts/ana5.py`). The intervals are not corrected for the number of
comparisons. The machine was about 15% faster than in the earlier measurements,
so absolute values must not be compared with those. File formats are those of
`../20270102-btree-lists-alloc`.

All 23 test targets of //pkg/model/..., //pkg/bazelclient/... and //cmd/...
pass on F.
