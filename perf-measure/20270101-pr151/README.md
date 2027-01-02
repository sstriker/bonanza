# Does #151 bound builder memory?

Measures draft PR #151 ("Let builders evaluate build graphs that don't fit in memory", e066061f) against the branch it is
stacked on, #143 (fe51eb98). Measured 2027-01-01/02.

## Answers

1. **Do the limits bound memory?** Yes, for the part that grows with the number of keys, and only that part. The builder's two
   object caches (`bufferedObjectsLimit` 2 GB, `parsedObjectPool` 1 GB in the demo, AWS and integration deployments) are not
   covered and dominate graphs of this size.
   - With caches at a tenth of that, limits at about 10% of the keys lower the peak RSS of a cold build by 58% on the
     largest graph (796k keys: 3.87 to 1.63 GB), by 38% on Bonanza's own build (2.22 to 1.36 GB) and by 30% on the
     small graph. The saving grows with the graph.
   - With the deployed cache sizes the same limits save 14% on Bonanza's own build and nothing on the small graph.
2. **What do they cost in time?** No slowdown in total time was found on any workload, but small ones can't be excluded: the
   95% interval is about ±15% on the small cold build, and the large builds have only 2 runs per variant. On the small cold
   build, finishing all but the last few keys took about 8-10% longer with any variant of #151; the interval just includes
   zero, and the two larger graphs don't show it. The one slower result on a large build is L10 on Bonanza's cold build with
   small caches (+6.5%, 2 runs each).
3. **Does #151 without limits cost anything?** No measurable time or memory. Builder CPU was 4% higher [+1.3, +6.5] on one of
   the two small cold builds, and not significantly so elsewhere. It makes 75% fewer uploads in cold builds.
4. **Are the results the same?** Yes. Every variant evaluates the same keys to the same values, apart from a fixed set that
   also differs between two runs of the baseline.

## Variants

| | binary | `maximum_resident_keys` / `maximum_awaiting_upload_keys` |
|---|---|---|
| B, B2 | #143 | – (B2 is the A/A run of B) |
| N | #151 | unset |
| L50, L25, L10 | #151 | about 50%, 25%, 10% of the keys that B keeps resident, see below |

| | small graph (bbs2) | Bonanza | large graph (bbs8) |
|---|---|---|---|
| keys B keeps resident, cold | 226,645 | 190,873 | 795,709 |
| L50 | 113,000 / 20,000 | – | – |
| L25 | 57,000 / 10,000 | 48,000 / 10,000 | 200,000 / 20,000 |
| L10 | 23,000 / 5,000 | 19,000 / 5,000 | 80,000 / 10,000 |

An `S` suffix on a workload (bbs2S, bonanzaS, bbs8S) means caches of 200 MB and 100 MB instead of 2 GB and 1 GB.

## Peak builder RSS, MB (median)

| workload | runs | B | B2 | N | L50 | L25 | L10 |
|---|---|---|---|---|---|---|---|
| bbs2 cold, deployed caches | 5 | 3135 | 3210 | 3268 | – | 3260 | 3163 |
| bbs2 edit, deployed caches | 5 | 839 | 826 | 796 | – | 859 | 783 |
| bonanza cold, deployed caches | 2 | 6702 | 6367 | 6458 | – | 5794 | 5606 |
| bonanza edit, deployed caches | 2 | 4018 | 4036 | 4006 | – | 3972 | 3761 |
| bbs2S cold | 5 | 1435 | 1424 | 1342 | 1215 | 1106 | 1023 |
| bbs2S edit | 5 | 810 | 787 | 803 | 849 | 868 | 831 |
| bonanzaS cold | 2 | 2216 | – | – | – | 1577 | 1362 |
| bonanzaS edit | 2 | 1462 | – | – | – | 1240 | 1095 |
| bbs8S cold | 2 | 3872 | – | 3802 | – | 2081 | 1632 |

## Total time, s (median [range])

| workload | B | B2 | N | L50 | L25 | L10 |
|---|---|---|---|---|---|---|
| bbs2 cold | 199 [165–270] | 186 [146–221] | 221 [203–297] | – | 198 [151–211] | 214 [166–237] |
| bbs2 edit | 50 [48–58] | 53 [49–63] | 53 [50–63] | – | 51 [47–55] | 52 [45–57] |
| bonanza cold | 634 [564–703] | 605 [599–610] | 567 [541–593] | – | 591 [576–606] | 551 [537–564] |
| bonanza edit | 212 [212–212] | 198 [187–209] | 196 [188–203] | – | 187 [175–198] | 196 [187–204] |
| bbs2S cold | 202 [182–259] | 189 [172–254] | 231 [174–242] | 203 [139–270] | 181 [157–275] | 195 [153–237] |
| bbs2S edit | 52 [49–55] | 51 [48–56] | 52 [48–54] | 50 [45–54] | 49 [47–51] | 51 [49–54] |
| bonanzaS cold | 561 [558–564] | – | – | – | 534 [523–546] | 598 [596–599] |
| bonanzaS edit | 222 [209–235] | – | – | – | 192 [186–198] | 199 [194–204] |
| bbs8S cold | 798 [788–808] | – | 800 [795–804] | – | 743 [672–814] | 697 [682–711] |

`results/tables.md` has every metric (CPU, heap, live heap, keys, uploads, queue peaks) with ranges and intervals;
`results/pooled.md` compares against B and B2 together, which are the same binary. Much of the noise of the small cold builds
is the last handful of objects, whose upload takes anything from a few seconds to over two minutes in every variant; the
"all but ≤10 keys done" column leaves that out.

## Where the memory is

Top entries of heap profiles (inuse_space) taken near the peak of cold builds, MB. Full tops are in `profiles/`.

| | bonanza B | bonanza L25 | bbs8S B | bbs8S L10 |
|---|---|---|---|---|
| total | 2.97 GB | 2.56 GB | 1.67 GB | 0.69 GB |
| `marshalIntoObjectBuffer` | 1.45 GB (49%) | 1.46 GB (57%) | 0.24 GB (14%) | 0.20 GB (29%) |
| `protorecord.Marshal` | 0.31 GB | 0.07 GB | 0.41 GB | 0.14 GB |
| `slices.Grow` | 0.35 GB | 0.35 GB | – | – |
| `canonicalzstd.Decompress` | 0.28 GB | 0.27 GB | – | – |
| key states (`RecursiveComputer`) | 0.05 GB | – | 0.23 GB | 0.04 GB |

- `marshalIntoObjectBuffer` does not shrink with the limits. Profiles show where memory was allocated, not what retains it,
  so that it is the buffered object cache is an inference: it drops to about 0.2 GB when that cache is given 0.2 GB.
- What the limits remove is serialized values (`protorecord.Marshal`), key states and dependency lists.
- RSS is about twice the live heap throughout, as expected of Go's default GC settings.
- Per key no longer kept, RSS drops by roughly 3.3 KB (bbs8S) to 5 KB (bonanzaS).

## Behaviour of the limits

- `maximum_resident_keys` is a soft bound. Keys that are still being worked on can't be forgotten, so the peak is higher when
  many keys are in progress: 23,000 became 26,000-38,000 (bbs2), and one of two runs with 80,000 reached 149,527 (bbs8S), with
  139,717 keys unevaluated at its peak.
- `maximum_awaiting_upload_keys` holds in cold builds and is exceeded in edits (15,700 with a limit of 5,000 on bbs2S). This is
  intended, and mentioned in the message of the commit that adds it. If a key has graphlets in the cache but none can be reused,
  it is recomputed and the graphlets of all its direct dependencies become required. Those that had completed without writing
  theirs are queued for upload again, all at once. Cold builds have no cached graphlets, so never do this. Counted per cause
  in separate runs (`results/requeue.tsv`, `results/requeue.txt`):

  | | limit | peak awaiting | queued again by recomputed keys | of which by one key | by other causes |
  |---|---|---|---|---|---|
  | bbs2S L10 cold | 5,000 | 5,002 | 0 | 0 | 9 |
  | bbs2S L10 edit | 5,000 | 15,759 | 24,991 | 12,864 | 0 |
  | bonanza L25 cold | 10,000 | 8,020 | 0 | 0 | 7 |
  | bonanza L25 edit | 10,000 | 10,791 | 52,171 | 739 | 0 |

  These keys were already resident, and count towards `maximum_resident_keys` throughout: the peak of resident keys in
  the bbs2S edit was 23,002 with a limit of 23,000.
- L10 re-evaluates some forgotten keys: 1% more computed on bbs2, 5% on Bonanza cold, 0.5% on bbs8S.
- Every completed upload wakes all evaluators that are paused, which then mostly pause again: about 5 million wake-ups in
  Bonanza's edit build, or 60 per upload. In a CPU profile of that build (L25, 150 s) waiting and waking take 6.2 of 107.8 s,
  about 6%, not counting their share of the Go scheduler (8 s in total). Builder CPU as a whole is 2-5% higher than B there,
  which is within noise.

## Identical results

Both builds of the first run of each variant on bbs2, bbs2S, bonanza and bonanzaS were recorded with `record-build-graphs`,
and compared per key (Bonanza's first B run was not recorded, as
its `.bazelrc` lacked a key; B2 is the reference there, and bonanzaS B the second baseline): the value's reference and the list of dependencies (`results/identity-*.txt`).

- bbs2: 226,646 keys in every variant, the same dependencies, and 1 value that differs, for the same key in all pairs.
- bonanza: 190,874 keys; 1,235 values, 5 dependency lists and 30 keys differ, the same ones in all pairs. All but the
  consequences of these are of a single key type.
- Pairs of baseline runs differ in exactly the same keys, so this is the build's own nondeterminism, not #151. Differences inside those
  keys can't be told apart from it.
- bbs8S was not recorded: its builds were only compared by the number of keys.

## Recommendation for the cluster

1. Start with `maximum_resident_keys: 250000` and `maximum_awaiting_upload_keys: 25000`. At 3.3-5 KB per key that is
   around 1 GB of RSS, more when many keys are in progress. The awaiting limit matters, as keys awaiting upload can't be forgotten.
2. Lower the object caches together with it, e.g. to 500 MB and 250 MB. Without that, expect roughly 5 GB or more that the
   limits don't touch (Bonanza's own build: 4.5 GB, with the larger cache about three quarters full). Here, caches of a tenth cost no visible time, but storage was local; check this on the cluster,
   where a cache miss is a network round trip.
3. Then lower `maximum_resident_keys` to 100,000 if more is needed. Values below 10% of a graph's keys were not measured.

By the same per-key figures, a 16.5 GB peak would be caches plus some 2-3 million keys. That is an extrapolation from graphs of
at most 0.8 million keys; no graph of that size fits on this machine.

## Setup and limits of these measurements

- One machine for everything: 4 vCPU Xeon 2.1 GHz, 16 GB RAM, no swap. Client, builder, storage, scheduler and worker share it, so
  times say little about a cluster with remote storage.
- Every run: fresh cluster with empty storage, a cold build, then an edit built by a new builder process. Variants
  interleaved in rotating order, one run at a time. 5 runs per variant on bbs2 and bbs2S; only 2 on the larger ones, which take
  10-15 minutes each. No run in the tables failed. One edit build of bbs8S was cut off by a
  time limit and is left out.
- bbs2 and bbs8 are synthetic workspaces from `scripts/wsgen.py`, with 2 and 8 copies of a layered graph. The graph generator
  on `sstriker/20261213-graph-generator` makes abstract graphs, not workspaces that can be built.
- bbs8S was built cold only. Its hoisted keys were trained on bbs2 and don't fit, so its edit re-evaluated most of the graph.
- All variants use the same trained hoisted keys file. Without one, #143 hoists every key and #151 none, which was not compared.
- Both binaries carry extra counters (`patches/`). Peaks are sampled every 0.5 s, except RSS, which is the kernel's high-water mark.
- "Live heap" is half of the highest GC target, which assumes GOGC=100.
- B's peaks reached 6.7 GB, not 16.5 GB.
- Unit tests were not run.
