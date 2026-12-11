# Reference graphs: Envoy and LLVM (plan step 5)

2026-12-11. Follows `reference-graphs.md` §8 step 5 and the method of `refgraph-gate.md`. Every claim is marked **C** (measured here, file named; paths are relative to `refgraphs/results/` unless they start with `refgraphs/` or `churn/`) or **E** (estimated or inferred).

## 1. Summary

| | Envoy | LLVM |
|---|---|---|
| analysis target | `//source/exe:envoy-static` at `4d4bc61` (2026-12-10) | `@llvm-project//clang:clang` (overlay in `utils/bazel`) at `c23b95f` (2026-12-11) |
| full-build (replay) targets | 6 libraries: `//source/common/http:filter_manager_lib`, `//source/common/grpc:async_client_lib`, `//source/extensions/filters/udp/udp_proxy:udp_proxy_filter_lib`, `//source/common/listener_manager:listener_manager_lib`, `//source/common/http/http1:codec_lib`, `//source/common/http/http2:codec_lib` | `@llvm-project//llvm:Object`, `@llvm-project//llvm:InstCombine` |
| Skyframe nodes / edges, analysis graph | 129,409 / 862,843 (C: `envoy/stats/s00.sky.json`) | 41,536 / 184,982 (C: `llvm/stats/s00.sky.json`) |
| Skyframe nodes / edges, full build of the replay targets | 88,884 / 3,080,083 (C: `envoy_full/stats/s00.sky.json`) | 42,620 / 529,364 (C: `llvm_full/stats/s00.sky.json`) |
| translated keys / edges, analysis graph | 436,477 / 2,480,320 (C: `envoy/tr/s00_4d4bc6155.stats.json`) | 165,696 / 689,276 (C: `llvm/tr/s00_c23b95fa7.stats.json`) |
| translated keys / edges, replay targets | 137,409 / 769,474 (C: `envoy_full/tr/s00_4d4bc6155.stats.json`) | 92,521 / 382,413 (C: `llvm_full/tr/s00_c23b95fa7.stats.json`) |
| one-parent share, Skyframe / translated (analysis graph) | 0.743 / 0.708 (C) | 0.745 / 0.776 (C) |
| depth (longest chain), Skyframe / translated (analysis graph) | 265 / 382 (C) | 178 / 213 (C) |
| F6 no-op, stage 5 (stage 4), analysis graph | **904** (56,778) (C: `envoy/rows.json`) | **350** (29,498) (C: `llvm/rows.json`) |
| F6 no-op, stage 5 (stage 4), replay targets | **436** (16,886) (C: `envoy_full/rows.json`) | **348** (11,880) (C: `llvm_full/rows.json`) |
| F6 source edit, stage 5, real commits, full build (exact action digests) | **25,254–32,020**, median 26,572, 5 commits (C: `envoy_full/rows.json`) | **8,578** (one `.cpp`) and **64,110** (ADT header), 2 commits (C: `llvm_full/rows.json`) |
| F6 source edit, stage 5, real commits, analysis only (lower / upper bound) | 46,865–91,944, median 63,048 / up to 117,119, 8 commits (C: `envoy/rows.json`) | 13,572–83,278, median 14,110 / up to 113,872, 8 commits (C: `llvm/rows.json`) |
| commits replayed (consecutive, first-parent, date order) | 16: 11 source, 4 `BUILD`, 1 docs (C) | 16: all source (C) |
| commits that change nothing the replay targets read | 9 of 16 (C) | 14 of 16 (C) |
| blocked | github.com and codeload.github.com archive downloads (HTTP 403), cdn.azul.com (remote JDKs), www.antlr.org (antlr jar), telemetry2.aspect.build. All worked around, §5 | github.com archive downloads (worked around); CMake 3.28 on the image too old (3.31 needed; CMake 4.5.1 from PyPI) |

Reading the F6 rows: the gate's verdict holds here (`refgraph-gate.md` §1). Translated graphs may feed the model for no-op and source-edit scenarios, with two caveats. The no-op floor is low by about 20–25% (correction 2, E for these projects). The model was not run for `BUILD` commits; their changed sets are given as counts only. "Full build" rows come from consecutive dumps of a real build, with action digests. "Analysis only" rows bound the result: the lower bound stops at the input roots of the actions that read a changed file; the upper bound assumes every downstream action output changes (`corpus_analyze.py`, `lo` and `hi`).

Why stage 5 is 25–32k for an Envoy source edit when bb-storage's is 9,859: stage 5 revisits one `TargetActionResult`, `TargetOutput` and `FileRoot` per action of the build, whatever the edit. For Envoy commit `2b376d4`, 3,360 `TargetActionResult` and 3,220 `TargetOutput` keys make up most of the 12,598 keys visited, against 175 `SourceTree` (C: `envoy_full/tr/s10_2b376d448.lo.model.txt`). The replay targets have 3,360 `TargetAction` keys against bb-storage's 973, so stage 5 grows with the action count of the build rather than with the edit (E: inferred from these two projects).

## 2. Envoy

### 2.1 Targets

- **Analysis: `//source/exe:envoy-static`** (C: aquery `envoy/stats/s00.aquery.json`). It is the shipped binary with the default extension set, as the plan proposed. It has 27,113 actions: 6,819 object compiles, 2,254 header parses, 5,263 module maps, 708 proto generations and 220 Rust compiles.
- **Full build: the six libraries above.** The window's source commits touch them (`filter_manager.{h,cc}`, `async_client_impl.*`, `udp_proxy_filter.cc`, `filter_chain_manager_impl.*`, the HTTP/1 and HTTP/2 codecs). Their closure has 3,211 compile actions (C: `aquery mnemonic(CppCompile, deps(...))`). A full build of `envoy-static` (9,073 compile actions incl. header parses, C: stock aquery) would take about 3× the narrowed cold build on 4 cores, i.e. about 1.5 h, plus the replay (E). I narrowed for time, not disk.

### 2.2 Shape

| | Skyframe, analysis | Skyframe, full build (replay targets) | translated, analysis | translated, replay targets | bb-storage recording (gate) |
|---|---|---|---|---|---|
| nodes / keys | 129,409 | 88,884 | 436,477 | 137,409 | 201,214 |
| edges | 862,843 | 3,080,083 | 2,480,320 | 769,474 | 810,245 |
| one-parent share | 0.743 | 0.741 | 0.708 | 0.723 | 0.778 |
| depth | 265 | 265 | 382 | 346 | 252 |
| out-degree p50/p90/p99/max | 2/14/79/4,058 | 2/14/1,611/4,058 | 3/7/91/11,747 | 3/8/72/11,747 | 2/5/32/11,877 |
| in-degree p50/p90/p99/max | 1/3/47/59,354 | 1/5/1,350/20,697 | 1/3/29/241,518 | 1/4/41/71,455 | 1/4/11/95,728 |

Files (C): `envoy/stats/s00.sky.json`, `envoy_full/stats/s00.sky.json`, `envoy/tr/s00_4d4bc6155.stats.json`, `envoy_full/tr/s00_4d4bc6155.stats.json`. The text versions (`*.stats.txt`) have per-type counts, degrees, depths and value sizes.

- Skyframe nodes per function, analysis (C): `CONFIGURED_TARGET` 56,048, `FILE_STATE` 25,128, `FILE` 22,466, `PACKAGE_LOOKUP` 5,973, `DIRECTORY_LISTING` 3,599, `BZL_LOAD` 1,953, `PACKAGE` 1,523, `ASPECT` 751, 406 repositories, 59 module extensions. `REGISTERED_TOOLCHAINS` has 4,058 out-edges per configuration (the max out-degree).
- The full-build graph has 2.69 M edges out of 3,994 `ACTION_EXECUTION` nodes: each C++ compile depends on every discovered header `ARTIFACT` individually (C++ include scanning). That is why its edge count is 3.6× the analysis graph's with fewer nodes (C).
- Translated keys per type, analysis (C): `VisibleTarget` 113,140, `TargetProviders` 38,729, `TargetIncomingEdgeTransition` 38,729, `ConfiguredTarget` 35,776, `Target` 34,318, `SourceTree` 28,338, `FileRoot`/`TargetOutput` 17,416, `ActionResult` 13,283, `TargetAction` 12,982. `VisibleTarget` is 2.9× `TargetProviders` here against 1.2× in bb-storage. The gate found this type 15% too high (`refgraph-gate.md` §4.3); Envoy's macros add many implicit dependencies per target, so expect it to be further off (E).

### 2.3 Commit replay

Commits `4d4bc61`..`b94c5d6` (2026-12-10 18:48 to 2026-12-11 14:41), 16 first-parent commits after the base. Per-commit tables: `envoy/rows.json`, `envoy_full/rows.json`. Changed keys per commit: `churn/envoy.jsonl.gz`, `churn/envoy_full.jsonl.gz` (translated, with readable names), `churn/envoy_analysis.sky.jsonl.gz`, `churn/envoy_full.sky.jsonl.gz` (Skyframe nodes).

Full build of the six libraries (C: `envoy_full/summary.txt`, `envoy_full/rows.json`, `envoy_full/stats/skychurn_full.json`):

| step | commit | class | actions executed (sandboxed) | wall | Skyframe nodes changed (digest) | translated keys changed (new/removed) | F6 stage 5 / stage 4 |
|---|---|---|---|---|---|---|---|
| s00 | `4d4bc61` | base (cold) | 1,902 | 1,894 s | – | – | – |
| s01–s04 | 4 commits | 3 source, 1 docs | 0 | ≤1 s | 2 | 0 | – |
| s05 | `16fd71f` | `BUILD` | 119 (911 cache hits) | 539 s | 314 | 3,777 (227/227) | not run |
| s06 | `34ff794` | `BUILD` | 194 (868 cache hits) | 831 s | 383 | 4,536 (422/410) | not run |
| s07 | `dc2255c` | source | 4 | – | 15 | 51 | 26,572 / 43,162 |
| s08 | `aa68caa` | source | 0 | 1 s | 2 | 0 | – |
| s09 | `3233bac` | `BUILD` | 0 | 1 s | 2 | 0 | – |
| s10 | `2b376d4` | source | 2 | 15 s | 7 | 30 | 25,254 / 41,754 |
| s11 | `4f21877` | `BUILD` | 0 | 1 s | 2 | 0 | – |
| s12 | `99979a0` | source (`filter_manager.h`) | 12 | 58 s | 9 | 124 | 27,212 / 43,864 |
| s13 | `e0a8b37` | source | 2 | 16 s | 11 | 30 | 25,408 / 41,980 |
| s14 | `913bc9f` | source (13 files) | 152 | 742 s | 23 | 1,249 | 32,020 / 48,792 |
| s15–s16 | 2 commits | source (tests, CI) | 0 | 1 s | 2 | 0 | – |

- The no-op floor at the Skyframe level is 2 nodes per build: `PRECOMPUTED:build_id` and the workspace-status action (C).
- `BUILD` commits change 314–383 Skyframe nodes by digest, and 433–545 more are "recomputed" (`CONFIGURED_TARGET` has no content digest, `refgraph-gate.md` §5). Their translated changed sets (3,777 and 4,536 keys) count recomputed `ConfiguredTarget` and `TargetProviders` keys as changed, so they are upper bounds (C for the counts, E for how far above "changed" they are). The model was not run for them (gate §7.2).

Analysis only on `envoy-static`, with touched files salted per commit (C: `envoy/rows.json`): 12 of 16 commits change translated keys (lower bound). Stage 5 for the 8 source commits is 46,865–91,944 (lower) and 70,841–117,119 (upper). These are above the full-build values for the narrow targets because `envoy-static` has 12,982 `TargetAction` keys against 3,360 (C).

### 2.4 Extraction cost

Analysis of `envoy-static` with a warm repository cache: 51 s; dump plus parse: about 1 min; aquery: about 1 min; 11 MB per parsed dump, 6 MB per aquery (C: `envoy/summary.txt`, file sizes). Cold build of the six libraries: 1,894 s, 3,994 actions. The output base was 3.1 GB after the replay (C: `envoy_full/summary.txt`), and was expunged afterwards. Translating one analysis dump: about 1 min; one model run on the analysis graph: about 2 min (E: from file timestamps). Translating and modelling the full-build graph (137k keys) takes 8 s and 16 s (C: timed).

## 3. LLVM

### 3.1 Targets

- **Analysis: `@llvm-project//clang:clang`**, as the plan proposed. It has 10,902 actions: 4,880 object compiles, 3,569 header parses (the overlay sets `--features=layering_check` and `--process_headers_in_dependencies`), 510 TableGen runs (C: `llvm/stats/s00.aquery.json`).
- **Full build: `@llvm-project//llvm:Object` and `@llvm-project//llvm:InstCombine`**: 2,076 object compiles and 3,196 header parses (C: `llvm_full/stats/s00.aquery.json`). `clang:clang` would be about 2.5× that, and `llvm-readobj` alone pulls in every target backend (3,807 object compiles, C: aquery). Two commits of the window reach these libraries: `f623a98` (`llvm/lib/Object/DXContainer.cpp`) and `24efb17` (`llvm/include/llvm/ADT/DepthFirstIterator.h`, `GraphTraits.h`, `PostOrderIterator.h`). The rest touch clang, flang, MLIR, libunwind or tests (C: `git diff-tree`).

### 3.2 Shape: Bazel overlay against the CMake/Ninja build of the same tree

| | Bazel overlay, `clang:clang` | Ninja, `clang` | Bazel overlay, Object + InstCombine | Ninja, `LLVMObject LLVMInstCombine` |
|---|---|---|---|---|
| Skyframe nodes / edges | 41,536 / 184,982 (analysis) | – | 42,620 / 529,364 (built) | – |
| actions / build steps | 10,902 | 7,473 (5,977 not phony) | 5,702 | 1,140 (1,078 not phony) |
| C++ compiles | 4,880 objects + 3,569 header parses | 4,250 (+ 9 C) | 2,076 objects + 3,196 header parses | 975 (+ 9 C) |
| code generators | 510 `TdGenerate` | 1,420 custom commands | 46 | 60 |
| files / artifacts | 31,892 (12,849 source) | 12,393 (4,827 source; headers are not in the static graph) | 15,546 (4,579 source) | 2,154 (1,014 source) |
| depth in actions | 15 | 9 (inputs only, phony not counted); 101 through order-only edges | 14 | 5; 27 through order-only edges |
| inputs per step p50/p90/max | 1,365/3,880/6,503 (declared headers included); 4/5/3,872 without headers | 3/3/350 | 1,365/2,631/3,068; 4/5/470 without headers | 3/3/186 |
| headers per object compile | declared: mean 3,218 | discovered: not built | declared: mean 1,840, p50 2,025 | discovered (`ninja -t deps`): mean 428, p50 435, max 1,778, over 1,067 objects |
| files read by exactly one step | 0.17 | 0.71 | 0.10 | 0.93 |
| cold build, 4 cores | – | – | 1,269 s | 685 s |

Files (C): `llvm/stats/s00.aquery.json`, `llvm_full/stats/s00.aquery.json`, `llvm_ninja/clang.ninja.json`, `llvm_ninja/narrow.ninja.json`; graphs `llvm_ninja/clang.dot.gz`, `llvm_ninja/narrow.dot.gz`, deps log `llvm_ninja/narrow.deps.txt.gz`; CMake settings `llvm_ninja/cmake_cache_excerpt.txt` (Release, assertions on, clang only, the overlay's 20 targets, clang 18 from the image).

- The Bazel overlay builds about twice the object files of the Ninja build of the same libraries. It compiles LLVMSupport and TableGen a second time in the exec configuration for the `tblgen` tools, and runs a header parse per header. CMake builds the host tools once in the same configuration (C for the counts, E for the attribution; the split by configuration was not counted).
- Bazel's declared header sets are 4.3× the headers a compile actually reads (1,840 against 428 per object, narrow targets). Bonanza has no input discovery, so its action input roots follow the declared set (gate §7.6, E). This is why one header commit changes 1,757 `TargetActionInputRoot` keys in the translation (§3.3).
- Ninja's static graph has no header edges. The deps log adds 456,872 of them for 1,067 objects, after a build (C).

### 3.3 Commit replay

Commits `c23b95f`..`24efb17` (2026-12-11 08:53 to 14:57 UTC by commit date), 16 first-parent commits. Per-commit tables: `llvm/rows.json`, `llvm_full/rows.json`, `llvm_ninja/replay.tsv`. Changed keys: `churn/llvm.jsonl.gz`, `churn/llvm_full.jsonl.gz`, `churn/llvm_analysis.sky.jsonl.gz`, `churn/llvm_full.sky.jsonl.gz`.

| step | commit | what | Bazel actions executed | Ninja steps run | Skyframe nodes changed | translated keys changed | F6 stage 5 / stage 4 |
|---|---|---|---|---|---|---|---|
| s00 | `c23b95f` | base (cold) | 3,302 | (base rebuilt from HEAD: 465) | – | – | – |
| s01–s10, s12–s15 | 14 commits | clang, flang, MLIR, tests | 0 | 5 (always-run steps) | 2 | 0 | – |
| s11 | `f623a98` | `DXContainer.cpp` | 1 (2 cache hits) | 6 | 5 | 12 | 8,578 / 20,268 |
| s16 | `24efb17` | three ADT headers | 265 (1,492 cache hits), 283 s | 465, 456 s | 107 (91 `ACTION_EXECUTION`) | 9,477 | 64,110 / 75,982 |

(C: `llvm_full/summary.txt`, `llvm_full/rows.json`, `llvm_full/stats/skychurn_full.json`, `llvm_ninja/replay.tsv`.)

- The ADT commit dirties 1,757 compile actions in Bazel through their declared inputs. Bazel's include scanning and action cache let 1,492 of them hit the cache; 265 run, and 91 produce a different output (C). Ninja recompiles the 460 objects whose discovered headers include the changed files (C). The translation changes the input root and the action result of all 1,757 actions (keyed by inputs, like Bonanza), but `TargetActionResult` only where the output digest changed (C: `churn/llvm_full.jsonl.gz`).
- Analysis only on `clang:clang`: 8 of 16 commits change translated keys. Stage 5 is 13,572–17,636 for single-file edits and 83,278 for the ADT commit (lower bounds; upper up to 113,872) (C: `llvm/rows.json`).
- The Skyframe no-op floor is 1 node in the analysis walk (`PRECOMPUTED:build_id`) and 2 with a build (C).

### 3.4 Extraction cost

Analysis of `clang:clang`: 24 s; 2.9 MB per parsed dump, 2.1 MB per aquery (C). Cold build of the narrow targets: 1,269 s. CMake configure: 51 s; the `clang` Ninja graph is 8 MB of DOT (C).

## 4. Tooling changes

All under `refgraphs/`; all C.

| file | what |
|---|---|
| `bazel-patch/skyframe-dump-value-digest.diff` | Two fixes. (1) `hash=` (`hashCode()`) is now opt-in (`-Dskyframe.dump.hash=true`): on the LLVM overlay a `StarlarkList` of `StarlarkInfoWithSchema` values hashes in exponential time, and the first LLVM dump ran for 20 minutes in `hashCode` before I stopped it. (2) `debugPrint` is skipped for `AspectValue` (`sha=skipped`; `-Dskyframe.dump.sha.skip=` sets the list): its `toString` prints a provider map through `Object.toString`, which calls the same deep `hashCode`. Output per value is also capped (`-Dskyframe.dump.sha.cap`, 64 MiB; `capped=1`). The Envoy dumps were made with the gate's binary (with `hash=`); the LLVM dumps with the fixed one. The translator reads `sha=` and the change version only |
| `ghfetch.py` | Rebuilds a refused `github.com/<o>/<r>/archive/<ref>` download from a shallow git fetch: `git archive --format=tar --prefix=<r>-<ref>/ <commit> \| gzip -n` matches GitHub's `.tar.gz` byte for byte. Checked by hand against registry integrity values for grpc, LuaJIT (abbreviated commit), v8 and quiche; every other `.tar.gz` Envoy fetched passed Bazel's own checksum verification. Writes `distdir.bazelrc` with one `--distdir` per archive, so equal basenames do not collide |
| `override_zip.py` | GitHub `.zip` archives cannot be rebuilt byte for byte (`git archive --format=zip` at levels 0–9 never matched). It builds the repository directory as Bazel would (strip prefix, registry patches, overlay files, `MODULE.bazel`) from the zip rebuilt from the pinned commit, for `--override_repository` |
| `lock_urls.py` | Lists every resolved module's archive URL from `MODULE.bazel.lock`, so they can be rebuilt before the first build |
| `corpus_full.sh` | `corpus.sh` with full builds of a target set (execution nodes, action digests), for the source-edit replay |
| `corpus_analyze.py` | `--suffix`, `--rec` (recording or profile), `--touch-repo` (LLVM's files live in `+llvm_configure+llvm-project`, not the main repository), `--no-touch` (full builds have real file digests) |
| `translate.py` | Accepts `rec_profile.py` output in place of the recording |
| `rec_profile.py` | The parts of a recording the translator reads, a few MB |
| `skystats.py` | Shape statistics of a Skyframe dump before translation (= `dump --skyframe=count` plus edges, degrees, depth, one-parent share), with aquery counts |
| `skychurn.py` | Changed Skyframe nodes per commit from consecutive patched dumps: `c` digest changed, `v` recomputed only, `n` new, `r` removed, with repository. Needs no recording |
| `aquery_stats.py`, `ninja_stats.py` | The same bipartite file/step statistics for an aquery action graph and a `ninja -t graph` DOT file (plus `ninja -t deps`) |
| `ninja_replay.sh` | Builds the same commit sequence with Ninja and records steps run per commit |
| `collect.py` | The tables of this report from the files above |

## 5. What was blocked and how it was handled

| host or problem | what it blocked | handled | |
|---|---|---|---|
| `github.com/*/archive/*`, `codeload.github.com` (HTTP 403; this session's GitHub access is scoped to sstriker/bonanza) | 81 source archives for Envoy (module sources and module-extension `http_archive`s); 6 for the LLVM overlay, rebuilt ahead from its lockfile (whether `clang:clang` fetches them was not checked) | `.tar.gz` (and abbreviated-commit URLs): rebuilt from git with `ghfetch.py`, byte-identical, passed with `--distdir`. `.zip` (googleapis, proto-converter, proto-field-extraction, proto-processing, ocp-diag-core): `--override_repository` to directories built from the same commits with `override_zip.py`. These five are local repositories in the graph instead of downloads: their `REPOSITORY_DIRECTORY` nodes have no download work, the rest of the graph is unchanged (E). Injecting the rebuilt zips into the repository cache under the registry digest was refused by this session's permission check and not done | C |
| `cdn.azul.com` (403) | rules_java remote JDKs | `--java_runtime_version=local_jdk --tool_java_runtime_version=local_jdk` (Envoy `user.bazelrc`, LLVM `user.bazelrc`) | C |
| `www.antlr.org` (403) | `antlr-4.13.2-complete.jar` for cel-cpp | Same file from repo1.maven.org (`org/antlr/antlr4/4.13.2/antlr4-4.13.2-complete.jar`), sha256 `eae2dfa1…4d76` as declared, via `--distdir` | C |
| `telemetry2.aspect.build` (403) | aspect rules' telemetry ping | nothing needed | C |
| pyyaml 5.1 `.zip` (LLVM overlay `llvm_repos_extension`) | rebuilt archive does not match the declared sha256 | not needed by `clang:clang` or the replay targets; not fetched | C |
| CMake 3.28.3 on the image | LLVM needs 3.31 | CMake 4.5.1 from PyPI in a venv | C |
| Envoy lockfile churn | In the first Envoy analysis walk, 92,600 nodes per step were recomputed although nothing they read had changed. `git checkout` restored the committed `MODULE.bazel.lock` that Bazel had rewritten, so module resolution re-ran each step and 103 nodes of regenerated repositories (rules_java JDK config repositories, `llvm_toolchain`, `local_config_winsdk`, `androidsdk`) changed digest | Re-ran the walk with `--lockfile_mode=off`: 1 changed node per no-op commit. The first run was discarded. The full-build walk did not show it (2 nodes per no-op commit) and was kept | C |
| LLVM `clang:clang` dump | 20+ minutes in `hashCode` (§4) | patch fixed, binary rebuilt in 53 s | C |

## 6. How to rerun

Paths as in `README.md` (symlinks). Work tree: `/home/user/work` (`corpus/` is symlinked to `refgraphs/corpus`).

```
# Bazel 9.3.3 and the patched binary
curl -LO https://releases.bazel.build/9.3.3/release/bazel-9.3.3-linux-x86_64     # sha256 24f30faa…1334
unzip bazel-9.3.3-dist.zip; patch -p1 < refgraphs/bazel-patch/skyframe-dump-value-digest.diff
cp derived/maven/BUILD.vendor derived/maven/BUILD
BAZEL=/root/.local/bin/bazel EXTRA_BAZEL_ARGS="--tool_java_runtime_version=local_jdk --java_runtime_version=local_jdk" bash compile.sh  # 15 min

# blocked archives (Envoy shown; LLVM: utils/bazel/MODULE.bazel.lock plus pyyaml in extensions.bzl)
python3 refgraphs/lock_urls.py envoy/MODULE.bazel.lock | grep github.com/.*/archive | xargs -n1 python3 refgraphs/ghfetch.py gdist --url
echo "try-import $PWD/gdist/distdir.bazelrc" > ~/.bazelrc
# after a failing build: python3 refgraphs/ghfetch.py gdist <bazel log>   (rebuilds what the log shows as 403)
python3 refgraphs/override_zip.py overrides/googleapis <source.json URL> gdist/googleapis__googleapis__<commit>/<commit>.zip   # and the other four
# Envoy user.bazelrc: local_jdk flags, the five --override_repository lines, --lockfile_mode=off

# analysis walks (patched Bazel, own output base), then full-build walks
OB=$PWD/ob_p_envoy refgraphs/corpus.sh envoy 16 //source/exe:envoy-static
OB=$PWD/ob_p_envoy EXTRA=--jobs=4 refgraphs/corpus_full.sh envoy 16 //source/common/http:filter_manager_lib //source/common/grpc:async_client_lib \
   //source/extensions/filters/udp/udp_proxy:udp_proxy_filter_lib //source/common/listener_manager:listener_manager_lib //source/common/http/http2:codec_lib //source/common/http/http1:codec_lib
ln -s llvm-project/utils/bazel corpus/llvm; echo <HEAD> > corpus/out_llvm/head.txt   # corpus.sh takes HEAD from the checkout
BAZEL=<fixed binary> OB=$PWD/ob_p_llvm refgraphs/corpus.sh llvm 16 @llvm-project//clang:clang
BAZEL=<fixed binary> OB=$PWD/ob_p_llvm EXTRA=--jobs=4 refgraphs/corpus_full.sh llvm 16 @llvm-project//llvm:Object @llvm-project//llvm:InstCombine
bazel --output_base=... clean --expunge                                 # per output base, once extracted

# statistics, churn, translation and F6 per commit
python3 refgraphs/skystats.py out_<w>/s00_*.sky.pkl.gz --aquery out_<w>/aq_s00_*.json.gz --json out_<w>/stats/s00.sky.json
python3 refgraphs/aquery_stats.py out_<w>/aq_s00_*.json.gz --json out_<w>/stats/s00.aquery.json
python3 refgraphs/skychurn.py <name> out_<w> <git dir> refgraphs/churn/<w>.sky.jsonl.gz --summary out_<w>/stats/skychurn_<kind>.json
REC=graphs/bbs2/edit2.full.txt   # gunzip of the committed recording
python3 refgraphs/corpus_analyze.py envoy '' --suffix=_full --no-touch --workspace=envoy --rec=$REC --models=16
python3 refgraphs/corpus_analyze.py envoy //source/exe:envoy-static --workspace=envoy --rec=$REC --models=16
python3 refgraphs/corpus_analyze.py llvm '' --suffix=_full --no-touch --workspace=bazel --rec=$REC --models=16
python3 refgraphs/corpus_analyze.py llvm @@+llvm_configure+llvm-project//clang:clang --workspace=bazel --touch-repo=+llvm_configure+llvm-project --rec=$REC --models=16
python3 refgraphs/collect.py corpus envoy llvm

# LLVM CMake/Ninja (CMake >= 3.31)
cmake -G Ninja -S llvm-project/llvm -B llvm-cmake -DLLVM_ENABLE_PROJECTS=clang -DCMAKE_BUILD_TYPE=Release -DLLVM_ENABLE_ASSERTIONS=ON \
   -DLLVM_TARGETS_TO_BUILD="<the 20 targets of utils/bazel/configure.bzl>" -DCMAKE_C_COMPILER=clang -DCMAKE_CXX_COMPILER=clang++
ninja -C llvm-cmake -t graph clang > clang.dot; python3 refgraphs/ninja_stats.py clang.dot --json clang.ninja.json
ninja -C llvm-cmake LLVMObject LLVMInstCombine; ninja -C llvm-cmake -t deps > deps.txt; ninja -C llvm-cmake -t graph LLVMObject LLVMInstCombine > narrow.dot
python3 refgraphs/ninja_stats.py narrow.dot --deps deps.txt --json narrow.ninja.json
refgraphs/ninja_replay.sh llvm-project llvm-cmake <HEAD> 16 replay.tsv LLVMObject LLVMInstCombine
```

Sanity check before trusting the model: `run_model.py graphs/bbs2/edit2.full.txt graphs/bbs2/edit1.full.txt <wd>` reproduced the gate exactly (no-op 968, source edit 9,859 at stage 5; 29,046 and 38,027 at stage 4) (C: `model_recorded_bbs2.txt`).

## 7. What is in `refgraphs/results/`

Per walk (`envoy`, `envoy_full`, `llvm`, `llvm_full`): `steps.txt` (step, commit, date), `summary.txt` (per step: exit code, wall time, processes, dump size), `rows.json` (per commit: class, files, Bazel's changed/built counts per SkyFunction, translated changed/new/removed keys by type, F6 results lo/hi), `bep_*.json` (build metrics only), `stats/` (Skyframe, aquery and churn statistics), the parsed dumps of the first and last step (`*.sky.pkl.gz`, `parse_dump.py` format), the base aquery (`aq_s00_*.json.gz`; for `envoy_full` also the two `BUILD` steps), `tr/` (translator report, translated-graph statistics of the first and last step, every model output, and the translated base graph where under 50 MB). Intermediate dumps of the other steps are not committed (11 MB each for Envoy); rerun §6 to regenerate them. `churn/` holds the per-commit changed-key sets, compressed: commit hash, date, class, files, then each changed key with type, status and repository.

## 8. Open points

- No change-probability data for `BUILD` commits yet: the patched Bazel still only says "recomputed" for `CONFIGURED_TARGET` and `PACKAGE` (gate §5). Envoy gave 4 `BUILD` commits in 16 (C), and the plan wants them most. Their translated changed sets (3,777 and 4,536 keys) are upper bounds.
- The model's stage 5 seems to scale with the action count (§1). With two projects and one recording this is a reading, not a fit (E).
- `VisibleTarget` is 2.9× `TargetProviders` in the Envoy translation and 1.06× for LLVM. Whether Bonanza resolves Envoy's implicit dependencies per rule (fewer keys) is not known without a Bonanza recording of a C++ project (E).
- The analysis-only replays salt touched files and bound the result. They overstate source edits on a graph as large as `envoy-static` by about 2× against the narrow full build (C for the two numbers; they are not the same target set, so the factor is E).
- The overlay pins Bazel 9.3.2; everything ran on 9.3.3 (patched binary reports `9.3.2- (@non-git)`, as in the gate). No difference was looked for (E).
