# Synthetic build-graph generator for the scale-up work: calibration, validation and scaling to 10^7 (10^8) keys

2026-12-11. Follows `reference-graphs.md` §6.2, `refgraph-corpus.md` §5.2 and `fanout-design.md` §10–11. Code: `generator/` on this branch (G below; paths relative to it unless absolute). Outputs (`out/`) were kept locally and are not on this branch. Every claim is marked **C** (measured here, file named) or **E** (estimated or inferred). "Lookups" are F6 model resolves (`readcost/f6/sim_final.py`, configuration Q2c); "stage 5" is the recommended design, "today" is #92 with m = 64. No Bazel build other than the Go model's, no cluster, nothing pushed.

## 1. Results

### 1.1 What the generator models

- **Bonanza key types, fitted to each corpus project.** Every generated key is an instance of a key of a corpus graph (one of nine templates: the two recorded Go graphs and seven translated ones). It keeps that key's type, flags, value fields (a joint per-type sample of size, height and degree, so #92's ordering sees the corpus distribution) and the type and height of each dependency (C: `gen.py`).
- **Tiers.** A shared tier that is never replicated (module, repository, toolchain and registration keys, repository roots, environment variables, rule `.bzl` files and hub rule keys, and their closure: 5–26% of a template) and a project tier (packages, targets, configured targets, actions, files: everything else, all actions included) (C: `lib/*.lib.npz`, field `stats_tiers`).
- **Scale = strata.** Size is reached by instantiating the project tier `s` times under one root: `s` projects of the template's shape sharing one infrastructure tier, optionally coupled (`mix`: a fraction of dependencies between two targets go to another stratum's copy). Language mix = several templates, each with its own strata (C: `gen.py`).
- **Re-drawing within a stratum.** Edges into the directory tree and the loading tier's reads of it are re-drawn within (parent type, child type, child height) classes with a locality window, keeping every key's in- and out-degree; the target graph, the action graph and the files each action reads are kept. §3.3 shows that re-drawing more of the target or action graph by type, degree and height fails validation (C).
- **Edit model** for five classes (source, `BUILD`, `.bzl` rule file and macro file, `MODULE.bazel`, unread file): seeds per class plus upward propagation with the pooled per-edge-type change probabilities of the Go recordings (C: `edits.py`).
- **F6 model in Go**, byte-identical to `sim_final.py` on bb-storage and Envoy, 20–30× faster, 3–4 GB at 10^7 keys (C: `out/go_check/`).

### 1.2 Validation at corpus size: 9 of 9 projects pass

Each project's template generates a graph of the project's own size (s = 1, two generator seeds); the real graph and both generated graphs get the same edit draws (paired by template key: 30 source edits of 3 files each; on the two Go graphs also 10 `BUILD`, 5 rule-file, 5 macro, 5 `MODULE.bazel` and 1 unread-file edit), and the Go F6 model.

**Tolerance**, fixed before the final run: every generated graph (both seeds) within **±10% of the real graph on stage 5 and today for no-op and source edit** (the gate's tolerance, `refgraph-corpus.md` §5.2) and on stage 4; **±15% on the medians of the Go-only classes** (BUILD, `.bzl`, MODULE, unread: bimodal, 5–10 draws); shape: keys and value bytes exact, edges ±2%, mean out-degree ±3%, one-parent share ±0.02, longest chain ±15%, in/out-degree p50 and p90 ±1, p99 ±25%. Translated graphs are compared without their cycle-closing edges (§3.2).

| project | keys | shared tier | edges re-drawn | shape checks | no-op stage 5 real / gen | no-op today | source edit stage 5 (median of 30) real / gen | source today | source stage 4 | BUILD stage 5 | verdict |
|---|---|---|---|---|---|---|---|---|---|---|---|
| bb-storage (recorded) | 201,214 | 19% | 1.5% | 12/12 | 968 / 968, 968 | -0.0% | 17,160 / 17,166, 17,226 (+0.4%) | -0.0% | -0.1% | +0.6% | **PASS** |
| Bonanza self-build (recorded) | 185,064 | 24% | 1.4% | 12/12 | 922 / 922, 922 | -0.1% | 13,761 / 13,756, 13,782 (+0.2%) | -0.0% | +0.3% | -0.5% | **PASS** |
| Bazel (translated) | 462,971 | 7% | 0.8% | 12/12 | 582 / 582, 582 | +0.1% | 69,582 / 73,390, 74,014 (+6.4%) | +0.6% | +4.2% | n/a | **PASS** |
| ic (translated) | 481,847 | 5% | 1.6% | 12/12 | 1,614 / 1,614, 1,614 | +0.0% | 28,091 / 27,994, 28,216 (+0.4%) | +0.7% | +0.7% | n/a | **PASS** |
| Selenium (translated) | 640,185 | 6% | 1.8% | 12/12 | 1,764 / 1,764, 1,764 | +0.0% | 21,538 / 21,799, 21,334 (+1.2%) | +0.6% | +0.4% | n/a | **PASS** |
| Envoy analysis (translated) | 436,477 | 9% | 1.0% | 12/12 | 904 / 904, 904 | +0.0% | 87,688 / 87,696, 87,710 (+0.0%) | +1.1% | +0.1% | n/a | **PASS** |
| Envoy 6 libraries, built (translated) | 137,409 | 26% | 0.8% | 12/12 | 436 / 436, 436 | +0.0% | 60,366 / 60,086, 59,786 (-1.0%) | +0.2% | +0.3% | n/a | **PASS** |
| LLVM `clang` analysis (translated) | 165,696 | 8% | 2.0% | 12/12 | 350 / 350, 350 | -0.0% | 105,427 / 106,798, 105,852 (+1.3%) | +0.5% | +1.7% | n/a | **PASS** |
| LLVM 2 libraries, built (translated) | 92,521 | 15% | 1.3% | 12/12 | 348 / 348, 348 | +0.0% | 82,976 / 83,008, 83,110 (+0.2%) | +0.2% | +0.4% | n/a | **PASS** |

C: `out/validate_<project>.json` (`compare` holds every criterion with real, generated, worst deviation and tolerance); table from `python3 report.py validate`. Percentages are the worse of the two generator seeds. Go-only classes in §3.4.

**What this validation does and does not show.** At s = 1 the default generator re-draws only 0.8–2.0% of the edges, so passing says that the tier split, the stratum construction, the edit model and the Go model reproduce the real numbers, and that the directory tree can be re-drawn freely. The stronger test is the rewiring sensitivity (§3.3): re-drawing which files every action reads (`rewire=source`, 4–19% of edges) also passes on all nine projects (worst +8.7%); re-drawing the execution tier fails a source edit by +18%, and re-drawing the target graph by type, degree and height fails BUILD edits by +127% to +170% (C). The generator therefore keeps the target and action graphs of each template, and its scale-up is replication with optional coupling, not a re-synthesis (E for what this means for a real monorepo, §6).

### 1.3 Scaling from 10^5 to 10^7 keys (10^8 generated)

Go series: bb-storage template, `rewire=dirs`, no coupling between strata, median of 5 edit draws per class (C: `out/scale_go.json`; table from `python3 report.py scale go`). Lookups are stage 5 unless marked "today".

| keys | edges | actions | no-op | source edit | BUILD | `.bzl` rule file (shared) | `.bzl` macro | MODULE.bazel | unread file | no-op today | gen / model s | Go RSS |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 201,214 | 810,245 | 973 | 968 | 17,092 | 66,318 | 127,053 | 121,004 | 131,615 | 5,882 | 371,324 | 1 / 6 | 0.2 GB |
| 364,843 | 1.42 M | 1,946 | 968 | 29,706 | 72,222 | 180,579 | 120,770 | 202,568 | 7,726 | 676,880 | 1 / 8 | 0.2 GB |
| 1,019,359 | 3.87 M | 5,838 | 968 | 53,867 | 102,881 | 437,033 | 143,840 | 487,367 | 15,102 | 1.90 M | 2 / 24 | 0.5 GB |
| 2,001,133 | 7.55 M | 11,676 | 968 | 95,007 | 144,869 | 824,561 | 177,670 | 914,003 | 26,166 | 3.73 M | 4 / 44 | 0.9 GB |
| 4,128,310 | 15.5 M | 24,325 | 968 | 171,425 | 214,273 | 1.64 M | 209,731 | 1.84 M | 50,138 | 7.71 M | 9 / 89 | 1.8 GB |
| **10,018,954** | 37.6 M | 59,353 | **968** | **382,041** | **431,521** | 4.09 M | 416,145 | 4.40 M | 116,522 | 18.7 M | 22 / 217 | 3.2 GB |
| 100,014,904 (generated, streamed) | 374 M | 594,503 | 968 (E) | 3.66 M (E) | 3.73 M (E) | 40.5 M (E) | – | 43.5 M (E) | 1.13 M (E) | 187 M (E) | 217 s / not run | (E: ~30 GB) |

The 10^8 row: graph and statistics C (`out/graphs/bbs_1e8/stats.json`, 715 MB compressed); lookups extrapolated with the fits below (E); the Go model would need about 30 GB at 10^8 keys (E: 3.2 GB at 10^7, linear).

**Growth law per edit class** (least-squares fit lookups = a + b × actions over s ≥ 2; C: `python3 growth.py go llvmf cpp`):

| class | Go (bb-storage template): a + b per action | C++ (LLVM, built): b per action | exponent vs keys, Go, 2×10^5 → 10^7 | what grows |
|---|---|---|---|---|
| no-op | 968 + 0 | 0 (348) | 0.00 | nothing: two resolves per repository-tier source key, fixed by construction |
| source edit | 20,169 + **6.12** | **8.92** | 0.80 | the floor: every action-owning frontier key of every stratum is revisited (deep-entry hits) |
| BUILD edit | 65,872 + **6.17** | 9.11 | 0.48 | the same floor; the edit-specific part (about 46k between the frontiers) does not grow |
| `.bzl` macro | 109,434 + 5.05 | 2.19 | 0.32 | floor only (the macro belongs to one stratum) |
| `.bzl` rule file | 29,734 + 68.0 | 40.8 | 0.89 | the rule file is shared: every stratum's configured targets that load it are dirty |
| MODULE.bazel | 60,319 + 73.1 | – | 0.90 | the module tier is shared: everything is dirty |
| unread file | 4,037 + 1.90 | – | 0.76 | the root tree is shared: each stratum's top directories are revalidated |
| today (#92), no-op | 65,396 + 314 | 35.2 | 1.00 | every key (1.87 lookups per key) |

- **The claim holds in the model: the deep-entry floor grows with the action count, not with the edit.** Source and BUILD edits have the same slope (6.1–6.2 lookups per action for Go, 8.9–9.1 for C++), and the BUILD edit's own part stays at about 46k from 0.2 M to 10 M keys. At 10^7 keys a source edit costs 382k lookups and a BUILD edit 432k, against 18.7 M today (2.0% and 2.3%) (C for the numbers, E for transfer to a real monorepo: the strata are copies of one project).
- **Two classes scale with the repository, not with the edit:** a change to a shared rule file or to `MODULE.bazel` dirties every project, about 70 lookups per action (4.1–4.4 M at 10^7, 22–24% of today). Whether a real monorepo's rule files are shared this way is the main uncertainty in those rows (E).
- **Coupling raises the floor slope.** With 5% of target-to-target dependencies pointing to another project (`mix 0.05`), a source edit costs 508k instead of 382k at 10^7 (+33%) and a BUILD edit 610k instead of 432k (+41%); no-op, MODULE and the rule file do not move (C: `out/scale_gomix.json`). The corpus does not measure this coupling (§6).
- **C++ series** (LLVM and Envoy built-library templates, 0.09–10 M keys): source edits 83k → 3.77 M (LLVM) and 59k → 2.07 M (Envoy); 8.9 and 6.1 lookups per action; no-op constant at 348 and 436 (C: `out/scale_llvmf.json`, `out/scale_cpp.json`). C++ propagation uses the Go probabilities (§6).
- **Shape at scale** (C: `stats` of each row): per-type counts × s in the project tier, shared tier fixed; one-parent share 0.778 → 0.774; mean out-degree 4.03 → 3.75; in-degree p99 11 → 8, maximum ×s (`AnalysisEncoders`: 95,728 → 47.5 M parents at 10^8); longest chain constant (252 Go, 190 LLVM, 388 Envoy, 660 for the 4-language mix); keys per configured target 9.7 → 10.0.
- **Language mix** (bb-storage + Bazel + ic + Envoy built, equal key shares; C: `out/scale_mix.json`): 1.39 M and 9.90 M keys, no-op 3,504 (the four repository tiers side by side), source edit 135k and 893k, today 2.3 M and 16.7 M. Its BUILD/`.bzl`/MODULE columns are not meaningful (translated templates have no main-repository packages, §6).
- **Cost of the runs**: generation 17–30 s and the Go model 1.7–7 minutes at 10^7 keys; peak 3.0–4.1 GB in Python and 3.2–4.2 GB in Go, one after the other (C: `gen_seconds`, `f6_seconds`, `py_peak_rss_mb`, `children_peak_rss_mb` in `out/scale_*.json`). The 10^8 graph: 217 s, 0.6 GB RAM, 715 MB on disk (C: `out/gen_stream_1e8.log`).

### 1.4 Other findings

- **Translated corpus graphs: "today" is under-counted by up to 20%.** The translator leaves 45–576 two-key cycles per graph (`ConfiguredTarget`↔`TargetProviders`, `RegisteredToolchainsForType`↔`RegisteredToolchains`). `sim.py`'s DFS order processes them out of order and drops part of the #92 layout below them: Envoy built 158,792 instead of 199,226 (−20%), LLVM built 117,676 instead of 132,408 (−11%), Envoy analysis −6%, ic, Selenium, LLVM analysis −2% to −6%, Bazel 0%. Stage 2–5 numbers are unaffected (C: `out/validate_<project>.json`, `real_cyclic_noop` against `real.f6.noop`). The "today" figures for translated graphs in `refgraph-corpus.md` and `refgraph-envoy-llvm.md` carry this error.
- **BUILD edits are bimodal.** Of 10 random main-repository packages, 3 cost about 125–133k instead of 65–87k on both Go graphs (packages whose targets are reached by toolchain registration or `QueryExpansion`, or by many configured targets). All 8 recorded BUILD commits were in the cheap mode (C: `out/validate_bbs.json`, `out/validate_bon.json`, `out/validate_edits.json`). Report medians; a mean over random packages overstates real commits.
- **What a generator must keep** (§3.3): which files and outputs each action reads (re-drawing it by type and height: source edits +18% on the self-build) and the correlations of the target graph (re-drawing it: BUILD edits ×2.1–2.7). Degree distributions, type mix, heights and one-parent share are reproduced by every mode and say nothing about F6 costs (C).

## 2. What the generator models

**Fitted-template generator ("template and re-draw").** Every generated key is an instance of a key of a corpus graph (the template). It keeps the template key's Bonanza type, override and lookup flags, value fields (size, object height, degree, parent-size field: a joint sample of that type's distribution, so #92's ordering of values has the corpus distribution), and for each dependency the dependency's type and height. The design of `reference-graphs.md` §6.2 (an abstract package/target/action layer and an expander to Bonanza keys) was not built: §3.3 shows why the corpus does not support re-generating the target and action graphs from distributions alone (E for the "not built" judgement, C for the evidence).

| part | what it does | file |
|---|---|---|
| template preparation | drops the few cycle-closing edges of translated graphs (DFS from the root: 0–576 per graph, all `ConfiguredTarget>TargetProviders`, `>ConfiguredRule` and `RegisteredToolchainsForType>RegisteredToolchains`); computes heights, a DFS position per key, the main repository, an anchor per key (the `Target` it belongs to) and the tier split | `gen.py` `analyze()` |
| shared tier | never replicated: module, repository, toolchain and registration types, singleton parameter and encoder keys, source-tier keys that are not plain files (repository roots, environment variables, the override, lookup-flag keys), `.bzl` files of other repositories, `.bzl`/rule keys with ≥ 1,000 parents, and everything these depend on. 5–26% of a template's keys | `gen.py` |
| project tier | everything else: packages, targets, configured targets and their edge keys, actions and their results, outputs, files and directories. All actions are in it | `gen.py` |
| scale | `s` strata: each stratum is one instance of the project tier ("s projects of the template's shape in one repository"); the root (`BuildResult`) depends on every stratum's top keys; shared keys gain parents linearly with `s` | `gen.py` `generate()` |
| re-drawing within a stratum | `rewire=dirs` (default): edges into the directory tree and the loading tier's reads of it are re-drawn: within the class (parent type, child type, child height) the child ends are permuted, with a locality window of 200 stubs in DFS order, and duplicate edges repaired by swaps. In-degree, out-degree, edge types and heights of every key are kept. `source`, `exec` and `all` re-draw progressively more (what an action reads; the execution tier; every project edge): §3.3 | `gen.py` |
| coupling between strata | `mix` = μ: for a fraction μ of (source anchor, child anchor) pairs, all kept edges between the two anchors point to another stratum's copy (one cyclic shift of the strata per pair, so every copy keeps its parents; a `VisibleTarget` and the `TargetProviders` of one dependency stay consistent). Default 0 | `gen.py` |
| language mix | several templates, each with its own strata in proportion to weights; singleton shared keys (one per build) merged, the rest of the shared tiers side by side; no edges between languages | `gen.py --lib a:w --lib b:w` |
| edit model | seeds per class plus upward propagation with the pooled Go change probabilities, per edge type and class (§3.4) | `edits.py` |
| statistics | per-type counts, degree percentiles, longest chain, one-parent share, value bytes, keys per layer (module/repo, source, package/loading, target/analysis, action/execution, top) | `stats.py` |
| F6 model | Go port of `readcost/f6/sim.py` + `sim_final.py` (all stages of sim_final, flat layouts); byte-identical output to sim_final on bb-storage and Envoy (§3.1) | `f6go/f6.go`, binary `f6` |
| 10^8 keys | `gen_stream.py`: the same model, one template, written stratum by stratum (out-degree `uint16`, dependencies `int32`, gzip) with streamed statistics; key attributes follow from the template | `gen_stream.py` |

Parameters (all C: command-line flags of `gen.py`):

| parameter | default | meaning |
|---|---|---|
| `--lib name[:w]` | – | template(s) and weight(s): `bbs`, `bon` (recorded Go), `bazel` (Java), `ic` (Rust), `selenium` (polyglot), `envoy`, `envoy_full`, `llvm`, `llvm_full` (C++) |
| `--scale S` or `--keys N` | – | strata per template, or a key target (strata in proportion to the weights) |
| `--rewire` | `dirs` | `dirs`, `source`, `exec`, `all` (above) |
| `--local` | 200 | locality window, in stubs of the DFS order within a class; `<0` uniform |
| `--mix` | 0 | coupling between strata, fraction of anchor pairs |
| `--hub` | 1,000 | parent count above which a `.bzl`/rule key is shared |
| `--seed` | 1 | random seed |
| edit model: `k`, `k_src`, `n_t` | 3, 2, 2 | files per source edit; source files with a BUILD edit; targets a BUILD edit changes |
| edit model: `unknown` | 0 | P(parent changes) for edge types never observed changing |

## 3. Validation details

### 3.1 The Go port of the F6 model

`f6go/f6.go` ports `sim.py` (the #92 layout `p92`, the DFS order, ranks) and `sim_final.py` (`flags`, `dirtyflag`, `simulate` for today, stages 2–5 and "stage 4 entries but frontier still nested", the synthetic BUILD scenarios, the layout statistics). Ranks are computed in Python exactly as `sim.py` does (sort by height byte, the two 16-bit fields, size, then the raw record) and passed in. On bb-storage's recorded edit (`graphs/bbs2/edit2` against `edit1`, with the four synthetic BUILD scenarios) and on the re-translated Envoy analysis graph (436,477 keys, with its 560 cycles), the output is byte-identical to `sim_final.py` run through `refgraphs/run_model.py`, apart from the order of tied counts in one "visited" line, which follows Python's set iteration (C: `out/go_check/README.txt`, `diff` empty). Time 2.5 s against 49 s (bb-storage) and 3.9 s against about 2 minutes (Envoy). Layouts are stored flat (one `int32` array per layout), so 10^7 keys need 3.2–4.2 GB (C: `out/scale_*.json`). Built with Bazel and the given `--distdir` (rules_go 0.65.0, Go 1.27.4 from the repository cache); the output base was deleted afterwards.

### 3.2 Reference graphs

Corpus graphs as listed in `corpus.py` (C): bb-storage `graphs/bbs2/edit2.full.txt`; the Bonanza self-build step `refgraphs/step1/an/bon/s05_src_812c21c4`; Bazel, ic, Selenium `refgraphs/corpus/out_*/tr/s00_*.lo.full.txt.gz`; Envoy and LLVM built `refgraphs-envoy-llvm/refgraphs/results/*_full/tr/s00_*`; LLVM analysis `results/llvm/tr/s00_*`; the Envoy analysis graph was not kept there and was re-translated here from its saved dump with the unmodified translator (436,477 keys, as published; C: `work/envoy_tr.log`; the 71 MB text graph was deleted after conversion to `lib/envoy.npz`).

The translated graphs contain two-key cycles that Bonanza graphs cannot have. Both the generator's templates and the validation's model reference drop the cycle-closing edges of a DFS from the root (0 for the recorded graphs; 45–576 for the translated ones, ≤ 0.03% of edges). The longest chain is then measured on an acyclic graph: Envoy analysis 416 (the corpus document's 382 came from a DFS over the cyclic graph) (C: `out/validate_envoy.json`).

Shape at s = 1 (default mode; C: `python3 report.py shape`): keys, edges, one-parent share, longest chain and degree percentiles are identical to the real graph in all nine projects, with no duplicate edges dropped; value bytes identical. In `rewire=source` and wider modes the edges differ by 0–1% (duplicates).

### 3.3 Rewiring sensitivity: what a generator must keep

Same validation with progressively more of the project tier re-drawn (C: `out/validate_<project>_rewire_<mode>.json`, `python3 report.py validate _rewire_<mode>` and `goclasses`):

| mode | re-drawn within a stratum | edges re-drawn | result |
|---|---|---|---|
| `dirs` (default) | directory tree, loading-tier reads of it | 0.8–2.0% | 9/9 pass (worst: Bazel source edit +6.4%) |
| `source` | + which files and outputs each action reads (`TargetActionInputRoot`, `FilesRoot`, `FileRoot`, `TargetOutput` reading `SourceTree`) | 4.0–18.5% | 9/9 pass (worst: ic source edit +8.7%, Envoy +8.6%, self-build +7.4%) |
| `exec` | + the execution tier (which action produces which output; an action's own keys) | 7.7–9.0% (Go) | bb-storage pass (source +6.9%, BUILD +9.3%); self-build **fails** (source edit +17.7%) |
| `all` | every project-tier edge (typed configuration model with locality) | 37–42% (Go) | **fails** on both: BUILD +127% (self-build) and +170% (bb-storage); self-build source edit +16.5% |

Go-only classes per mode (stage 5, median of the draws; real / two generator seeds):

| project | mode | BUILD median (mean) | `.bzl` rule file | `.bzl` macro | MODULE.bazel | unread | sim_final synthetic BUILD, range |
|---|---|---|---|---|---|---|---|
| bb-storage | dirs | 68,354 / 68,664, 68,746 (85,731 / 86,100, 86,200) | 116,894 / 119,390, 119,194 | 118,005 / 117,857, 118,245 | 131,704 / 131,583, 131,663 | 5,882 / 5,882, 5,882 | 68,333–95,748 / 66,994–68,608 |
| bb-storage | source | 68,354 / 68,943, 68,806 | 116,894 / 119,610, 119,262 | 118,005 / 118,075, 118,309 | 131,704 / 131,791, 131,731 | 5,882 | 67,388–68,998 |
| bb-storage | exec | 68,354 / 74,694, 72,155 | 116,894 / 119,640, 119,294 | 118,005 / 118,099, 118,349 | 131,704 / 131,817, 131,765 | 5,882 | 69,883–71,394 |
| bb-storage | all | 68,354 / **154,886, 184,416** | 116,894 / 119,606, 119,580 | 118,005 / 119,263, 119,567 | 131,704 / 132,822, 132,860 | 5,882 | 97,512–110,439 |
| self-build | dirs | 81,611 / 81,242, 81,881 (95,386 / 95,093, 95,690) | 123,040 / 123,074, 122,999 | 126,034 / 126,073, 125,940 | 138,194 / 138,228, 138,090 | 5,234 / 5,234, 5,234 | 74,401–75,554 / 75,144–75,675 |
| self-build | source | 81,611 / 79,726, 80,874 | 123,040 / 123,093, 122,982 | 126,034 / 126,036, 125,911 | 138,194 / 138,188, 138,070 | 5,234 | 76,337–76,870 |
| self-build | exec | 81,611 / 87,056, 85,572 | 123,040 / 122,981, 123,051 | 126,034 / 125,986, 125,988 | 138,194 / 138,132, 138,148 | 5,234 | 77,697–78,202 |
| self-build | all | 81,611 / **185,170, 169,557** | 123,040 / 131,108, 130,902 | 126,034 / 128,175, 127,986 | 138,194 / 139,964, 139,678 | 5,234 | 132,087–135,663 |

Reading (C for the numbers, E for the explanations):

- **Shape statistics are not evidence.** Every mode, including `all`, reproduces per-type counts, degree percentiles, one-parent share and the longest chain exactly or within 1% (12/12 shape checks in every run), and the no-op and today numbers within 0.3%. A generator validated on those statistics alone would have passed while doubling BUILD costs.
- **BUILD cost depends on target-graph correlations.** Re-drawing edges one by one breaks them: a target's package, and the `VisibleTarget` and `TargetProviders` keys that point at one dependency, end up pointing at different targets. Each configured target then reaches more packages through its cut, and a changed package dirties more of the graph: ×2.1–2.7. Earlier runs that re-drew everything with no locality window gave ×2.3, and with a window of only 20 stubs ×2.1–2.2 on bb-storage (E: outputs not kept).
- **Source-edit cost depends on who reads an action's outputs.** Re-drawing the execution tier makes popular outputs the products of random actions: +8 to +18% on the Go graphs.
- What can be re-drawn without moving F6 is the directory tree and, within ±9%, which source files actions read.

### 3.4 The edit model against the recorded commits

Edits are applied to the recorded graph of each commit and compared with the recorded changed set's F6 cost on the same graph (10 draws per commit, random package or file of the commit's class, not the committed one; C: `out/validate_edits.json`, `python3 validate_edits.py 10`):

| recorded step | class | changed keys | recorded stage 5 | model median (range) | |
|---|---|---|---|---|---|
| bb-storage `37e65fd` | BUILD | 462 | 69,823 | 67,590 (64,327–125,581) | −3% |
| bb-storage `dc369a9` | BUILD | 226 | 66,775 | 67,561 (64,522–125,628) | +1% |
| bb-storage `aaf8042` | BUILD | 87 | 65,222 | 68,712 (64,977–131,493) | +5% |
| bb-storage `9d99423`, `b1c48c7`, `42d3649` | source | 209, 55, 25 | 17,448, 16,881, 16,799 | 17,158, 17,437, 17,237 | −2% to +3% |
| bb-storage `12a331c`, `9944493` | MODULE | 12, 196 | 131,664, 131,950 | 131,738, 131,620 | 0% |
| bb-storage `8b8786c` reversed | `.bzl` macro | 9 | 57,120 | 117,942 (57,120–121,142) | +106%: the recorded macro is the cheap mode |
| self-build `4a006c74`, `fdedd1eb` | BUILD | 91, 35 | 75,153, 74,976 | 78,315, 79,205 (75,085–134,122) | +4%, +6% |
| self-build `812c21c4` | source | 54 | 13,288 | 13,551 (13,325–16,487) | +2% |
| self-build `cb6d95eb` | source (touches no file an action reads) | 13 | 5,234 | unread model: 5,234 | 0% |
| self-build `3eb694de` | MODULE | 55 | 142,892 | 138,525 | −3% |
| self-build `67dbaccc` reversed | `.bzl` rule file | 91 | 78,825 | 87,636 (74,417–154,231) | +11% |

Seeds per class (C: `edits.py` header): every edit changes the override, the main module's `ModuleWithLocalOverrideRootDirectory` and the main root `SourceTree`; a source edit adds 3 action-read files of the main repository and their directories; BUILD the package's directory chain, the `Package`, 2 of its `Target` keys and 2 source files; `.bzl` rule file a main-repository `CompiledBzlFile` that configured targets load; macro a `CompiledBzlFile` only packages load, plus one loading `Package`; MODULE the main repository's `MODULE.bazel`. Propagation: `P(parent changes | child changes)` per (parent type, child type) and class from `refgraphs/step1/an/changeprob_pooled.json` (both projects; ≥ 2 observations in the class, else the pool over classes, except for source edits, whose 30 observed edge types are taken as complete; unobserved edges 0). Path edges (`SourceTree>SourceTree`, the module root, the override) are seeded, not propagated. Values change; keys are not added or removed (real BUILD commits add 15–167 keys).

## 4. Scaling details

- **Series run** (C: `out/scale_<series>.json`, `run_scale_small.sh`, `run_scale_large.sh`): `go` bb-storage s = 1, 2, 6, 12, 25, 61; `gomix` the same with `mix 0.05` at s = 6, 61; `llvmf` LLVM built s = 1, 13, 126; `cpp` Envoy built s = 1, 10, 98; `mix` four templates at 1.4 M and 9.9 M keys. Each size: statistics, then the Go model on no-op, 5 draws per class, sim_final's synthetic BUILD scenarios.
- **10^5**: the smallest corpus template (LLVM built, 92,521 keys) is the 10^5 point of the C++ series; the Go series starts at 2 × 10^5 (one stratum). A template cannot be shrunk below one stratum.

| series | keys | actions | no-op | source edit | BUILD (median) | no-op today | model s | Go RSS |
|---|---|---|---|---|---|---|---|---|
| LLVM built | 92,521 | 3,300 | 348 | 83,152 | 158,138 | 132,422 | 1 | 0.1 GB |
| LLVM built | 1,038,409 | 42,900 | 348 | 448,526 | 591,639 | 1.53 M | 10 | 0.5 GB |
| LLVM built | 9,945,521 | 415,800 | 348 | 3.77 M | 3.95 M | 14.6 M | 102 | 3.5 GB |
| Envoy built | 137,409 | 3,360 | 436 | 59,414 | 234,783 | 199,282 | 2 | 0.2 GB |
| Envoy built | 1,056,669 | 33,600 | 436 | 286,072 | 1.69 M | 1.60 M | 15 | 0.6 GB |
| Envoy built | 10,044,989 | 329,280 | 436 | 2.07 M | 9.36 M | 15.3 M | 141 | 4.2 GB |
| 4-language mix | 1,385,494 | 18,933 | 3,504 | 135,083 | (n/m) | 2.30 M | 20 | 0.8 GB |
| 4-language mix | 9,903,037 | 158,731 | 3,504 | 892,709 | (n/m) | 16.7 M | 152 | 4.0 GB |
| Go, mix 0.05 | 1,019,359 | 5,838 | 968 | 80,262 | 133,335 | 1.90 M | 28 | 0.4 GB |
| Go, mix 0.05 | 10,018,954 | 59,353 | 968 | 507,845 | 610,005 | 18.7 M | 423 | 3.1 GB |

BUILD on the C++ templates is shown for completeness only: translated graphs carry no change data for BUILD edits, and their package structure is the external repository's (§6); "n/m" = not meaningful (C for the numbers, E for the judgement).

- **10^8 keys** (C: `out/graphs/bbs_1e8/`): bb-storage template, 611 strata, 100,014,904 keys, 374,341,305 edges, one root, one-parent share 0.774, out-degree p50/p90/p99 2/5/40, in-degree 1/3/8, maximum 47.5 M (`AnalysisEncoders`); 9.96 M configured targets, 594,503 actions, 520,096 packages. Format: `outdeg.u16.gz` (50 MB), `deps.i32.gz` (665 MB), `template.npz` and `meta.json` (key layout: root and shared keys, then 611 strata of the template's project keys; per-key attributes follow from the template). Written in 217 s with 0.6 GB of memory. No F6 run: the Go model needs about 3.2 GB per 10^7 keys (E: 30 GB here).
- **Kept graphs** (C, compressed `glib` format, load with `glib.load`): `out/graphs/go_1019359.npz` (15 MB), `go_10018954.npz` (150 MB), `llvmf_1038409.npz` (12 MB), `mix_9903037.npz` (130 MB). The Go model's input is written from them with `glib.write_bin`.

## 5. How to run

The code is in `generator/` on this branch (G below). Python 3 with numpy; the Go model is built with Bazel (rules_go 0.65.0, Go 1.27.4) in `f6go/`.

```
G=$PWD/generator; cd $G                     # from the root of this branch
# once: corpus graphs to compact form (lib/<name>.npz); the Envoy analysis graph is re-translated first:
#   python3 -I ../refgraphs-envoy-llvm/refgraphs/translate.py <envoy s00.sky.pkl.gz> <aq_s00.json.gz> ../graphs/bbs2/edit2.full.txt \
#        work/envoy_s00.lo.full.txt --top=//source/exe:envoy-static --workspace=envoy --touch=<empty file>; gzip -1 work/envoy_s00.lo.full.txt
python3 corpus.py
# the Go model (only if f6 is missing): Bazel with the distdir, never plain `go build`
(cd f6go && bazel --output_base=$G/.ob build --distdir=$G/../distdir //:f6 && cp bazel-bin/f6_/f6 ../f6)

# generate: one template at 10^6 keys, or a language mix at 10^7; --bin also writes the Go model's input
python3 gen.py out/g.npz --lib bbs --keys 1e6 --bin out/g.bin.gz
python3 gen.py out/m.npz --lib bbs --lib bazel --lib ic --lib envoy_full --keys 1e7 [--mix 0.05] [--rewire dirs|source|exec|all]
python3 stats.py out/g.npz                                   # shape statistics
python3 edits.py out/g.npz                                   # one draw per edit class, changed keys by type
# F6 lookups on any graph: changed sets written with glib.write_changed()
./f6 -noop -scen 'NAME=changed.bin' [-build changed.bin] [-layouts] [-only 'today,stage 5'] out/g.bin.gz
# a .full.txt for the Python model or graphstats.py (corpus sizes only: ~500 bytes per key)
python3 -c "import glib; g=glib.load('out/g.npz'); glib.write_full(g, 'out/g.full.txt')"

python3 validate.py [project ...] [--rewire dirs] [--tag T]   # §3: out/validate_<project>[T].json
python3 validate_edits.py 10                                  # §3.4: out/validate_edits.json
./run_scale_small.sh; ./run_scale_large.sh                    # §4: out/scale_<series>.json
python3 gen_stream.py out/graphs/bbs_1e8 --lib bbs --scale 611 # 10^8 keys, streamed
python3 report.py validate|shape|goclasses|scale <series..>|law <series..>   # the tables of this document
```

Run times on this machine (4 cores, shared): a corpus-size validation 1–3 min per project; generation 2 s (2 × 10^5 keys) to about 2.5 min (10^7); the Go model 5 s (2 × 10^5) to several minutes (10^7, all edit classes); 10^8 keys streamed in about 4 minutes (C: `out/scale_*.json` fields `gen_seconds`, `f6_seconds`; `out/gen_stream_1e8.log`).

## 6. Limitations

1. **Change propagation is calibrated on Go only.** Every P(parent changes | child changes) comes from the 55 recorded builds of bb-storage and the Bonanza self-build (`refgraphs/step1/an/changeprob_pooled.json`), pooled per edit class. Java, Rust and C++ graphs get the Go action-level probabilities (`FileRoot>TargetActionResult` 0.60–0.68, `TargetActionResult>TargetActionInputRoot` 0.91–0.97) and the Go analysis-level ones; whether `rules_java`, `rules_rust` or `rules_cc` prune at `TargetProviders` (Go: 0.96, no pruning) is unknown. BUILD and `.bzl` edits on translated graphs are not meaningful anyway: the translated graphs have no `Package` key for the main repository (checked on Bazel: all 473 `Package` keys are external, C), so the BUILD, `.bzl` and MODULE columns are reported for the two Go templates only (C for the gap, E for its consequence).
2. **The `.bzl` and MODULE classes rest on 3 and 4 recorded commits.** The rule-file model is +11% on the one rule-file edit; the macro model is bimodal (57k or 118k on bb-storage, depending on which packages load the macro) and the one recorded macro edit is the cheap mode (§3.4, C). BUILD edits are bimodal too: 10–30% of random main-repository packages cost about 125k on bb-storage instead of 65–70k (packages whose targets are reached by `QueryExpansion`/toolchain registration or by many configured targets); the 8 recorded BUILD commits were all in the cheap mode (C). Real BUILD commits also add and remove keys; the edit model changes values only.
3. **Within a stratum the target graph, the action graph and what each action reads are the template's.** Only the directory tree and the loading tier's reads of it are re-drawn (0.8–2.0% of the edges; `rewire=source`, also validated, re-draws 4–19%). Re-drawing more by type, degree and height fails validation (§3.3). Scale-up is therefore replication: a 10^7-key graph is 50–100 projects of the template's shape sharing one infrastructure tier. Depth does not grow with size (it is the template's: 252 for Go, 639 for Bazel); the corpus shows depth set by the project, not the size (252–639 at 0.2–0.6 M keys, C), but a monorepo's depth at 10^7 is unknown (E).
4. **Coupling between projects (`mix`) is a free parameter.** Nothing in the corpus measures how often a target in one project of a monorepo depends on another project's copy of a library. With `mix = 0` BUILD and `.bzl` costs above the floor stay per project; with `mix = 0.05` they rise (§4). The in-degree of shared keys grows linearly with size; hub libraries of the project tier do not merge across strata (E: in a real monorepo the most popular libraries would be single keys with more parents).
5. **The repository tier is fixed.** The no-op floor (two resolves per repository root, environment variable and override key) is constant by construction. If the number of external repositories grows like keys^β, the floor grows like keys^β (E). A monorepo that vendors its dependencies has few.
6. **Value sizes are copied from the template**, so "today" (#92 layout) numbers for translated templates inherit the gate's correction 3 (sizes sampled from bb-storage); stage 4 and 5 do not depend on sizes.
7. **One requested key.** The root depends on every stratum's top-level targets (a build of the whole repository). A build of one target in a big repository is a sub-closure: take one stratum.
8. **No cross-language edges** in a language mix; no new key types (C++ include scanning, aspects beyond the templates' own).
9. **Model artefact found on the way:** `sim.py` processes the two-key cycles of translated graphs out of order, which under-counts "today" (#92) lookups by 0–20% on the translated corpus graphs (Envoy built 158,792 instead of 199,226; LLVM built 117,676 instead of 132,408; Bazel unchanged). Stage 2–5 are unaffected. The corpus documents quote the cyclic numbers (C: `out/validate_<project>.json`, fields `real_cyclic_noop` and `real.f6.noop`).

## 7. What it needs before it can drive the fan-out experiments

From `fanout-design.md` §10–11:

| fan-out needs | generator today | to do |
|---|---|---|
| implicit graph: type, deps, value and cost of a key derived from a seed on demand, never held anywhere | explicit: arrays in memory up to 10^7, streamed files at 10^8. But every key is (template key, stratum) plus a re-drawn child per re-drawn edge, so an implicit form is close: deps of (k, s) = template deps of k, mapped to stratum s, except re-drawn and mixed edges, which need a per-class permutation that can be computed from a seed (e.g. a keyed hash ranking within a class) instead of a sort | implicit re-draw via keyed hash; a Go reader of the `F6G1`/stream formats inside the synthetic computer (`recursive_computer_replay_test.go` reads `.full.txt`, which is 5 GB at 10^7 keys) |
| unit types and their share; keys per unit incl. very large units; fan-in heavy tail | kept per stratum exactly as in the template (C at s = 1); shared hubs get s× parents; unit sizes do not grow with s | decide whether a monorepo's largest units grow (they do not here) |
| chain depth | template's (252 for Go, 639 Java) | a depth parameter if the experiments need longer critical paths |
| directory locality of edges, for routing | strata are the natural route key (each stratum is one project); within a stratum the template's DFS position and anchor (`Target`) are carried per key (`tmpl`, `stratum` arrays); no path names | emit a path-like route key per key (stratum / template package) |
| value sizes per type | template joint samples per key | – |
| dependencies discovered in several passes | not modelled | needs the recorder's order of dependency discovery (not in the dumps) |
| per-key compute cost | not modelled | cost per type from the profiles (`fanout-design.md` §7: 1.37 ms builder, 2.96 ms storage per key, mean) |
| edits | five classes on any generated graph (§3.4) | edit streams with per-directory recurrence (churn concentrates, `refgraph-corpus.md` §2.4) |
| validation as in the corpus plan: §5.1 statistics and duplication numbers at bb-storage size | §3 checks shape and F6 at every corpus size; the fan-out unit statistics (`units_out.txt`) and the duplication model were not re-run on generated graphs | run `fanout/` models on `rewire=dirs` graphs at s = 1 and at 10^6 |
| C++ and Java propagation | Go probabilities | a native Bonanza recording of a C++ or Java project with BUILD/.bzl commits |

## 8. Files

All under G in the working copy (1.1 GB, of which the 10^8 graph 0.7 GB and the kept 10^6/10^7 graphs 0.3 GB). The code and `lib/` are on this branch; `f6` (the binary), `out/` and `work/` are not:

| file | what |
|---|---|
| `glib.py` | compact graph format (numpy, `.npz`), `.full.txt` reader and writer, the Go model's binary format (`write_bin`, `write_changed`), sim.py's rank, cycle-closing edges |
| `corpus.py` | the nine corpus graphs → `lib/<name>.npz` (with exact sim.py ranks and, for the recorded ones, the recorded changed set) |
| `gen.py` | template analysis (`lib/<name>.h1000.lib.npz`) and the generator |
| `gen_stream.py` | the generator for 10^8 keys, streamed |
| `edits.py` | the edit model |
| `stats.py` | shape statistics |
| `f6go/f6.go`, `f6go/MODULE.bazel`, `f6go/BUILD.bazel`, `f6` | the Go F6 model and its binary |
| `validate.py`, `validate_edits.py` | §3 |
| `scale.py`, `run_scale_small.sh`, `run_scale_large.sh`, `growth.py`, `report.py` | §1.3, §4 and the tables of this document |
| `out/validate_*.json`, `out/validate_edits.json`, `out/validate_run.log` | validation results |
| `out/scale_*.json`, `out/scale_*.log`, `out/gen_stream_1e8.log` | scaling results |
| `out/go_check/` | Go against Python model outputs |
| `out/graphs/` | generated graphs: 1.0 M and 10.0 M (Go), 1.0 M (LLVM), 9.9 M (mix), 100 M (Go, streamed) |
