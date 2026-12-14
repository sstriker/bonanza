# Reference build graphs for the read-path work: corpus and extraction plan

2026-12-11. Research and planning only. No builds, no Bazel, no large fetches were run. What was run: reads of single files from raw.githubusercontent.com, tree-only shallow clones (`--depth=1 --filter=blob:none --no-checkout`, 37 MB in total) to count files, web searches, and reads of local files.

- Each claim is marked **C** (confirmed, with a source tag from §8) or **E** (estimated, or from memory and not checked).
- Not reachable from the machine used, so their numbers come from search-result snippets only (marked "snippet"): arxiv.org, bazel.build, uber.com, cacm.acm.org, chromium.googlesource.com. The GitHub API was also not available for these repositories, so repository sizes on disk are estimates.
- "Bazel 9 status" below means the project pins 9.3.x in `.bazelversion` at HEAD. Whether it analyses on this machine has not been tried for any project except bb-storage and Bonanza.

## 1. Recommendation

Corpus: eight projects, one deferred project, one generator.

| # | project, target | why |
|---|---|---|
| 1 | bb-storage `//cmd/bb_storage` | The existing graph. Kept as the baseline and as the ground truth for the Bazel-to-Bonanza translator (§4.3). |
| 2 | Bonanza `//cmd/bonanza_builder` | Second graph that Bonanza can record natively today. Go plus C++ `protoc` plus JS. |
| 3 | abseil-cpp `//absl/...` | Small, pure C++, header-heavy, no external downloads beyond BCR. Small enough to build fully, and the first candidate for a third native Bonanza recording. |
| 4 | Bazel `//src:bazel` | Java, medium to large. Pins 9.3.3. |
| 5 | dfinity/ic (one Rust binary, to be chosen) | Rust through rules_rust, medium to large, pins 9.3.3. Alternative: openai/codex. |
| 6 | Selenium (`//java/...` plus the JS and Python trees) | The only candidate with five or more languages in one workspace. Pins 9.3.0. |
| 7 | Envoy `//source/exe:envoy-static` | Large C++ with many packages (1,956 `BUILD` files). Pins 9.3.3. |
| 8 | LLVM, Bazel overlay `@llvm-project//clang` and the CMake/Ninja build of the same tree | Large C++ with few packages and very large targets, the opposite shape to Envoy. The Ninja build of the same sources tests the GN/Ninja extraction path on allowed hosts. |
| – | Chromium (GN/Ninja) | Deferred. Not obtainable here (§5). Needs another host. |
| S | Synthetic generator | Hyperscale. Calibrated on 1–8, scaled to 10^7 targets (§6). |

Three things to know before reading further:

1. **Bazel gives structure, not values.** `bazel dump --skyframe=deps` prints keys and edges only. It has no value hashes, so "which keys changed for this edit" cannot be read from it the way the model reads it from two Bonanza dumps. Bazel does report per-function counts of dirtied, changed, rebuilt and cleaned nodes per build. (C: S1, S2)
2. **Only Bonanza's own recordings feed the model unchanged.** Everything else needs a translator from Skyframe nodes to Bonanza keys. The translator can be checked on bb-storage, where both graphs can be produced.
3. **Large projects are analysis-only here.** A full build of Envoy, LLVM or TensorFlow is many core-hours on 4 cores (E). Analysis plus `aquery` gives the action graph without executing it.

## 2. What the model consumes

From `sim.py` and the recorder (`pkg/model/evaluation/prototype_graphlets.go:186-232`) (C):

- One line per variable key: key reference, type name, override flag, value fingerprint, direct dependencies.
- The fingerprint is the `DependenciesHashRecord` reference. The model uses it twice: equality between two recordings decides which keys changed, and the size, height and degree packed into it give #92's ordering of values.
- A key that was a cache hit is dumped without dependencies, so each recording is completed from the previous one (`scripts/complete_graph.py`).
- An edit scenario is two recordings of consecutive builds.

So a usable graph needs: typed keys, edges, a per-key "changed" bit per edit, and a value size per key. Bazel supplies the first two.

## 3. Candidates

Counts are from tree-only clones of HEAD on 2026-12-11 (C: S3). `BUILD` counts `BUILD` and `BUILD.bazel` files in the project's own tree. Target and action counts are not published for any of these projects (searched; nothing found), so they are to be measured in step 2. Disk is the estimated peak during extraction (E), dominated by external repositories.

| project | languages | tier | build system | size at HEAD (C: S3) | Bazel 9 status (C: S4) | hosts beyond BCR and github.com | disk (E) | extraction |
|---|---|---|---|---|---|---|---|---|
| bb-storage | Go | small–medium | Bazel, Bzlmod | 641 files, 84 `BUILD`, 494 `.go`; 201,214 Bonanza keys, 20,842 configured targets, 973 actions (C: S5) | 9.3.3 | none (C: S6) | 3 GB (`external/` is 2.5 GB, C: S7) | Bonanza native; Bazel for calibration |
| bb-remote-execution | Go | small–medium | Bazel, Bzlmod | 427 files, 56 `BUILD` | 9.3.3 | none (C: S6) | 3 GB | Bonanza native (E: same rules as bb-storage) |
| Bonanza | Go, C++ (`protoc`), JS | medium | Bazel, Bzlmod | 1,366 files, 149 `BUILD`, 962 `.go` | 9.3.3 | none (E) | 4 GB | Bonanza native (self-build runs today, C: S8) |
| abseil-cpp | C++ | small | Bazel, Bzlmod, in BCR | 1,622 files, 28 `BUILD` | no pin; 7 `bazel_dep`s (C) | none (C: S6) | under 1 GB | Bazel full build; try Bonanza |
| buildfarm | Java | small | Bazel, Bzlmod | 818 files, 87 `BUILD`, 481 Java | 9.3.3 | Maven Central (C: S6) | 3 GB | Bazel |
| protobuf | C++, Java, Rust, Python | small–medium | Bazel, Bzlmod | 3,816 files, 216 `BUILD` | no pin | not checked | 3 GB | Bazel |
| gVisor | Go, some C++ | medium | Bazel, Bzlmod | 4,760 files, 598 `BUILD`, 2,781 `.go` | 9.3.3 (in `images/default/bazelversion`) | kernel.org listed once (C: S6) | 5 GB | Bazel analysis |
| gRPC | C++, Python, others | medium | Bazel, Bzlmod plus `WORKSPACE` | 10,874 files, 274 `BUILD`, 4,636 C/C++ | **8.7.0** | storage.googleapis.com, mirror.bazel.build (C: S6) | 5 GB | Bazel 8 analysis |
| Selenium | Java, JS/TS, Python, Ruby, .NET, Rust | medium | Bazel, Bzlmod | 5,703 files, 330 `BUILD` | 9.3.0 | Maven, npm, PyPI; RubyGems and NuGet for the Ruby and .NET trees (E), which are not on the allowed list | 6 GB | Bazel analysis of the Java, JS and Python trees |
| Gerrit | Java, TS | medium | Bazel, Bzlmod | 6,308 files, 239 `BUILD`, 4,243 Java | 9.3.0 | 14 plugin submodules with relative URLs (C: S6); on the canonical host they resolve to gerrit.googlesource.com, which is blocked. Whether the GitHub mirror resolves them is not checked | 5 GB | Bazel analysis without plugins |
| Bazel | Java, some C++ | medium–large | Bazel, Bzlmod | 14,939 files, 566 `BUILD`, 5,919 Java | 9.3.3 | cdn.azul.com (JDKs), Maven Central, static.crates.io, mirror.bazel.build (C: S6). cdn.azul.com is not allowed; whether the mirror covers it is not checked | 8 GB | Bazel analysis; full build possible (E: under 1 h) |
| dfinity/ic | Rust | medium–large | Bazel, Bzlmod | 7,156 files, 640 `BUILD`, 4,146 `.rs` | 9.3.3 | download.dfinity.systems (20 references), soliditylang, bitcoin, debian, gnu (C: S6). Pick a target that avoids them | 10 GB | Bazel analysis |
| openai/codex | Rust, TS | medium–large | Bazel, Bzlmod | 11,137 files, 207 `BUILD`, 6,523 `.rs` | 9.3.3 | **chromium.googlesource.com** (three `git_repository` rules for `rusty_v8`), Microsoft and Apple SDK hosts (C: S6) | 10 GB | Bazel analysis of targets that avoid V8 |
| Drake | C++, Python | large | Bazel, Bzlmod | 5,602 files, 282 `BUILD`, 3,671 C/C++ | 9.3.3 | not checked | 10 GB | Bazel analysis |
| Envoy | C++ | large | Bazel, Bzlmod (112 `bazel_dep`s) | 15,792 files, 1,956 `BUILD`, 7,684 C/C++ | 9.3.3 | download URLs not found in the files read; `deps.yaml` lists github.com 176 times (C), the rest (E) | 10–15 GB | Bazel analysis plus `aquery` |
| LLVM | C++ | large | CMake/Ninja (primary), Bazel overlay in `utils/bazel`, GN in `llvm/utils/gn` | 194,499 files, 75,586 C/C++; 223 overlay `BUILD` files, 2,655 `CMakeLists.txt`, 824 GN files | overlay pins 9.3.2 | llvm.org listed twice (C: S6) | 6 GB | Bazel analysis; `cmake -G Ninja` then `ninja -t` |
| TensorFlow | C++, Python | large | Bazel, Bzlmod plus `WORKSPACE` | 39,107 files, 1,374 `BUILD`, 17,902 C/C++ | **8.8.2** | arm.com, apache.org, gnu.org, zlib.net and others (C: S6) | 15 GB or more | Bazel 8 analysis; does not fit in the free disk |
| CockroachDB | Go | large | Bazel, `WORKSPACE` only | 20,517 files, 1,572 `BUILD`, 9,442 `.go` | **custom 7.6.0 fork** | storage.googleapis.com (C: S6) | 10 GB | not Bazel 9; skip |
| Chromium | C++, Java, Rust, TS | very large | GN, then Siso reading the generated `.ninja` files (C: S9) | `src` alone: 524,524 files, 8,272 GN files, 138,418 C/C++ | not Bazel | chromium.googlesource.com and ten more `*.googlesource.com` hosts, CIPD (§5) | 100 GB (C: S9) | `gn desc`, `ninja -t`; other host |

Not chosen, and why: gRPC and TensorFlow pin Bazel 8; CockroachDB pins a fork of 7.6; Gerrit's plugins and codex's V8 need a blocked host; gVisor adds a third Go project where bb-storage and Bonanza already cover Go (keep it as the alternate if Selenium or ic fail to analyse).

## 4. Extraction and mapping

### 4.1 What Bazel 9.3.3 offers

Read from the 9.3.3 sources (C: S1, S2):

| command | output |
|---|---|
| `bazel dump --skyframe=summary` | node count and edge count |
| `--skyframe=count` | node count per SkyFunction name, highest first |
| `--skyframe=deps` | for each done node: its canonical key name, then its direct dependencies in groups (`Group N:`), one key per line. Text. No values. Prints "(direct deps not stored)" for nodes that do not keep edges |
| `--skyframe=rdeps` | the same for reverse dependencies |
| `--skyframe=function_graph` | DOT graph of SkyFunction name to SkyFunction name, one edge per pair |
| `--skyframe=value` | key name and `debugPrint` of the value. Not a stable hash (E) |
| `--skyframe=active_directories`, `active_directories_frontier_deps` | exist in the enum; they belong to remote analysis caching. Not read further |
| `--skykey_filter=<regex>` | restricts `deps`, `rdeps`, `function_graph` |
| BEP `BuildMetrics.BuildGraphMetrics` | `action_count`, `post_invocation_skyframe_node_count`, per-rule-class counts, and per SkyFunction: `dirtied_values`, `changed_values`, `built_values`, `cleaned_values`, `evaluated_values` |
| `aquery --output=jsonproto` (also `--skyframe_state`) | actions, their inputs as depsets, outputs, action keys. Needs analysis only |
| `--execution_log_compact_file` | per executed spawn: input and output digests. Needs a real build |

The dump reads the running server's in-memory graph, so it must follow a build in the same server, with incremental state kept (the default) (E).

### 4.2 Three extraction methods

| method | gives | lacks | use for |
|---|---|---|---|
| **A. Bonanza recording** (`BONANZA_GRAPH_DUMP_DIR`, `scripts/record.sh`) | the exact key graph with fingerprints; edits as consecutive recordings | works only where Bonanza can build. Confirmed: bb-storage (patched branch) and Bonanza itself. README claims rules_go, gazelle, rules_js, rules_oci, rules_python and C++ good enough for `protoc` (C: S7) | 1, 2; try 3 |
| **B. Bazel analysis** (`build --nobuild`, then `dump --skyframe=deps`, `aquery`, BEP) | Skyframe nodes and edges for loading and analysis; the action graph; per-function dirtied and changed counts for an edit | value hashes, value sizes, execution nodes, and which keys changed | 4–8 |
| **C. GN/Ninja** (`gn desc --format=json`, `ninja -t graph`, `-t inputs`, `-t compdb`) | target graph per toolchain; build edges with inputs and outputs | header dependencies (they live in the deps log, which exists only after a build) (E); values; anything like loading or analysis nodes | 8 (Ninja side), Chromium |

Java and Rust have builtins or rules in Bonanza's embedded modules but the self-build does not exercise them (C: `MODULE.bazel` lists rules_go, gazelle, protobuf, rules_js, rules_img, rules_jsonnet, rules_shell, toolchains_llvm). Treat Bonanza recordings of projects 4–8 as out of reach for now (E).

### 4.3 Skyframe to Bonanza keys

Bonanza type names and per-type counts are from `computer.json` and the bb-storage recording (C: S5). Skyframe names are from `SkyFunctions.java` and `FileStateKey.java` at 9.3.3 (C: S1). The pairing is our reading of both and is not validated (E).

| Skyframe | Bonanza | fit |
|---|---|---|
| `FILE_STATE`, `FILE`, `DIRECTORY_LISTING(_STATE)` | `SourceTree` (14,381), `FilesInPackage`, `PackagesAtAndBelow` | good. Both chain a path to its parent |
| `PACKAGE_LOOKUP`, `PACKAGE`, `GLOB(S)` | `Package` (986), `Glob`, `RepoDefaultAttrs` | good |
| (none: targets live inside the `PACKAGE` value) | `Target` (21,120), `PackageTargets` | **synthesise** one `Target` per label that any configured target refers to |
| `BZL_COMPILE`, `BZL_LOAD` | `CompiledBzlFile` (1,084) | good |
| (none) | `CompiledBzlFileGlobal` (178) | synthesise |
| `CONFIGURED_TARGET` | `ConfiguredTarget` (20,842) | good as a node |
| edges between `CONFIGURED_TARGET` nodes | `VisibleTarget` (44,166), `TargetProviders` (37,759), `TargetIncomingEdgeTransition` (37,603), `TargetProvider`, `Select`, `ConfiguredRule(Usage)` | **synthesise**. These are 62% of all keys in bb-storage. Each Bazel edge becomes a small motif |
| `ASPECT`, `LOAD_ASPECTS` | `ConfiguredAspect`, `AspectChain` (none in the bb-storage recording) | unknown |
| `BUILD_CONFIGURATION`, `PLATFORM`, transitions inside `CONFIGURED_TARGET` | `ExecTransition`, `UserDefinedTransition`; configuration is part of the key | partial |
| `REGISTERED_TOOLCHAINS`, `SINGLE_TOOLCHAIN_RESOLUTION`, `TOOLCHAIN_RESOLUTION`, `REGISTERED_EXECUTION_PLATFORMS` | `RegisteredToolchains(ForType)`, `CompatibleToolchainsForType`, `ResolvedToolchains`, `RegisteredExecutionPlatforms` | good |
| `ACTION_EXECUTION`, or an `aquery` action | `TargetAction`, `TargetActionCommand`, `TargetActionInputRoot`, `TargetActionResult` (973 each) | good, one to four |
| `ARTIFACT_NESTED_SET`, derived artifacts | `FilesRoot` (379), `FileRoot` (2,719), `TargetOutput` (2,714) | fair |
| `TARGET_COMPLETION`, `BUILD_DRIVER` | `TargetCompletion`, `BuildResult` | good |
| `BAZEL_MODULE_RESOLUTION`, `MODULE_FILE`, `REGISTRY`, `REPO_SPEC`, `SINGLE_EXTENSION*`, `REPOSITORY_MAPPING`, `REPOSITORY_DIRECTORY` | `Module*`, `ModuleExtensionRepos/Repo`, `CanonicalRepoName`, `HttpFileContents` (668), `HttpArchiveContents`, `ArchiveContents`, `ActionResult` for repository rules | **poor**. Bazel fetches a repository inside one node, as a side effect. Bonanza models each download and each `execute()` as keys |
| `PRECOMPUTED`, `CLIENT_ENVIRONMENT_VARIABLE`, `REPOSITORY_ENVIRONMENT_VARIABLE` | the `BuildSpecification` override and its 70 readers | different by design: Bonanza has one input, Bazel many |

Where the mapping breaks:

1. **No values.** Changed sets have to be derived: exact at the leaves (the files a commit touches), counted per type by BEP, and inferred in between. Proposal: measure, on the Bonanza recordings, the probability per edge type that a parent's value changes when a child's does, and apply it. This is a model on top of the model; say so in every result that uses it.
2. **No value sizes.** #92's nesting order depends on them. Sample from the per-type size distribution of the Bonanza recordings.
3. **Most Bonanza keys have no Skyframe node.** The expansion of one configured-target edge into `VisibleTarget`, `TargetProviders` and `TargetIncomingEdgeTransition` keys is a template. Its correctness decides fan-in and one-parent statistics, which drove the #92 results (77.8% of keys have one parent, C: S10).
4. **Repository fetching** does not map. Take the module and repository part of the graph from Bonanza recordings and scale it by the number of modules and downloads.
5. **Execution nodes need a build.** Use `aquery` for the structure. For projects 4–8 there are then no action results, so "this action's output did not change" is unknown.

Check for 3 and 4: run method B on bb-storage and compare the translated graph with the recording, per type count, in-degree and out-degree distributions, depth, and the cut sizes of f6-design.md §4.1. If the translated graph does not reproduce the 9,859-resolve result within an agreed tolerance, the translated graphs are good for shape statistics only.

## 5. Chromium

- **No graph without a full checkout.** The GitHub mirror `chromium/chromium` holds `src` only. `DEPS` pulls 164 repositories from chromium.googlesource.com, 11 from other `*.googlesource.com` hosts, 130 CIPD packages and 31 GCS objects (plus 85 chrome-internal entries that are conditional) (C: S9). `gn gen` evaluates `BUILD.gn` files inside those repositories, so the mirror alone cannot produce Ninja files (E).
- **No published graph found.** One search for a research dataset or published Ninja files returned tooling only. Published step counts: 57,686 build steps for the `chrome` target on Windows in a 2023 chromium-dev thread (snippet, S11); about 30k when Ninja was written (snippet, S11).
- **Size.** The build instructions ask for at least 100 GB of free disk and 8 GB of RAM, more than 16 GB recommended; a shared git cache of all repositories is about 30 GB (C: S9). `fetch --no-history` is documented (C). A no-history checkout without a build is 30–50 GB (E).
- **Build tool.** Chromium now builds with Siso; `gn gen` still writes `.ninja` files, which Siso reads (C: S9). `ninja -t` tools should still work on them (E).
- **What it needs.** A host that reaches `*.googlesource.com` and chrome-infra-packages.appspot.com, 60 GB of disk for a graph without a build, 16 GB of RAM for `gn desc` on the whole tree (E). `gn gen` takes minutes, not hours (E). A build is not needed, at the price of losing header edges.
- **Until then.** LLVM stands in for the method: it has a Ninja build and a GN build of the same sources on github.com. A static parse of the 8,272 GN files in the mirror would give a rough target graph without evaluating conditions or templates; low fidelity, not recommended (E).

## 6. Hyperscale

### 6.1 What is published

| fact | source |
|---|---|
| Google, January 2015: 86 TB, about 2 billion lines in 9 million source files, 35 million commits; in 2014 about 15 million lines changed in about 250,000 files per week | Potvin and Levenberg, CACM 2016 (snippet, S12) |
| Google: "tens of millions" of build targets; more than 100,000 submissions per day | "Smart Build Targets Batching Service at Google", arXiv 2102.09098 (snippet, S13) |
| Google TAP: more than 13,000 projects, 800,000 builds and 150 million test runs per day | Memon et al., ICSE-SEIP 2017 (snippet, S14) |
| Google, 2016: 30,000 submissions per day | Micco, slides (snippet, S14) |
| Meta: thousands of developers, millions of builds per day with Buck2 | Meta engineering blog, 2023 (snippet, S15) |
| Uber Go monorepo, 2020: more than 70,000 files, nearly 10,000 commits per month | Uber blog (snippet, S16) |

Not found: any published count of Skyframe or DICE nodes, of actions per build, or of nodes dirtied per change, at Google or Meta. The generator's scale targets are therefore extrapolations.

Scale target (E): at bb-storage's ratio of 9.7 keys per configured target, 10^7 targets is 10^8 keys before actions. One build never evaluates the whole repository, so two sizes matter: the repository (packages, source tree, cut sizes of requested keys) and the closure of one build.

### 6.2 Generator

Existing generators, none calibrated on real graph distributions:

- Bazel's old `src/tools/benchmark` code generator: four fixed shapes (10 files, 1,000 files, a chain of 20 dependencies, parallel dependencies). Present at tag 0.4.5, gone by 0.10.0 (C: S17).
- bazel-bench: real projects over real commits (`--project_commits`), and `--patch_file` with a random token for incremental runs. Not a generator (C: S17).
- Gradle's generated Java projects, used for Gradle against Bazel: one module of 50,000 files, or up to 500 modules of 100 files (C: S17).
- Buck2: no public generator found. buck2-change-detector, target-determinator and bazel-diff compute affected targets between two commits; useful for §7, not for generation (C: S17).
- Academic: layered random DAG generators (DAGGEN, TGFF) and WfCommons, which fits recipes to real workflow traces and scales them up. Closest in method. From memory, not checked (E).

Proposed design (E throughout):

1. **Abstract layer.** Generate packages in a directory tree, targets per package, configurations, actions per target, files per package. This is the same intermediate form the translator of §4.3 produces from Bazel, so one expander turns both into Bonanza keys.
2. **Calibrate from the corpus**, per project and pooled: per-type counts relative to targets; out-degree per edge class; in-degree (expect a heavy tail: a few toolchain, proto and base-library targets with thousands of parents); depth (bb-storage's longest chain is 252 keys, C: S10); the share of dependencies that stay within a directory subtree; value sizes per type; and the per-edge-type change probability of §4.3.
3. **Generate** a layered DAG with preferential attachment for fan-in and a locality bias by directory distance. Parameters: number of targets, number of layers, tail exponent, locality, language mix (a mix of the per-project profiles).
4. **Validate** by generating at the size of each corpus project and comparing the model's outputs (resolves per scenario, cut sizes) with the real graph's. A generator that cannot reproduce Envoy from Envoy's parameters is not to be trusted at 10^7.
5. **Edits** drawn from the distributions of §7: files per commit, directory spread, file kind, and how often a file with high fan-in is touched.
6. **Representation.** The Python model holds the graph in dictionaries and lists. 10^8 keys need integer arrays (4 GB for 10^9 edges) and a rewrite of the hot loops, or an implicit graph that is generated on demand. On this machine 10^7 keys is the practical ceiling.

## 7. Realistic edits

Use git history, not appended lines.

1. Take the last 100–200 first-parent commits of the default branch (`git clone --shallow-since` or `--depth`).
2. Classify each commit by what it touches: source files only, `BUILD` files, `.bzl` files, `MODULE.bazel` or lockfiles or dependency pins, files the target does not read. Record files per commit and directory spread. This costs nothing and already feeds §6.2.
3. Replay, per class, a sample of consecutive commits:
   - **Bonanza (1–3):** check out commit n, build, record. Consecutive recordings give the exact changed set. One warm build each: 80–125 s on bb-storage and the self-build with today's code (C: S8).
   - **Bazel (4–8):** keep the server alive, check out commit n, `build --nobuild --build_event_json_file`, read `BuildGraphMetrics` (dirtied, changed, built, cleaned per SkyFunction), dump the graph and diff keys and edges against commit n−1, diff `aquery` action keys. bazel-bench automates the loop and collects BEP.
4. Commits that touch nothing in the target's closure are the "unread file" scenario; keep them and report their share.

`BUILD`, `.bzl` and dependency-bump commits matter most: f6-design.md has no recorded edit of those kinds.

## 8. Plan, in order

Times are for 4 cores and are estimates unless marked. One heavy step at a time; steps 1, 2a, 6 and 7 are light. Free disk is 11 GB; the Bazel cache holds 29 GB of output bases from earlier work (C: `du`), which may still be needed.

| step | what | disk | time |
|---|---|---|---|
| 0 | Decide what may be deleted in the Bazel cache. Without it, steps 4 and 5 run one project at a time and delete each output base after extraction | – | – |
| 1 | Statistics script over a recording: per-type counts, degree distributions, depth, one-parent share, value sizes, per-edge-type change probability. Run on the bb-storage recordings | none | 1 h of work, seconds to run |
| 2a | History classification (§7 steps 1–2) for all eight projects | 1–2 GB of shallow clones | minutes |
| 2b | Bazel on bb-storage: `build --nobuild`, `dump --skyframe=count` and `deps`, `aquery`, BEP. Then one full build for the execution nodes | under 1 GB if the repository cache is warm | 5 min analysis; full build about 3 min (Bazel built `//cmd/bonanza_builder` cold in 186 s, C: S8) |
| 3 | Translator (§4.3) and its check against the recording. **Gate:** decide here whether translated graphs may feed the model or only the statistics | none | 1–2 days of work |
| 4a | Record the Bonanza self-build: cold, then replayed commits | 0.5 GB per 5 recordings (108 MB each, C) | cold 450 s (C: S8), 2 min per edit |
| 4b | abseil-cpp: Bazel full build and extraction; then try a Bonanza build, time-boxed | 1 GB | 15 min; Bonanza attempt 1–2 h |
| 4c | Bazel, ic, Selenium: analysis-only extraction, one at a time | 5–10 GB each, 0.2–1 GB kept (compressed dump) | 10–30 min each, mostly fetching |
| 5 | Envoy; LLVM overlay; LLVM `cmake -G Ninja` and `ninja -t` | 10–15 GB each for the Bazel ones (will not fit beside anything else today); LLVM clone and configure 3 GB | 20–40 min each; CMake configure 5 min |
| 6 | Commit replay (§7 step 3) on a sample of 10–20 commits per project | as the project's step | Bonanza 2 min per commit; Bazel analysis under 1 min per commit after the first |
| 7 | Generator (§6.2): abstract layer, calibration, validation at corpus sizes, then 10^6 and 10^7 | 1–5 GB for generated graphs | 3–5 days of work; the model needs its hot loops rewritten first |
| 8 | Chromium on another host (§5) | 60 GB there | half a day |

Pipe `bazel dump` straight into a parser that assigns integer ids, or through a compressor. Skyframe key names are long, and a text dump of Envoy's graph is several GB (E).

## 9. Risks and open questions

| risk | note |
|---|---|
| The translator is the weak link | Most Bonanza keys are synthesised from Bazel edges. If step 3's check fails, projects 4–8 give shape statistics only, and design parameters still rest on Go projects |
| No changed sets from Bazel | The per-edge change probability is itself fitted on the Go recordings. A C++ header edit or a Java ABI-preserving edit may prune differently |
| Disk | 11 GB free. Envoy and TensorFlow do not fit beside other work |
| Hosts | Not allowed and needed by some targets: cdn.azul.com (Bazel's JDKs), download.dfinity.systems (ic), rubygems.org and nuget.org (Selenium), llvm.org (LLVM overlay, two references). "crates.io" is on the allowed list; rules_rust downloads from static.crates.io, not checked |
| "Pins 9.3.x" is not "analyses here" | Toolchain downloads and host tools can still fail. Nothing was tried |
| Analysis-only graphs miss execution | No action results, no tree artifacts, no input discovery (C++ headers). Action structure comes from `aquery` only |
| Bonanza beyond Go | Unknown how far abseil-cpp gets. bb-storage needed a patched branch (C: S7) |
| Target choice changes the shape | A binary's closure and `//...` differ. Record both where it is cheap |
| Sizes of the hyperscale target | No published node counts. 10^7 targets is an extrapolation from "tens of millions" |
| Chromium stays out | It was requested by name, but needs another host (§5). The LLVM Ninja path is a stand-in for the method, not for the size |

Open questions:

1. May the 29 GB in the measuring machine's Bazel cache be cleared, or can the corpus work have a second machine with 100 GB (which would also take Chromium if the hosts are opened)?
2. Is a small patch to Bazel acceptable, to print a digest per Skyframe value in `dump`? It would give real changed sets for projects 4–8 and remove the largest modelling assumption. Not investigated.
3. Is a corpus graph that is "shape only" (no changed sets) still useful for choosing frontier types, or is the commit replay the minimum?
4. Which target per project? The table in §1 names a guess for each.
5. Should Bonanza support for Java or Rust rules be pursued for the corpus's sake, or is that out of scope?

## 10. Sources

| tag | source |
|---|---|
| S1 | Bazel 9.3.3 sources, read from raw.githubusercontent.com/bazelbuild/bazel/9.3.3: `src/main/java/com/google/devtools/build/lib/runtime/commands/DumpCommand.java` (options, `SkyframeDumpOption`), `.../skyframe/AbstractInMemoryMemoizingEvaluator.java:293-417` (output of each mode), `.../lib/skyframe/SkyFunctions.java`, `.../lib/skyframe/FileStateKey.java` |
| S2 | Same tag: `.../buildeventstream/proto/build_event_stream.proto` (`BuildGraphMetrics`), `.../exec/ExecutionOptions.java` (`execution_log_compact_file`), `.../query2/aquery/AqueryOptions.java` (`skyframe_state`) |
| S3 | Tree-only shallow clones of each repository's default branch, 2026-12-11, counted with `git ls-tree -r` |
| S4 | `.bazelversion` and `MODULE.bazel` of each repository's default branch, raw.githubusercontent.com, 2026-12-11 |
| S5 | `graphs/bbs2/edit2.full.txt.gz` on this branch; `pkg/model/analysis/computer.json` in the Bonanza tree with #92 (001bb7c0) |
| S6 | Host names found in each project's `MODULE.bazel`, `WORKSPACE`, dependency `.bzl` files and `.gitmodules` (same date). A listed host is referenced, not necessarily downloaded from |
| S7 | `README.md` and `docs/building_bb_storage.md` in the Bonanza tree with #92 (001bb7c0) |
| S8 | Unpublished notes: `pr92-vs-pr47.md` §2.4; `bench-incremental-2026-12-10.md`; `read-cost.md` |
| S9 | github.com/chromium/chromium: `DEPS` and `docs/linux/build_instructions.md` on `main`, 2026-12-11 |
| S10 | Unpublished notes: `read-cost.md` (graph structure, longest chain) |
| S11 | Search snippets: chromium-dev thread "Compilation Time is Too Long" (groups.google.com/a/chromium.org/g/chromium-dev/c/kwfR0vwXmKg); "The Success and Failure of Ninja" (neugierig.org) |
| S12 | research.google/pubs/pub45424 (snippet) |
| S13 | arxiv.org/abs/2102.09098 (snippet) |
| S14 | research.google/pubs/taming-google-scale-continuous-testing; slideshare.net/JohnMicco1/2016-0425-continuous-integration-at-google-scale (snippets) |
| S15 | engineering.fb.com/2023/04/06/open-source/buck2-open-source-large-scale-build-system (snippet) |
| S16 | uber.com/blog/go-monorepo-bazel (snippet) |
| S17 | raw.githubusercontent.com: bazelbuild/bazel 0.4.5 `src/tools/benchmark/.../codegenerator/JavaCodeGenerator.java`; bazelbuild/bazel-bench `README.md`; gradle/bazel-comparison `README.md`; facebookincubator/buck2-change-detector, bazel-contrib/target-determinator, Tinder/bazel-diff `README.md` |
