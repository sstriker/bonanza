# Reference graphs: the gate (plan steps 1, 2b, 3 and the Bazel digest patch)

2026-12-11. Follows `reference-graphs.md` §8. Scripts and outputs are in `/home/user/bench92/refgraphs/` (`out/` for results). Every claim is marked **C** (measured here, file named) or **E** (estimated or inferred).

## 1. Verdict

**Translated graphs may feed the F6 model with named corrections, for source-file edits and no-op builds only. For `BUILD` and `.bzl` edits, and for anything that depends on value sizes, they give shape statistics only.**

The numbers that decide it, bb-storage `//cmd/bb_storage` at commit `09ca244`, model stage 5 (`sim_final.py`, Q2c) unless noted:

| model result (resolves) | recorded by Bonanza | translated from Bazel | ratio | |
|---|---|---|---|---|
| no-op / unread file changed | 968 | 732 | 0.76 | C |
| source edit (same edit, replayed through patched Bazel) | 9,859 | 8,948 | 0.91 | C |
| same, without correction 1 | 9,859 | 7,217 | 0.73 | C |
| stage 4, no-op / source edit | 29,046 / 38,027 | 28,120 / 36,414 | 0.97 / 0.96 | C |
| stage 2, no-op | 387,144 | 385,922 | 1.00 | C |
| stage 3, no-op | 33,142 | 31,058 | 0.94 | C |
| today (#92, m=64), no-op | 371,374 | 346,404 | 0.93 | C |
| `BUILD` edit, synthetic, first scenario | 68,174 | 34,112 | 0.50 | C, not like for like (§4.3) |
| #92 layout: nested entries | 193,905 | 616,258 (434k–914k over three size draws) | 2.2–4.7 | C |

Files: `out/model_recorded.txt` (identical to `readcost/f6/sim_final_out.txt`), `out/model_translated_edit2.txt`, `out/model_translated_precise_edit2.txt`, `out/model_translated_edit2_seed{1,2}.txt`.

Changed keys for the recorded edit (`pkg/util/error_logger.go`, second appended line), per type:

| | recorded | translated | |
|---|---|---|---|
| `SourceTree` | 4 | 4 | C |
| `TargetActionInputRoot` | 1 | 1 | C |
| `SuccessfulActionResult` | 1 | 1 | C |
| `ActionResult`, `RawActionResult` | 2, 2 | 1, 1 | C. The extra pair in the recording is a repository-rule action that Bonanza reran |
| `Override`, `ModuleWithLocalOverrideRootDirectory` | 1, 1 | 1, 1 | C |
| `TargetActionResult` | 0 | 0 | C. Needs the content digest; Skyframe's own version says "changed" (§5) |
| total | 12 | 10 | C: `out/stats_recorded_edit2.txt`, `out/stats_translated_edit2.txt` |

No tolerance was agreed beforehand. My reading: within 10% on the source edit and within 5% on stages 2 and 4 is good enough to rank designs; the no-op floor is off by a constant (correction 2) and the remaining rows are outside what the translation can carry.

### The corrections

1. **Root-tree reads (applied in the translator, on by default).** Bonanza's module extensions read workspace files through the whole root tree (`f6-design.md` §4.7). Bazel records the exact files: `go.mod`, `go.sum`, `pnpm-lock.yaml`, `package.json`, `pnpm-workspace.yaml`, for three extensions that own 190 repositories (C: Skyframe dump). The translator points those three `ModuleExtensionRepos` keys at the root `SourceTree`. Effect on the source edit: 7,217 → 8,948. It is a property of Bonanza's code, not of the project; if Bonanza narrows those reads, switch it off (`--precise-root-reads`).
2. **Bonanza's own source-tier keys (not applied; add as an offset).** The no-op floor is two resolves per cached source key. The recording has 484 such keys, the translation 366. The gap of 118: 43 `ModuleWithLocalOverrideRootDirectory` (Bonanza supplies 48 modules locally, Bazel 5), 61 repository roots (Bonanza fetched 285 extension repositories, Bazel's reachable set has 236), 8 `RegisteredRepoPlatformHostAccess`, 5 environment variables, 1 other (C: visited-type lists in the two model outputs). For another project the offset is unknown (E); expect the no-op floor from a translated graph to be low by 20–25%.
3. **Value sizes are sampled, so nothing that depends on #92's nesting order transfers.** Size, height and degree in each fingerprint are drawn from the recording's distribution for the key's type. Stage 4 and 5 results move by 3 resolves across three draws (8,945–8,948); nested entries move between 434k and 914k and the "today" source edit between 347k and 380k (C). Do not quote "today", nested entries or copy bytes from a translated graph.
4. **Changed sets are exact for file and execution nodes only.** See §5: for `PACKAGE`, `BZL_LOAD` and `CONFIGURED_TARGET` the patched Bazel can only say "recomputed". Source edits never reach those; `BUILD` and `.bzl` edits do.

## 2. What was run

| step | result | |
|---|---|---|
| Recording used by the model | `graphs/bbs2/edit1.full.txt`, `edit2.full.txt`, made by `scripts/record.sh` on `/home/user/bench92/src/bb-storage` at `09ca244` (upstream `42d3649` plus two local commits: demo exec platform, Bonanza module overrides) | C |
| `bazel build --nobuild` (9.3.3, own output base, warm repository cache) | 29 s; 86,518 nodes, 502,990 edges | C: `out/nobuild.log`, `out/count_nobuild.txt` |
| `dump --skyframe=deps` after analysis | 2 s; 95 MB of text, 8 MB gzipped | C: `out/deps_nobuild.txt.gz` |
| `aquery --output=jsonproto 'deps(//cmd/bb_storage)'` | 6 s; 1,351 actions, 12,670 artifacts, 3,632 depsets | C: `out/aquery_deps.json.gz` |
| Full build | 111 s; 1,235 actions of which 974 sandboxed. Bonanza recorded 973 `TargetAction` keys | C: `out/full.log` |
| Dump after the build | 119,231 nodes, 570,308 edges; adds 1,235 `ACTION_EXECUTION`, 9,701 `ARTIFACT`, 2,449 `ARTIFACT_NESTED_SET`, 9,739 `FILE` | C: `out/count_full.txt`, `out/deps_full.txt.gz` |
| BEP per build | kept as `out/bep_*.json`, reduced to the metrics events (the full stream carries the client environment) | C |
| Edit replay, stock Bazel | cold, edit1, edit2, no-op in one server. Per edit: 41 `ACTION_EXECUTION` and 115 `ARTIFACT_NESTED_SET` dirtied, 2 actions built, 36 cleaned, 1 sandboxed process | C: `out/bep_stock_edit2.json` |
| Edit replay, patched Bazel with digests | same sequence, dump after each build | C: `out/psha_*.sky.pkl.gz` |
| Output bases | 2.5 GB each for stock and patched; both expunged and removed afterwards | C |

One download was refused: `github.com/google/cel-spec/archive/refs/tags/v0.25.1.tar.gz` (403, repository not attached to the session). The archive was rebuilt from a git clone of the tag and matches the BCR hash; it is in `refgraphs/distdir/` and passed as a second `--distdir` (C).

## 3. Step 1: statistics over the recordings

`graphstats.py` prints per-type counts, in- and out-degree distributions, depth, one-parent share, value sizes, edge counts per type pair, and, given a previous recording, the changed set and P(parent changed | child changed) per edge type. Outputs: `out/stats_recorded_{cold,edit1,edit2}.{txt,json}`.

- 201,214 keys, 810,245 edges, longest chain 252, one-parent share 0.778, mean out-degree 4.03, 92.9 MB of values, 141 keys with the lookup flag (C).
- **The change-probability table cannot be fitted on these recordings.** Each recorded edit changes 12 keys. Only six edge types have a changed child and a changed parent at all (`SourceTree`→`SourceTree` 3 of 48, the action-result chain, the build specification). There is no observation for any edge above an action or above a package (C: `out/stats_recorded_edit{1,2}.txt`). The proposal in `reference-graphs.md` §4.3 item 1 needs recordings of `BUILD` and `.bzl` edits first.

## 4. Step 3: the translator

`translate.py` reads a parsed Skyframe dump, the `aquery` output and the recording (for templates and size distributions only) and writes a graph in the recording's format, so `graphstats.py` and the unmodified model scripts read it (`run_model.py` substitutes the two input paths).

### 4.1 Recorded against translated

Whole graph (C: `out/compare_final.txt`):

| | recorded | translated | ratio |
|---|---|---|---|
| keys | 201,214 | 202,844 | 1.01 |
| edges | 810,245 | 787,034 | 0.97 |
| one-parent share | 0.778 | 0.762 | 0.98 |
| mean out-degree | 4.03 | 3.88 | 0.96 |
| out-degree p50 / p90 / p99 / max | 2 / 5 / 32 / 11,877 | 2 / 5 / 26 / 11,874 | |
| in-degree p50 / p90 / p99 / max | 1 / 4 / 11 / 95,728 | 1 / 4 / 10 / 99,590 | |
| longest chain | 252 | 206 | 0.82 |
| median depth of a `ConfiguredTarget` | 58 | 37 | 0.64 |
| keys with the lookup flag | 141 | 84 | 0.60 |

Per type, the 25 largest (class: T translated from a Skyframe node or an `aquery` action or artifact, S synthesised from a template, C constant; "–" not generated):

| type | class | keys rec | keys tra | ratio | out-edges ratio | in-edges ratio | one-parent rec / tra |
|---|---|---|---|---|---|---|---|
| `VisibleTarget` | S | 44,166 | 50,744 | 1.15 | 1.14 | 1.28 | 0.95 / 0.98 |
| `TargetProviders` | S | 37,759 | 37,767 | 1.00 | 1.00 | 1.14 | 0.96 / 0.97 |
| `TargetIncomingEdgeTransition` | S | 37,603 | 37,767 | 1.00 | 0.86 | 1.00 | 1.00 / 1.00 |
| `Target` | S | 21,120 | 20,356 | 0.96 | 0.95 | 0.98 | 0.04 / 0.00 |
| `ConfiguredTarget` | T | 20,842 | 20,869 | 1.00 | 0.98 | 1.00 | 0.43 / 0.42 |
| `SourceTree` | T | 14,381 | 13,975 | 0.97 | 0.85 | 1.13 | 0.86 / 0.43 |
| `TargetProvider` | S | 4,415 | 3,656 | 0.83 | 0.83 | 0.54 | 0.99 / 1.00 |
| `FileRoot` | T | 2,719 | 2,832 | 1.04 | 1.06 | 1.22 | 0.46 / 0.40 |
| `TargetOutput` | T | 2,714 | 2,832 | 1.04 | 1.04 | 1.04 | 1.00 / 1.00 |
| `CanonicalRepoName` | S | 1,830 | 512 | 0.28 | 0.29 | 0.26 | 0.77 / 0.73 |
| `ActionResult`, `RawActionResult` | T, S | 1,348 | 1,210 | 0.90 | 0.90 | 0.90 | 1.00 / 1.00 |
| `CompiledBzlFile` | T | 1,084 | 1,173 | 1.08 | 0.77 | 0.23 | 0.36 / 0.53 |
| `SuccessfulActionResult` | T | 1,013 | 974 | 0.96 | 0.96 | 0.96 | 1.00 / 1.00 |
| `Package` | T | 986 | 1,011 | 1.03 | 0.71 | 0.94 | 0.04 / 0.04 |
| `TargetAction`, `TargetActionResult` | T | 973 | 974 | 1.00 | 1.00 | 1.00 | |
| `TargetActionInputRoot` | T | 973 | 974 | 1.00 | 1.03 | 1.00 | 1.00 / 1.00 |
| `TargetActionCommand` | T | 973 | 974 | 1.00 | 0.83 | 1.00 | 1.00 / 1.00 |
| `HttpFileContents` | T | 668 | 622 | 0.93 | 0.93 | 0.99 | 0.86 / 0.78 |
| `Select` | – | 665 | 0 | | | | |
| `FilesRoot` | T | 379 | 222 | 0.59 | 1.35 | 0.52 | 0.42 / 0.53 |
| `ModuleExtensionRepo` | T | 285 | 236 | 0.83 | 0.83 | 0.83 | 1.00 / 1.00 |
| `RepoDefaultAttrs` | T | 260 | 259 | 1.00 | 1.00 | 1.03 | 0.70 / 0.55 |
| `ConfiguredRule` | S | 182 | 16 | 0.09 | 0.05 | 0.98 | |
| `CompiledBzlFileGlobal` | S | 178 | 2 | 0.01 | 0.01 | 0.47 | |
| `Glob` / `FilesInPackage` | T | 134 / 102 | 102 / 102 | 0.76 / 1.00 | | | |

Of the translated keys, 151,341 (75%) are synthesised, 51,474 translated, 29 constant (C: `out/translated_edit2.report.json`). The plan estimated 62% synthesised.

### 4.2 What translates well, and the rules that made it so

All C unless marked; the rules are in `translate.py`.

- **`ConfiguredTarget`: 20,869 against 20,842.** Bazel has 39,159 `CONFIGURED_TARGET` nodes. 14,400 have no configuration (files); Bonanza has 14,399 non-rule keys. The rest shrinks from 24,759 to 6,469 (Bonanza: 6,443) by one rule: Bazel analyses every registered toolchain declaration once per configuration (18,270 edges from `REGISTERED_TOOLCHAINS`, five configurations); Bonanza analyses each once. Targets reachable only through toolchain registration are collapsed by label.
- **`TargetProviders` and `TargetIncomingEdgeTransition`: 37,767 against 37,759 and 37,603.** One key per (label, configuration of the dependency), and for files per (label, configuration of the parent).
- **Actions: 974 against 973.** Structure comes from `aquery` (inputs per artifact), restricted to the actions that have an `ACTION_EXECUTION` node. Actions without a spawn (`FileWrite`, symlinks, runfiles trees: 261) become `TargetOutput` and `FileRoot` only, as in Bonanza. Input sets of up to 128 files are listed on the action (out-edges per input root: 29.2 recorded, 30.1 translated); larger ones stay `FilesRoot` keys.
- **`SourceTree`: 13,975 against 14,381**, built on demand for package directories, `.bzl` files and source inputs, each chained to its parent as in Bonanza. Narrowing keys ("local" in the model): 13,694 against 14,039.
- **`Package` 1,011 / 986, `CompiledBzlFile` 1,173 / 1,084, `HttpFileContents` 622 / 668, `ModuleExtensionRepos` 34 / 34, `ResolvedToolchains` 25 / 20, `CompatibleToolchainsForType` 23 / 23.**
- **Analysis-only extraction gives the same graph.** From the `--nobuild` dump plus `aquery`, without executing anything: 202,837 keys, 973 `TargetAction` (C: `out/stats_translated_analysisonly.txt`; needs `--top=<label>`). What is missing is change information.

### 4.3 What is synthesised or missing, and how wrong it is

| item | error | consequence |
|---|---|---|
| `VisibleTarget` | +15% keys, +28% in-edges | Bazel resolves implicit dependencies per target; Bonanza resolves a rule's defaults once in `ConfiguredRule` (4.3 `VisibleTarget` edges each) |
| `ConfiguredRule`, `CompiledBzlFileGlobal`, `ConfiguredRuleUsage` | 16, 2, 0 keys against 182, 178, 149 | The dump does not name the rule class of a target, only the `.bzl` file it came from. In-edges are right (6,489 / 6,592), fan-out is not |
| **`ExecTransition`, `UserDefinedTransition`, `RuleUsageIncomingEdgeTransition`, `Select`** | not generated: 693 keys, 8,940 edges | In Bonanza a transition key reads hundreds of `Target` keys (`ExecTransition`: 6 keys, 3,029 edges). In Bazel the configuration machinery reads 1–3 packages (C: `STARLARK_BUILD_SETTINGS_DETAILS`, `BUILD_OPTIONS_SCOPE`, `PLATFORM` nodes). **This removes the upper tail of "configured targets above a package"**: p50 42 / 45, max 6,998 / 6,856, but p90 1,164 / 201 and mean 261 / 131 (C: `out/fanup.txt`). For `.bzl` files the mean is 3,225 / 2,155. `BUILD`-edit results are therefore low by about a factor of two (E for the factor; the model's synthetic scenarios pick different packages in the two graphs because recorded keys are hashes, so 68,174 against 34,112 is indicative only) |
| `CanonicalRepoName` | 28% of the keys | Bonanza resolves every apparent repository name used in a file; the translator only sees repositories that a `load` crosses into |
| `CompiledBzlFile` in-edges | 23% | Bonanza's configured targets and action commands each depend on 1.7 `.bzl` files; Bazel's on at most the rule's own |
| Depth | chain 206 / 252, median `ConfiguredTarget` depth 37 / 58 | Bonanza's module and repository region is about 20 levels deeper than the translated one. Not looked into further |
| `SourceTree` one-parent share | 0.43 against 0.86 | Go SDK sources (5,950 files) are inputs of five large sets in Bazel; how Bonanza shares them is not visible in a recording of hashed keys (E) |
| Module and repository region | counts within 10–35%, edges and depth poor | As the plan predicted. Enough for the source-edit descent after correction 1 (`HttpFileContents` visited 533 / 530, `ModuleExtensionRepo` 145 / 193, `ModuleDotBazelContents` 94 / 96) |
| 12 more small types | 1,199 recorded keys not generated in total (0.6%) | `QueryExpansion`, `PackageTargets`, `ModuleOverrideDefinition`, `FinalBuildListModuleDefinition`, `RepoPlatformHostPath`, aspects |

## 5. The Bazel patch

| | |
|---|---|
| Diff | `/home/user/bench92/refgraphs/bazel-patch/skyframe-dump-value-digest.diff`, 64 lines, one file (`AbstractInMemoryMemoizingEvaluator.java`). Local only; nothing was pushed or committed |
| Binary | `/home/user/bench92/refgraphs/bazel-patch/bazel-9.3.3-valuedigest` (43 MB, needs the local JDK 21). It reports `9.3.2- (@non-git)` because the 9.3.3 distribution archive's `MODULE.bazel` says 9.3.2 |
| Build | **Built here, 891 s on 4 cores**, with `/root/.local/bin/bazel` driving `compile.sh` from `bazel-9.3.3-dist.zip` (release asset on github.com, sha256 checked). The archive carries its own repository cache and Maven jars; `--java_runtime_version=local_jdk` avoids the JDK downloads, so `cdn.azul.com` (blocked, C) was not needed. Rebuild after a change: 26 s |
| Output | `dump --skyframe=deps` prints one extra line per node: `changed=` (version at which Skyframe last saw the value change), `hash=` (`hashCode`), `eq=` (whether the value class overrides `equals`), `class=`, and with `--host_jvm_args=-Dskyframe.dump.sha=true` also `sha=`: SHA-256 over `debugPrint` with timestamps, inode numbers and identity hashes removed. 158 MB hashed for 119,153 nodes, no measurable time |

What it showed (C: `out/psha_*.sky.pkl.gz`):

- **Skyframe's version alone is not enough.** After the edit the compile action of `//pkg/util` has a new version, and so do 113 `ARTIFACT_NESTED_SET` nodes. The action's value differs only in `ctime`, `mtime` and inode of its outputs; the output digests are identical. With the normalised digest the action is unchanged, as in the Bonanza recording, where `TargetActionResult` did not change either. The translator uses the digest alone for action nodes and digest plus version elsewhere.
- **The digest is not a content digest for loading and analysis values.** `BZL_LOAD`: 1 distinct digest over 1,576 nodes. `GLOBS`: 2 over 104. `PACKAGE`: 731 over 1,087 (median print length 36 bytes). `CONFIGURED_TARGET` prints its key. These classes have no `equals` either (45,465 of 119,153 nodes), so Skyframe counts every recomputation as a change. For a `BUILD` or `.bzl` edit the patched dump gives "recomputed", an upper bound on "changed". A real digest there needs Bazel's serialisation (the codecs behind remote analysis caching); not attempted.
- Good digests: `ACTION_EXECUTION` (1,235 distinct), `FILE`, `FILE_STATE`, `REPOSITORY_DIRECTORY`, `MODULE_FILE`, `SINGLE_EXTENSION_EVAL`, `TOOLCHAIN_RESOLUTION`.

How the translated changed set comes about, so that the match in §1 is not over-read: the four `SourceTree` keys follow from Bonanza's rule that a directory's value covers everything below it (Bazel's `FILE` node for a directory does not change); `TargetActionInputRoot` and the action-result chain take a Merkle digest over their inputs by construction; "the compile output did not change" is measured.

## 6. How to rerun

```
cd /home/user/bench92/refgraphs
G=/home/user/bench92/graphs/bbs2
python3 graphstats.py $G/edit2.full.txt $G/edit1.full.txt --json out/stats_recorded_edit2.json      # step 1

./nobuild.sh nobuild; ./fullbuild.sh full                         # stock 9.3.3, output base ./ob, both distdirs
./run_bazel.sh dump --skyframe=deps | python3 parse_dump.py out/full.sky.pkl.gz
./run_bazel.sh aquery --distdir=... --output=jsonproto 'deps(//cmd/bb_storage)' | gzip > out/aquery_deps.json.gz

export BAZEL=$PWD/bazel-patch/bazel-9.3.3-valuedigest OB=$PWD/ob_patched STARTUP=--host_jvm_args=-Dskyframe.dump.sha=true
./replay_edit.sh psha                                             # cold, edit1, edit2, noop; dump after each
./run_bazel.sh aquery ... | gzip > out/aquery_psha.json.gz        # same server; run it last, it drops execution nodes

for s in edit1 edit2; do python3 translate.py out/psha_$s.sky.pkl.gz out/aquery_psha.json.gz $G/edit2.full.txt out/translated_$s.full.txt --report out/translated_$s.report.json; done
python3 graphstats.py out/translated_edit2.full.txt out/translated_edit1.full.txt --json out/stats_translated_edit2.json
python3 compare.py out/stats_recorded_edit2.json out/stats_translated_edit2.json out/translated_edit2.report.json
python3 run_model.py out/translated_edit2.full.txt out/translated_edit1.full.txt model/translated_edit2
python3 fanup.py out/translated_edit2.full.txt Package
./run_bazel.sh clean --expunge                                    # once per output base when done
```

Translator options: `--precise-root-reads` (correction 1 off), `--seed=N` (another draw of sizes), `--top=<label>` (analysis-only dumps). Patched Bazel: unzip `bazel-9.3.3-dist.zip`, apply the diff, `cp derived/maven/BUILD.vendor derived/maven/BUILD`, then `BAZEL=/root/.local/bin/bazel EXTRA_BAZEL_ARGS="--distdir=... --tool_java_runtime_version=local_jdk --java_runtime_version=local_jdk" bash compile.sh`. The zip and the build logs are in `/tmp/claude-0/s/202318017199/scratchpad/bazel933/`; the unpacked tree and its output base were removed.

## 7. What this means for steps 4 and 5

1. **Use the translated graphs of projects 4–8 for two questions:** the no-op and unread-file floor (low by 20–25%, correction 2), and source-file edits replayed through the patched Bazel. Both were within 10% here on stages 2, 4 and 5. (C for bb-storage; E for other languages.)
2. **Do not use them for `BUILD`, `.bzl` or dependency-bump commits yet.** Those are the commits `reference-graphs.md` §7 calls most important. Two things are missing: the transition and `select` keys that put most configured targets above a few packages (§4.3), and a content digest for packages, `.bzl` files and configured targets (§5). Until then those commits give Bazel's own per-function counts (BEP, the `changed=` versions) and shape statistics.
3. **Check the translator on the second native graph before trusting it beyond Go.** Step 4a records the Bonanza self-build; Bazel builds the same target (`pr92-vs-pr47.md`). It has C++ (`protoc`) and JS. One run of §6 there says whether the two collapse rules and correction 1 hold for a second project. About 15 minutes of machine time (E).
4. **Replays need a full build.** Analysis-only dumps give the same structure (§4.2) but no action digests, so "did this action's output change" is unknown. For Envoy and LLVM that leaves the no-op floor and, for a source edit, a bound: the file, its directories and the input roots of the actions that read it certainly change; whether anything above does is not known (E).
5. **The patched binary is 9.3.3.** Projects pinning 9.3.0 or 9.3.2 (Selenium, the LLVM overlay) should run on it unchanged (E). One patched output base per project; bb-storage needed 2.5 GB.
6. **C++ header edits.** `aquery` lists declared inputs, not discovered ones. Bonanza has no input discovery either, so the declared set is probably the right one, but it has not been compared (E).
7. **The generator (step 7) can calibrate structure from `graphstats.py` output now.** It cannot calibrate change propagation: the recordings hold only source edits (§3). Recording `BUILD` and `.bzl` commits natively on projects 1 and 2 (step 6) is the only source for that, and it would also give the like-for-like check that §4.3 lacks.
8. **Disk and time, measured on bb-storage:** analysis 29 s, full build 111 s, dump 2 s and 8–10 MB compressed, translation 12 s, model 30–90 s per graph pair. The text dump is 95 MB for 86k nodes, so Envoy will be well under the "several GB" the plan feared (E).

## 8. Open points

- No tolerance was set for the gate; the verdict above is my reading of the numbers.
- The match on `ConfiguredTarget`, `TargetProviders` and the action types rests on two collapse rules found by fitting counts on one project. They follow from how Bonanza keys these types (`analysis.pr`), but one project cannot show they generalise.
- Recorded keys are hashes, so nothing was compared key by key: counts, distributions, model outputs and changed sets per type only.
- `refgraphs/` is not a git repository; nothing was committed. The bb-storage clone under it is at `09ca244` with a clean tree.
