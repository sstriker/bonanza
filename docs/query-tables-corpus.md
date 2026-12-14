# Query tables on the Envoy and LLVM reference graphs

2026-12-14. Predicts how many keys a Bonanza query reaches before and after "one `PackageDependencies` table per package" (`sstriker/20261214-query-tables`, design in `docs/query-design.md` §4.0), on the Envoy and LLVM graphs of `refgraph-envoy-llvm.md`. As in the other corpus documents, every number is marked **C** (computed here; the file is named) or **E** (estimated or inferred). Paths are relative to `refgraphs/results/` unless they start with `refgraphs/` or `docs/`.

Keys stand for tag resolves on a *new query over a warm tree*, the scenario measured on bb-storage: every key is a cache hit and costs about 2 `ResolveTag` calls (`docs/query-measurements.md`, "evaluation only").

## 1. Summary

| project | query | results | keys before | keys after | after / before |
|---|---|---|---|---|---|
| bb-storage (measured) | `deps(//cmd/bb_storage)` | 5,055 | 15,601 | 6,530 | 0.42 |
| bb-storage (measured) | `deps(//cmd/bb_storage, 2)` (Q4) | 103 | 1,062 | 1,079 | 1.02 |
| Envoy | `deps(//source/exe:envoy-static)` | 27,099 (C) | 60,000–61,600 (E) | 7,300–8,900 (E) | 0.12–0.15 |
| Envoy | `rdeps(deps(//source/exe:envoy-static), //source/common/buffer:buffer_lib)` | 2,051 (C) | as `deps(envoy-static)` (E) | as `deps(envoy-static)` (E) | 0.12–0.15 |
| Envoy | `rdeps(//..., //source/common/buffer:buffer_lib)` | – | ≥ 88,000 (E) | ≥ 14,500 (E) | about 0.16 |
| Envoy | `deps(//source/common/common:hash_lib)` (narrow) | 528 (C) | 1,500–2,200 (E) | 450–1,260 (E) | 0.31–0.58 |
| Envoy | `deps(//source/exe:envoy-static, 2)` (Q4 shape) | 104 (C) | 400–1,140 (E) | 280–1,030 (E) | 0.70–0.91 |
| LLVM | `deps(@llvm-project//clang:clang)` | 13,041 (C) | 26,700–27,200 (E) | 680–1,290 (E) | 0.03–0.05 |
| LLVM | `rdeps(deps(@llvm-project//clang:clang), @llvm-project//llvm:Analysis)` | 147 (C) | as `deps(clang)` (E) | as `deps(clang)` (E) | 0.03–0.05 |
| LLVM | `rdeps(@llvm-project//..., @llvm-project//llvm:Analysis)` | – | ≥ 82,000 (E) | ≥ 2,800 (E) | about 0.03 |
| LLVM | `deps(@llvm-project//llvm:Demangle)` (narrow) | 64 (C) | 600–1,140 (E) | 480–1,040 (E) | 0.80–0.91 |
| LLVM | `deps(@llvm-project//clang:clang, 2)` (Q4 shape) | 9,375 (C) | 1,560–2,090 (E) | 600–1,210 (E) | 0.39–0.58 |

The ranges come from two terms that do not change between before and after: the keys outside the query itself (`Package`, `SourceTree`, `.bzl` files, repository and module keys), and the rule definitions that a table adds (§3). The difference between before and after is better known than either total: 2 keys per target followed, minus 1 per package, minus 0–200 rule definitions (E).

Findings:

1. **Large C++ graphs gain more than bb-storage.** bb-storage followed 5.3 targets per package (C: 5,055 / 948). Envoy follows 20 per package and LLVM 384 (C). `deps()` of the top-level target goes from about 60k keys to 7–9k on Envoy, and from about 27k to under 1.3k on LLVM (E).
2. **No query here gets worse, but the Q4 effect exists.** A table pays off when the query follows at least about one target per package (break-even: targets followed / packages > (1 + rule definitions added per package) / 2). bb-storage's Q4 followed 15 targets in 11 packages (C), so it lost. Envoy's Q4-shaped query follows 64 targets in 6 packages, 58 of them `config_setting`s in `//bazel` (C). LLVM's narrow query follows 54 of its 64 targets in one package (C).
3. **The cost of LLVM tables is in work, not keys.** `@llvm-project//llvm` has about 9,000 targets (E), and `deps(@llvm-project//llvm:Demangle)` follows 54 of them (C). On a warm tree the table is one cache hit. When it is computed, cold or after any edit to `llvm/BUILD.bazel`, it computes the dependencies of all about 9,000 targets: 140 times the work of the targets the query needs (E). The keys predicted above do not show this.

## 2. Method

### 2.1 The unconfigured graph

`refgraphs/query_tables.py sky` reads the parsed analysis dumps `envoy/s00_4d4bc6155.sky.pkl.gz` and `llvm/s00_c23b95fa7.sky.pkl.gz`:

- **Labels:** every `CONFIGURED_TARGET` reachable from the top-level target through `CONFIGURED_TARGET` and `ASPECT` edges, collapsed by label. Configurations are ignored; a label analysed in three configurations counts once.
- **Toolchains:** an unconfigured query does not follow toolchain resolution. Edges into toolchain implementations are dropped: these are the targets that the `toolchain()` targets, which `REGISTERED_TOOLCHAINS` depends on, point to. This removes 34 labels on Envoy and 19 on LLVM (C). Both variants are in the output files.
- **Packages:** the package of each label. Every reached package has a `PACKAGE` node in the dump (C).
- **Depth:** a breadth-first search over the collapsed graph, as `queryDeps()` does. For `deps(x, 2)`, only targets at depth 0 and 1 have their dependencies followed, so only they cost `Target` + `TargetDirectDependencies` keys (old code) or a table for their package (new code).
- **rdeps:** with universe U, both the old and the new code follow every target of `deps(U)`; the reverse walk adds no keys. Measured on bb-storage: `rdeps(U, …)` cost 22,483 keys against 22,544 for `deps(U)` (C: `docs/query-measurements.md`). The dumps only contain the closure of the top-level target, so U = `deps(top)` is computed and U = `//...` is estimated (§3.3).

What the configured graph cannot show: the branches of `select()` that the configuration did not take. A query follows all of them.

### 2.2 Key accounting

Per type, from the commit and the bb-storage measurement:

| | before | after |
|---|---|---|
| per target followed | `Target` + `TargetDirectDependencies` (2) | – |
| per package of a target followed | `Package` | `Package` + `PackageDependencies` |
| rule definitions (`CompiledBzlFileGlobal`, one per rule identifier) | those of the targets followed | those of **all** targets in those packages |
| `Package` of symbolic macro instances | those holding a target followed | all of them in those packages |
| everything else: `SourceTree`, `CompiledBzlFile`, repositories, modules, `QueryExpansion` | rest | rest (unchanged) |

so

- before = 2 F + rest
- after = P + rest + ΔR

with F the targets followed, P their packages, and ΔR the rule definitions and macro-instance packages that only the table needs. `PackageDependencies` requests the `Package` values of the package and its macro instances, then `CompiledBzlFileGlobal` for every rule target in it (C: `pkg/model/analysis/package_dependencies.go` at `4e5d682b`). The rule definitions are global keys, one per rule identifier, so ΔR is bounded by the number of rule kinds in use, not by the number of targets.

### 2.3 The two terms that are estimated

**rest.** Two estimates, given as the ends of each range in §1:

- *Components* (E, from the dump): `Package` = P; `SourceTree` = the path components of each package's `BUILD` file and of every `.bzl` file it loads, transitively. A glob adds nothing, because in Bonanza a glob reads the package directory's `SourceTree`, which covers everything below it. `CompiledBzlFile` = the `.bzl` files those packages load, transitively. Repository and module keys = 3 per repository reached (E).
- *Calibrated on bb-storage* (E): rest = 980 + 4.76 P, a line through bb-storage's two measured points, rest = 15,601 − 2 × 5,055 = 5,491 at P = 948 and rest = 1,062 − 2 × 15 = 1,032 at P = 11 (§4). The constant is module resolution and the other per-query keys; it will be larger for Envoy, which has 406 repositories (C: `envoy/stats/s00.sky.json`).

The components estimate is lower than the calibrated line everywhere: 4.4 keys per package against 5.5 for Envoy (C/E). The gap is mostly the constant.

**ΔR.** Not visible in a Skyframe dump: the rule kind of a target is in the `PACKAGE` value, which the dump does not print, and `aquery` only names the rule kinds of targets with actions (43 for Envoy, 12 for LLVM; C: `envoy/aq_s00_4d4bc6155.json.gz`, `llvm/aq_s00_c23b95fa7.json.gz`). From bb-storage (§4), ΔR is 0.096 per package over a whole closure, and 3.3 per package for the 11 packages near the root that Q4 reads (C from the measured totals, E as rates). The ranges in §1 use 0.096 P as the lower end and min(3.3 P, 200) as the upper end. 200 is about the number of rule identifiers a whole bb-storage build uses (178 `CompiledBzlFileGlobal` keys, C: `graphs/bbs2/edit2.full.txt.gz` on `claude/refgraph-tools`). Symbolic macros were not checked: the dumps have no `PACKAGE_PIECE` nodes, so no package was expanded lazily, but eagerly expanded symbolic macros leave no trace (E: assumed few).

### 2.4 Package size

"Targets per package" counts every target of the package, as the table must: rules, declared outputs and input files. Three sources, in order:

- labels of the package seen anywhere in the dump (C, a lower bound);
- for Envoy's main repository and for `@llvm-project` (whose `BUILD` files are the overlay in `utils/bazel/llvm-project-overlay`): plus the names declared in the `BUILD` file that the dump does not contain, plus the files that the package's glob patterns match in the source tree at the same commit, excluding subpackages (E: names declared by macros that create several targets count once, and glob excludes are ignored);
- other repositories: the dump only (lower bound).

`size_method` in the output files says which one each package got: Envoy, 535 `build-text` and 810 `seen`; LLVM, 16 and 18 (C).

## 3. Results per project

Files (C): `query_tables/envoy.json`, `query_tables/llvm.json`, `query_tables/bb-storage.json`.

### 3.1 Envoy

| query | results | followed F | packages P | reached per package, median / p90 / max | targets per package, median / p90 / max | F / Σ package targets | rest, components / calibrated | saved, 2F − P |
|---|---|---|---|---|---|---|---|---|
| `deps(//source/exe:envoy-static)` | 27,099 | 27,099 | 1,345 | 7 / 36 / 1,766 | 8 / 36 / 1,766 | ≤ 0.99 | 5,853 / 7,380 | 52,853 |
| `deps(…envoy-static, 2)` | 104 | 64 | 6 | 1 / 58 / 58 | 14 / 213 / 213 | 0.24 | 269 / 1,008 | 122 |
| `deps(//source/common/common:hash_lib)` | 528 | 528 | 31 | 6 / 44 / 104 | 9 / 88 / 213 | 0.58 | 415 / 1,127 | 1,025 |
| `rdeps(deps(envoy-static), //source/common/buffer:buffer_lib)` | 2,051 | 27,099 | 1,345 | as `deps` | as `deps` | | | 52,853 |

Reached, followed and package counts are C; package sizes are C for the dump's labels plus E for the rest (§2.4); rest is E.

- **Targets per package.** Of the 1,345 packages, 810 belong to external repositories whose `BUILD` files were not read, so their sizes are lower bounds and the "≤ 0.99" share is an upper bound. The largest are single-package `BUILD` files of external libraries: `grpc+//src/core` (1,766), `quiche+//` (1,020), `msgpack-c+//` (733), `boringssl+//` (671), and Rust crates with one package each (C, reached labels).
- **Main repository.** The 535 reached `//source/...` and `//bazel` packages declare only about 300 targets that `envoy-static` does not reach (C/E: `build-text` against `seen`). The binary links almost all of `//source`. The tables of Envoy's own packages cost hardly more than the targets themselves.
- **The Q4 shape.** `envoy-static`'s direct dependencies are 58 `config_setting`s in `//bazel` (213 targets) and its main library. One table replaces 58 × 2 keys (C).
- **Libraries.** `buffer_lib` is mid-level: 1,452 targets in its own closure and 2,051 reverse dependencies within `envoy-static` (C). `hash_lib` is small: 528 targets in its closure, 104 of them in `abseil-cpp+//absl/strings` (C).

### 3.2 LLVM

| query | results | followed F | packages P | reached per package, median / p90 / max | targets per package, median / p90 / max | F / Σ package targets | rest, components / calibrated | saved, 2F − P |
|---|---|---|---|---|---|---|---|---|
| `deps(@llvm-project//clang:clang)` | 13,041 | 13,041 | 34 | 9 / 538 / 7,544 | 18 / 543 / 9,027 | 0.78 | 647 / 1,141 | 26,048 |
| `deps(…clang:clang, 2)` | 9,375 | 491 | 26 | 4 / 26 / 244 | 52 / 1,188 / 9,027 | 0.03 | 576 / 1,103 | 956 |
| `deps(@llvm-project//llvm:Demangle)` | 64 | 64 | 7 | 2 / 54 / 54 | 3 / 9,027 / 9,027 | 0.007 | 474 / 1,013 | 121 |
| `rdeps(deps(clang), @llvm-project//llvm:Analysis)` | 147 | 13,041 | 34 | as `deps` | as `deps` | | | 26,048 |

- **Few, very large packages.** `clang:clang` reaches 13,041 labels in 34 packages (C). `@llvm-project//llvm` holds 7,544 of them and has about 9,000 targets in all; `@llvm-project//clang` holds 3,631 of about 4,100 (C reached, E size). Most of these targets are headers and sources matched by globs. The remaining packages are `libc` support code and the compression libraries.
- **Keys.** With 384 targets followed per package (C), the table removes 95–97% of the query's keys (E). What remains is `Package`, `.bzl` files and module resolution.
- **The narrow query is where the work moves.** `deps(llvm:Demangle)` needs one row of the `//llvm` table for 54 targets, and the table holds about 9,000 (F / Σ = 0.007, E). Keys still fall, from 602–1,141 to 482–1,043 (E). A computed table does about 140 times the dependency work of the old per-target keys (E), though the old code also loaded the whole `//llvm` `Package` (a 9,000-target value) for those 54 targets.

### 3.3 `rdeps(//..., lib)`

The dumps hold only the closure of the analysed target, so the `//...` universes are estimated from the source trees (E):

- **Envoy `//...`:** 1,277 packages after `.bazelignore` (which excludes `api`, `mobile`, `docs` and others; C: git tree at `4d4bc61`). `envoy-static` reaches 535 of them (C). The other 742 declare 3,629 names; at the 3.0 labels per declared name of the reached packages, that is about 11,000 more targets (E). With the external closure of `envoy-static` as a lower bound for that of the tests, F ≥ 38,000 and P ≥ 2,090. Before ≥ 2 × 38,000 + 10,900 (rest) + about 1,300 `QueryExpansion` keys (one per package for `//...`) ≈ 88,000. After ≥ 2,090 + 10,900 + 1,300 + ΔR ≈ 14,500 (E). Test-only external repositories (googletest, fuzzing, benchmark) are not included, so both numbers are low.
- **LLVM `@llvm-project//...`:** 220 overlay packages, 16 reached by `clang:clang` (C). The other 204 (MLIR, flang, libc, lld, lldb and more) declare 4,030 names; at 6.7 labels per name (glob-heavy), that is about 27,000 more targets (E). F ≥ 40,000, P ≥ 238. Before ≈ 82,000, after ≈ 2,800 (E). Whether `@llvm-project//...` loads at all in Bonanza was not checked; on bb-storage `//...` did not (`docs/query-measurements.md`, "Failures").

## 4. Calibration on bb-storage

The bb-storage Skyframe dumps of the gate were not committed. The calibration uses the Bonanza recording of the bb-storage build instead (`graphs/bbs2/edit2.full.txt.gz` on `claude/refgraph-tools`, 201,214 keys). Its keys are hashed, but their types and edges are kept. `query_tables.py rec` follows `ConfiguredTarget → TargetProviders → ConfiguredTarget` from the build's `TargetCompletion`, maps each `ConfiguredTarget` to its `Target` through `TargetIncomingEdgeTransition`, and each `Target` to its `Package`. This is the same collapse as §2.1, on Bonanza's own configured graph of the same top-level target.

| | collapsed build graph (C: `query_tables/bb-storage.json`) | measured `deps(//cmd/bb_storage)` (C: `docs/query-measurements.md`) |
|---|---|---|
| results at depth ≤ 2 | 104 | 103 (Q4) |
| targets followed at depth 0–1, their packages | 15, 11 | not measured |
| targets, whole closure (toolchain edges dropped) | 10,757 | 5,055 |
| … without its largest package (5,962 targets) | 4,795 | 5,055 |
| packages | 851 | 948 |
| reached targets per package, median / p90 / max | 3 / 11 / 5,962 | – |

- **Label and package counts.** The largest package of the build graph has 5,962 targets that the query does not reach. It is evidently the Go SDK's file group, which the build reaches through the Go toolchain and the query does not (E). Without it, the collapsed graph has 5% fewer targets and 10% fewer packages than the query. That is the size of the `select()` branches the configuration skips: run after the build, the query loaded 237 targets and 102 packages that the build never needed (C: `docs/query-measurements.md`). Expect the Envoy and LLVM counts above to be low by a similar margin (E). Envoy and LLVM showed no package of that kind: dropping toolchain edges removes 34 and 19 labels (C).
- **The formula.** after = before − 2F + P + ΔR. For `deps(//cmd/bb_storage)`: 15,601 − 2 × 5,055 + 948 = 6,439, against 6,530 measured, so ΔR = 91 (0.096 per package). For Q4: 1,062 − 2 × 15 + 11 = 1,043, against 1,079 measured, so ΔR = 36 (3.3 per package). The rule definitions that the recording can attribute account for at least 8 of those 36: 20 distinct rule identifiers among the build-graph targets of the 11 packages, 12 among the 15 targets followed (C). The rest belongs to targets the build never touched (E). For Q4, 2 × 15 = 30 keys removed against 11 tables plus 36 rule definitions added: that is the measured +17.
- **What is not calibrated:** the components estimate of rest (no bb-storage dump), and the size of the package-to-rule-kind spread on C++ graphs.

## 5. Caveats

1. **Configured graphs miss `select()` branches** (§4: about 5% of targets and 10% of packages on bb-storage). Envoy selects heavily on platform (58 `config_setting`s on the binary alone), so its unconfigured closure is probably larger by more than that. This adds keys before and after in the same proportion (E).
2. **Implicit dependencies.** A configured target's dependencies include those of every attribute, implicit ones included, as `deps()` with `--implicit_deps` (the default) does. The bb-storage measurement of Q1 and Q4 ran with implicit dependencies (C).
3. **Package sizes outside the main repositories are lower bounds**, and macros that declare several targets under one name are counted once (§2.4).
4. **Rest and ΔR are not observed in these graphs.** They are taken from bb-storage, whose module graph is smaller than Envoy's.
5. **Keys are not work.** On a warm tree a table is one cache hit whatever its size. When it is computed, cold or after an edit to the package, it covers every target of the package. On LLVM a `BUILD` edit in `llvm/` recomputes a 9,000-row table for any query that touches `//llvm` (E); the old code recomputed the `Package` and one `TargetDirectDependencies` per reached target. The size and B-tree depth of such a table were not estimated.
6. **No real `bazel query`.** The optional check (a `bazel query 'deps(…)' --output=package` on the same commits to check label and package counts) was not run: running Bazel on the fetched checkouts was refused by this environment's permission policy. The bb-storage comparison in §4 is the only check against a real query.

## 6. How to rerun

```
# sparse checkouts at the analysed commits, for BUILD text and file listings
git init envoy && cd envoy && git remote add o https://github.com/envoyproxy/envoy && git config core.sparseCheckout true
printf '/**/BUILD\n/BUILD\n/**/BUILD.bazel\n' > .git/info/sparse-checkout
git fetch --depth 1 --filter=blob:none o 4d4bc61555c7107d1252632551f31890b5a40c6b && git checkout FETCH_HEAD && git ls-tree -r --name-only HEAD > ../envoy.ls; cd ..
# the same for llvm/llvm-project at c23b95fa7226d90844968c9fcfe71a14a947385d with sparse-checkout /utils/bazel/ (-> llvm.ls)

IGN=$(git -C envoy show HEAD:.bazelignore | grep -v '^#' | grep . | sed 's/^/--ignore=/')
python3 refgraphs/query_tables.py sky envoy refgraphs/results/envoy/s00_4d4bc6155.sky.pkl.gz //source/exe:envoy-static \
   --narrow //source/common/common:hash_lib --lib //source/common/buffer:buffer_lib \
   --src ",envoy.ls,envoy" --universe-repo "" $IGN --json refgraphs/results/query_tables/envoy.json
L=@@+llvm_configure+llvm-project
python3 refgraphs/query_tables.py sky llvm refgraphs/results/llvm/s00_c23b95fa7.sky.pkl.gz $L//clang:clang \
   --narrow $L//llvm:Demangle --lib $L//llvm:Analysis \
   --src "+llvm_configure+llvm-project,llvm.ls,llvm,utils/bazel/llvm-project-overlay" \
   --universe-repo +llvm_configure+llvm-project --json refgraphs/results/query_tables/llvm.json
git show origin/claude/refgraph-tools:graphs/bbs2/edit2.full.txt.gz > edit2.full.txt.gz
python3 refgraphs/query_tables.py rec bb-storage edit2.full.txt.gz --json refgraphs/results/query_tables/bb-storage.json
python3 refgraphs/query_tables.py sky envoy refgraphs/results/envoy/s00_4d4bc6155.sky.pkl.gz //source/exe:envoy-static --candidates //source/common/   # library candidates
```

The ranges of §1 follow from the JSON files with the formulas of §2.2 and §2.3 (rest: `rest_sum` and 980 + 4.76 P; ΔR: 0.096 P to min(3.3 P, 200)).
