## 1. Recommendation

**One global set, G: F6's set plus three types, and one more stop set for the requested key.**

| tier | types | deep entry cut stops at | keys in bb-storage |
|---|---|---|---|
| source | cached source keys (as F6) | source | 483 |
| repo | `ModuleExtensionRepos`, `PackagesAtAndBelow`, `FilesInPackage` | source | 138 |
| loading | `Package`, `CompiledBzlFile` | source + repo | 2,070 |
| analysis | `ConfiguredTarget`, **`TargetProvider`**, **`ResolvedToolchains`** | source + repo + loading | 20,842 + 4,415 + 20 |
| execution | `TargetActionResult`, **`FilesRoot`** | all tiers | 973 + 379 |
| requested key | | source; **source + repo**; source + repo + loading; all tiers; plus the whole-build entry | 1 |

- **Never-nest set (global, shapes stored graphlets):** the types above. `TargetCompletion` and the fan-out hub types can be added to it for free (§3).
- **Deep-entry stop sets (keyed separately):** the third column. They can change later without a cold analysis (§6).
- **Fan-out units:** the same types plus `TargetCompletion`. No larger set is needed (§3).

**The numbers.**

| | number | |
|---|---|---|
| Lookups on the real edit mix, mean over the seven graphs, as a share of today's | today 100%, F6's set 6.8%, **G 4.9%**; with graphlets off 5.1% | C for the two Go graphs, E for the mix on the five translated graphs (`review/final_acyclic.json`) |
| `BUILD` and `.bzl` commits on the two Go graphs | F6 57k–79k lookups, **G 12k–18k** (−74% to −81%) | C (`final.json`) |
| F6's cut lists on C++ | LLVM: 64.6 entries per key, 15.6 times the graph's edges. In G, with `FilesRoot` in the set: 3.6 per key, 0.87 times | C (`final.json`), cut sizes sampled |
| Price of one global set | the best set for each graph alone is 0–15% cheaper than G on that graph (Selenium 9.8%) | C/E (`pergraph_*.log`), graphlets off |
| Duplicate work under fan-out with G as the unit set (bb-storage model, 4 / 64 / 256 slots) | 1.04 / 1.55 / 1.59 times. F6's set: 1.13 / 4.65 / 4.87. F6 + `Target` + seven hub types: 1.03 / 1.94 / 2.01 | E (`dup_g.out`, `fanout/dupsim_out.txt`) |

**Decisions needed from the maintainer.**

2. **`FilesRoot` as a frontier type.** It keeps cut lists bounded on C++ and costs 12–25% more lookups on source edits of the Bazel, ic, Selenium and LLVM graphs; Envoy −3% (§2.4). The alternative is to accept lists of 15 times the edge count on header-heavy builds.
3. **The storage budget itself.** We used: deep-entry tags at most 0.2 per key, cut-list entries at most twice the graph's edges, on every graph. G uses 0.13–0.19 tags per key and 0.9–1.8 times the edges.
5. **Whole-input entries for unit keys** (§3): written for every unit key, looked up only by a build that has fanned out.

## 2. Question 1: the set, scored on the real edit mix
