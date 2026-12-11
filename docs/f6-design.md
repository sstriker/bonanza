# F6: warm and incremental builds that cost what changed, not what exists

2026-12-11. Design only. Code reading and offline Python on recorded graphs; no Bazel, replay or cluster was run. Nothing pushed, nothing posted.

- Code references are to `/home/user/bench92/p92` (main 0ff31088 + #77 + #87 + #92 + harness). Upstream main is now f026edf7, which contains C1 ("Store renewed leases of tags") and what appears to be #92's first commit (be179855).
- Numbers are from `graphs/bbs2` (bb-storage `//cmd/bb_storage`, 201,214 keys, 810,245 edges; edit 2 against edit 1 for "what changed"). Model: `/home/user/bench92/readcost/f6/`.
- Each claim is marked **confirmed** (code or data), **plausible** (follows from what I read, not measured) or **speculative**.
- Background: `read-cost.md` (§1, Q4, Q5, §5–§7a) and `pr92-vs-pr47.md`.

## 1. Summary

The build specification is already split as finely as it needs to be, and the source tree's Merkle structure is already the unit of dependency. What costs 186k lookups is not the dependency structure but the order of validation: a key is looked up under the hash of its dependencies' values, so every dependency must be validated first, all the way down.

The proposal keeps that mechanism and adds a second kind of cache entry for a small set of key types:

- A **deep entry** is keyed by the values of a *cut* far below the key (for example "the source files this package reads"), not by its direct or hoisted dependencies. One hit validates everything between the key and the cut.
- Which keys get deep entries, and where their cuts stop, is declared per key type ("frontier types"). Nothing refers to a previous build. A deep entry is an ordinary tag, found by content or not found.
- The coarsest case is a deep entry for the requested key whose cut is the overridden keys themselves. That is F5 (the whole-build entry), and it falls out of the same mechanism.

Model results for bb-storage, resolves per build (today: about 371k for every row):

| build | today (#92) | recommended (stage 5) | recommended, source-tree keys still looked up (stage 4) |
|---|---|---|---|
| no-op, identical inputs | 371,374 | **2** | 2 |
| no-op, a file changed that the build does not read | 371,374 | **968** | 29,046 |
| one source file edited (recorded edit) | 371,531 | **9,859** | 38,027 |
| one `BUILD` file edited (synthetic, 1–12 configured targets change) | 371,559–371,794 | **68k–95k** | 96k–124k |

All four rows are **plausible** (offline model; the model reproduces today's count to 0.01%, see §9).

This is not Bazel's "cost of the diff". A one-file edit still pays about two lookups per package, per action and per configured target that owns an action: the floor is the size of the frontiers, not the size of the change. Section 2 says why a content-addressed design cannot do better from a cold builder, and section 7 how the builder tag cache (F3) removes that floor on a warm one.

## 2. What the code already does

1. **One overridden key.** The client uploads every module as a Merkle tree and passes a single `BuildSpecification` override that lists the module root references and the flags (`do_build.go:585-660`, `:791-830`, `:876-900`). **Confirmed.**
2. **The build specification is already split.** 70 keys read it, and each extracts one small thing: 48 `ModuleWithLocalOverrideRootDirectory` (one root reference per module), 8 `RegisteredRepoPlatformHostAccess`, and 14 single-field extractors (`module_with_local_override_root_directory.go`, `modules_with_local_overrides.go`). **Confirmed** (graph: the override's parents).
3. **The Merkle tree is already the unit of dependency.** `SourceTree` is keyed by path. A path inside a repo is computed by narrowing its parent's tree (`analysis.pr:2950-2985`, `source_tree.go:159`). Of 14,381 `SourceTree` keys, 14,039 do nothing else. A reader of `SourceTree("repo/pkg/a.go")` sees a value that changes only when that file changes. **Confirmed.**
4. **Change pruning works.** The recorded one-file edit changes 12 values: the override, one module root, 4 `SourceTree` keys (root, two directories, the file), 1 `TargetActionInputRoot`, 5 action results. 127 keys have a changed direct dependency; the real builder computed 136 functions. **Confirmed.**
5. **The cache already validates by cut.** A graphlet entry for key K is stored under the hash of the values of K's hoisted dependencies H(K); everything nested is covered by that hash (`cache.pr`, `recursive_computer.go:2164-2205`). H(K) is a cut through K's dependencies. **Confirmed.**
6. **Why it is O(graph).** To hash H(K) the builder needs the current values of H(K), so each of those keys is validated the same way. The closure of H from the root is 185,687 keys. #92's order (small values hoisted) places the cut one step below each key, so the closure is almost the whole graph. **Confirmed** (`nestsim.py`, `pr92-vs-pr47.md` §2.3).

So two of the three suggested directions (split the build specification; use the Merkle structure) are already in place and change nothing by themselves. What is missing is a cut that is *cheap to evaluate* and *far from the key*.

### The constraint that shapes everything

A content-addressed lookup needs the exact key. Without a previous build there is no "nearby" entry to start from, so the builder can only learn what changed by descending: try a coarse cut, and on a miss try finer cuts of the same key, then its dependencies. The cost of an edit is therefore

> keys whose cut contains a changed value, plus the keys in their cuts (the fringe), at the granularity of the finest cut tried.

Two consequences, both visible in the numbers below:
- A cut made only of inputs has **no early cutoff**. With cuts at the source files, 122,192 of 201,214 keys (61%) have a changed source key somewhere below them. Most of them get there through three `ModuleExtensionRepos` keys that read the root tree: with those and two similar readers treated as stopping points, 383 keys remain. **Confirmed** (model).
- Early cutoff needs intermediate cuts at keys whose values are stable (`Package`, `ConfiguredTarget`, `TargetActionResult`), and every such key that lies in a visited cut must itself be validated. That is the floor.

## 3. Alternatives

Resolves per build, bb-storage. "Local" means `SourceTree` narrowing is evaluated in the builder instead of looked up (§4.6). List entries are keys stored in dependency lists of cache entries; today's hoisted lists hold 1.86 M.

| | approach | no-op | source edit | `BUILD` edit | extra list entries | verdict |
|---|---|---|---|---|---|---|
| A | Whole-build entry: requested keys under the override values | 2 | 371k | 372k | 0 | take as stage 1; narrow |
| B | Split the build specification further, per-file digests | 371k | 371k | 372k | 0 | already done (§2); fix five imprecise readers (§4.7) |
| C | Deep entry for the requested key only, cut at source keys | 33k (about 1k with narrowing local) | 387k | 387k | 12k | take as stage 3; helps only when nothing read has changed |
| D | Deep entry for every key, cut at source keys ("deep traces keyed by input digests") | 968 | 363k | – | > 35 M | rejected: no early cutoff, lists explode |
| E | **Deep entries for frontier types, tiered cuts** | 968 | **9.9k** | 68k–95k | 0.82 M | **recommended** |
| F | E plus a fine deep entry for every key | 968 | 11.9k | not modelled | 6–7 M more | rejected for now: no gain on the recorded edit, 7× the lists |
| G | Merkle hash of each key's whole subgraph | – | – | – | – | rejected, see below |
| H | Reverse index from a value to the keys that read it | – | – | – | – | rejected, see below |

All rows **plausible** (model), except A and B which follow from the code.

- **D, why it fails.** Row D lets every key try a source-level deep entry first. The no-op is excellent, but on the edit 123k keys miss it and fall back to today's path (363k resolves, `sim_levels_out.txt` row B). The cut lists are also large: a key's source cut is every file below it. Even with packages added to the stop set the lists total 35 M entries (`sim_allkeys_out.txt`, P2a L1); stopping at source keys only is larger and was not computed.
- **F.** Giving every key a fine deep entry reaches 11.9k resolves, no better than E, and stores 6–7 M list entries for those entries alone (`sim_allkeys_out.txt`, P2b and P2c). It may be worth revisiting for `BUILD` edits, where E still walks 26k–39k non-frontier keys.
- **G, subgraph digests.** "A digest of exactly the inputs a key transitively depends on" cannot be computed without knowing the dependency set, and the set is only known from a cache entry or by evaluating. Stored as a list it is D. Stored as a Merkle DAG of the build graph it must be walked to be enumerated, and its hash changes whenever anything below changes, so every structural ancestor of an edit is rewritten. **Confirmed** by construction; this is the reason the cut lists in E are flat lists per entry.
- **H, reverse index.** "Which keys read this value" is a property of the builds that have run, grows with them, and is the only way to validate bottom-up. It is §6 option 3 in another form. Rejected under principle 1.
- **Diffing the source tree.** The Merkle tree makes a diff cheap, but a diff needs a second tree, and the only candidate is the previous build's. In E the same information arrives as a hit or miss on entries keyed by subtree values: an unchanged subtree is a hit on every key whose cut lies inside it.
- **One-parent nesting (F4).** Withdrawn already. Its intrinsic counterpart is in E: frontier types are never nested (§4.5).

## 4. Recommended design (E)

### 4.1 Terms

- **Frontier type.** A key type declared in `computer.json` as a place where validation may stop. Proposed set, with the tier each belongs to:

  | tier | types | keys in bb-storage |
  |---|---|---|
  | source | `SourceTree`, the 19 extractor types that read the build specification or the repo platform (the former `isLookup` set) | 14,523 |
  | repo | `ModuleExtensionRepos`, `PackagesAtAndBelow`, `FilesInPackage` | 138 |
  | loading | `Package`, `CompiledBzlFile` | 2,070 |
  | analysis | `ConfiguredTarget` | 20,842 |
  | execution | `TargetActionResult` | 973 |

- **Stop set.** A set of tiers. The **cut** of key K for a stop set is the set of nearest keys of those tiers below K: walk K's dependencies, stop at the first key of a listed tier on each path. Overridden keys belong to every stop set.
- **Deep entry.** A cache entry for K stored under the hash of the values of one of its cuts.

  | key | stop set of its deep entry | mean / max cut size |
  |---|---|---|
  | repo-tier keys, cached source keys (repo roots) | source | 3–66 / 164 |
  | `Package`, `CompiledBzlFile` | source + repo | 110, 53 / 383 |
  | `ConfiguredTarget` | source + repo + loading | 25.5 / 1,121 |
  | `TargetActionResult` | all tiers | 63 / 5,986 |
  | requested keys | three entries: source; source + repo + loading; all tiers | 12,088; 10,739; 24 |
  | requested keys | one more: the overridden keys only (whole-build entry) | 1 |
  | every other key | none; today's graphlet and value scopes | – |

  Sizes **confirmed** on the recorded graph (`sim_frontier_out.txt`, "Q2c sizes"). Total 816,045 list entries.

### 4.2 Lookup

For a key K that the build needs:

1. Resolve the initial entry (as today). It now also lists K's cut keys per stop set.
2. For each of K's stop sets, coarse to fine: evaluate the cut keys (recursively, memoised per build as today), hash their `DependenciesHashRecord` references, resolve the deep tag. On a hit, K is done: take the value and do not look at anything between K and the cut.
3. On a miss everywhere: today's graphlet scope, then value scope, then compute.

A no-op resolves the whole-build entry and stops. After a source edit the requested key misses its three coarse entries, hits nothing until the all-tiers cut (24 keys), and the descent follows action results down to the one that reads the edited file. Every `Package` (986), every `TargetActionResult` (973) and each action's own `ConfiguredTarget` (974) is checked once on the way, at two resolves each. That is where 9.9k comes from. **Plausible** (model, visited-type breakdown).

### 4.3 Write

When K was evaluated in this build by any route other than a hit on that same entry, store a deep entry for each of its stop sets under the current cut values. The entry is small: a reference to K's existing graphlet lookup result (a `DecodableReference`, because lookup results are encoded with parameters derived from their own tag key, `:812-817`), plus the coverage references of §4.4.

- Cold build: about 24,500 extra tags and small objects (one per frontier key, four for the requested key), on top of roughly 2.5 tag writes for each of 185k keys today. **Plausible.**
- Source edit: 437 new deep entries in the model, against 271 objects uploaded today. `BUILD` edit: 548–1,685. **Plausible.**
- Dependency sets that vary between evaluations are handled by the existing intersection and `missing_dependencies` chain (`uploadLookupResultChain`, `:2704`), one chain per stop set. **Plausible**; this is reuse of confirmed code for a new scope.

### 4.4 Leases: a deep hit must keep alive what it skips

Today every key is resolved in every build, and resolving is what renews leases. A deep hit skips the keys between K and its cut, so their lookup results, initial entries and values would stop being renewed. A later edit would then find them gone and recompute clean keys, including actions. This is the main new hazard, and it applies to the whole-build entry as well. **Confirmed** as a consequence of `leaserenewing/resolver.go:86-114` and the flat store rewriting renewed objects.

Proposal, with lease semantics unchanged:

- A deep entry object holds **outgoing references** to the lookup result and initial-entry objects of the keys the writer validated below K. The tag's lease then covers them, by the existing rule that `complete` means the root's lease covers everything below it.
- Stability rule: an entry for (K, stop set s) may reference entries of keys strictly between K and its cut, and K's own finer entries, whose stop sets are equal to or finer than s. It never references an entry of a key in or below its cut. Everything it references is then a function of the cut values, so the same tag key always describes the same state. **Plausible**; needs a written proof and a test.
- The requested key's coarsest entries additionally reference the entries of every frontier key visited while validating it (about 3,700 references, 150 KB, stored as a B-tree sorted by key so consecutive source states share chunks). **Plausible.**
- Cut keys are always resolved when their parent is checked, so they renew themselves.
- Tag records of skipped keys keep an old lease. When one is resolved again the frontend finds the root object alive, renews and stores the lease (the C1 path). **Plausible**: relies on the tags map not displacing those records first; it orders by value timestamp, then lease (`cmd/bonanza_storage_shard/main.go:124-132`), so untouched records are not at a disadvantage against touched ones of the same age.

Cost: the renewal walk for a hit on a coarse entry covers the whole graph once per renewal period, inside storage, instead of 371k resolves in every build. It is the same total renewal work as today. One build per period waits for it, because `ResolveTag` renews synchronously. **Plausible.**

### 4.5 Interaction with #92

- **Frontier keys must never be nested.** #92 nests a dependency whose value orders after its parent's and hoists that dependency's own dependencies instead. If a `ConfiguredTarget` is nested into a `TargetAction`, the graphlet's cut passes through the frontier and the descent continues below it. In the model this is the difference between 59,649 and 9,859 resolves for the source edit. **Confirmed** (model, `sim_final_out.txt`).
- The change is one condition in the gatherer (`hoistDependency`, `:1350`, and `computeSettledDependencies`, `:1211`): treat frontier types like overridden keys. It is intrinsic to the key type, so it fits principle 1.
- **It is worth having on its own.** With frontier types never nested, #92 at m=64 stores 10,871 nested entries instead of 193,905, the copy proxy falls from 293 MB to 7 MB, and hoisted lists shrink from 1.86 M to 0.81 M entries. Top-down lookups without deep entries rise from 185,687 to 193,572 (+4%). It includes the review's finding 1 (`Package` nested into every `Target`). **Plausible** (model; the replay harness can confirm).
- The count bound, the order and the settling rule stay as they are for all other keys.
- Graphlets are untouched as a format. A deep entry points at a graphlet lookup result; it does not replace it.
- Flip-flop (#92's `Alternating` test): deep entries are keyed by cut values, so returning to an earlier state hits the earlier entry. No change.

### 4.6 Evaluating narrowing locally

Narrowing a directory out of its parent's tree reads one directory object and is cheaper than two tag resolves. Proposal: do not look up or upload keys that only narrow. They stay keys, with values and fingerprints.

- Effect: 28,078 resolves less in every build (14,039 keys × 2). **Confirmed** count; the CPU cost of narrowing is **plausible** (not measured).
- A cold builder downloads the directory objects along the paths it narrows. They are shared across builds and held in the builder's object cache.
- `SourceTree` mixes narrowing with fetching a repo (`source_tree.go:1252`). Fetching must stay cached. This needs either two key types or a way for a function to declare itself not worth caching; a question for the maintainer (§10).

### 4.7 Data model and protocol

| where | change |
|---|---|
| `computer.json` | per type: tier, and the stop sets of its deep entries; a flag for "evaluate, do not cache" (§4.6) |
| `cache.pr`, `ActionTagKeyData` | hash of the frontier configuration, next to `maximum_hoisted_dependencies_count`: it shapes what is written |
| `cache.pr`, `LookupTagKeyData.SubsequentLookup` | new scope `DEEP` with a stop-set identifier |
| `cache.pr`, `LookupResult.Initial` | per stop set, the expected cut keys (spillable list, like the existing two) |
| `cache.pr`, `LookupResult` | new result `hit_deep`: reference to the graphlet lookup result, coverage references |
| `evaluation.pr`, `Result` | `outcomes_reference` can no longer promise an entry for every variable key (§4.8) |
| `evaluation.pr`, `Action` | none. Overrides stay as they are |
| storage protocol | none |
| analysis functions | optional precision fix: `ModuleExtensionRepos` (3 keys), root `FilesInPackage` and `PackagesAtAndBelow` read the whole root tree, which changes on every edit. The repo tier absorbs this; narrowing to the files they need would let the tier go |

`Action.overrides_reference` was considered as a hook (a client could pass earlier results as overrides). Rejected: overrides are not validated, so that would trade soundness for speed, and it makes the client carry state from its previous build.

### 4.8 Outcomes

`GetEvaluations` returns a B-tree with the graphlet of every key in the hoisted closure of the requested keys (`:767-792`), 185k entries rebuilt in every build. After a deep hit the builder has not seen the keys below it.

- Proposed: outcomes list the keys this build visited. A key obtained through a deep hit is marked as such. For an identical-input no-op the whole-build entry returns the stored `Result`, which is bit-identical to what a fresh evaluation would produce, including the full outcomes. **Plausible.**
- The client uses outcomes for the results link and for stack traces (`do_build.go:390`, `:1225-1249`); failing keys are always visited. **Confirmed** by reading; `bonanza_browser` was not read.
- Browsing below a deep hit: either request that key as its own evaluation (cheap, because it deep-hits), or follow the coverage references. **Speculative.** Unlike today, the graph of one build is then not one object.

### 4.9 Soundness

Claim: if the keys in a cut of K have the values recorded in an entry, a fresh evaluation of K yields the recorded value.

- Every path from K to an overridden key crosses the cut, because overridden keys are in every stop set and the cut takes the first frontier key on each path.
- A key above the cut requests dependencies one at a time; each is in the cut (same value) or above it (same value by induction on the acyclic evaluation). So it requests the same dependencies and returns the same value, on the determinism assumption the cache already makes.
- The recorded cut is the complete cut of the evaluation that wrote the entry (same invariant as today's `len(gathered) == len(all)`, `:2738`). A stale or partial list in the initial entry can only cause a miss.
- Failed or constant dependencies make an entry unusable, as today (`:2177-2183`).
- A stale list may name keys that are no longer dependencies and create a wait cycle; the existing cycle breaker disables the cache lookup (`:209-236`).

This is the argument for today's graphlet scope with a different cut. **Plausible** (argument, not a proof in code); the cache tests can be extended to cover it.

### 4.10 Principles

| principle | how it holds |
|---|---|
| 1. Order does not matter | Every shortcut is a tag keyed by key, stop set and cut values. No entry names a build. Which entries exist depends on history, as with any cache; which value is returned does not. The initial entry stays what it is today: mutable advice keyed by key only, able to cause a miss, never a wrong hit |
| 2. Stateless builders | Nothing is kept on the builder. Any builder gets the numbers in §1 |
| 3. Scale up and down | Deep entries are ordinary tags and objects, sharded by hash. No per-workspace record, no coordinator. One builder and one shard work the same way |
| 4. Soundness, leases | §4.9. Lease rules unchanged; coverage references make the existing rule reach the skipped keys (§4.4) |
| 5. Bazel semantics | Values and results are identical. Deviations below |

Unlike Bazel:
- Unlike Bazel with a live server, a one-file edit is not proportional to the nodes above the file. It also pays for the frontiers: about 10k lookups here. A content-addressed, stateless design has no diff to start from.
- Unlike Bazel after a server restart, loading and analysis are not redone: they are validated by lookups. Bazel keeps only the action cache across restarts; Bonanza at 10k lookups does less work than Bazel does there.
- Unlike Bazel, early cutoff during validation happens only at frontier types. Between frontiers, validation falls back to today's per-key lookups.
- Unlike Bazel, no file watching: the client rebuilds the Merkle tree of every module on each invocation ("Scanning module sources", `do_build.go:585`). That cost is outside this design and was not measured.

### 4.11 Estimated cost

Wall time is scaled from the measured 55 s for 371k resolves after C1 (`read-cost.md` §8b), about 0.15 ms per resolve on the saturated demo machine. **Speculative**: fixed costs (client scan, upload, result) are not in it, and the scaling is linear by assumption.

| build | resolves | lookup time, demo | keys recomputed |
|---|---|---|---|
| no-op | 2 | ~0 | 0 |
| unread file changed | 968 | 0.2 s | 0 (plus 14k narrowings in memory) |
| source edit | 9,859 | 1.5 s | 82 cached + 45 narrowing, as today |
| `BUILD` edit, 1 target | 68,174 | 10 s | 110 |
| `BUILD` edit, 11 targets | 95,426 | 14 s | 337 |
| today, any of these | 371k–372k | 55 s | same |

The `BUILD` edit is the weak case. A changed `Package` makes every `ConfiguredTarget` above it miss its deep entry (5,000–6,500 here); each falls back to the graphlet scope and checks its non-frontier neighbours (`Target`, `VisibleTarget`, `TargetProviders`: 26k–39k keys). Making `Target` a frontier type was tried and is worse (52k for the source edit, 99k–123k for `BUILD` edits, 14 M list entries). **Confirmed** (model, `sim_frontier_target_out.txt`).

### 4.12 Migration

- Deep entries are additive. A builder without them ignores them; a builder with them falls back to today's scopes when one is missing.
- Never nesting frontier types changes graphlet layout, and the frontier configuration enters `ActionTagKeyData`. Both change every tag key, so the first build after deployment is a cold analysis. #92 already causes one (review finding 10); landing the nesting change with #92, or directly after, avoids a second.
- Builders with different frontier configurations do not share entries, by the tag key. No coordination needed.

### 4.13 Risks

| risk | size | note |
|---|---|---|
| Cache rot below deep hits | high if §4.4 is skipped | coverage references are part of the design, not an option |
| Renewal walk latency | one build per renewal period waits for an O(graph) walk in storage | same work as today, concentrated; asynchronous renewal would change lease semantics |
| Frontier set is a per-type annotation | medium | #92 removed `isLookup` in favour of a principled order; this reintroduces type knowledge. A wrong set costs speed, not soundness |
| Tuned on one graph, one recorded edit | medium | the recorded edit is pruned at the first action result. An edit that changes a compile output dirties the chain of actions above it; not measured |
| `BUILD` and `.bzl` edits | medium | 68k–95k modelled for `BUILD`; `.bzl` not modelled. A `.bzl` edit in a rule set recomputes most of the graph anyway |
| Large cut lists | low | the largest are the requested key's (12,088 and 10,739 keys) and one action's (5,986); spillable lists, shared between builds when the set is unchanged |
| Tag volume | low | +24.5k tags cold, a few hundred to 1.7k per edit |
| Outcomes change | medium | affects `bonanza_browser`; not read |
| Coverage stability rule wrong | medium | would cause rewrites of entries under an unchanged key, not wrong values |

## 5. Costs by stage

| stage | no-op | unread change | source edit | `BUILD` edit | basis |
|---|---|---|---|---|---|
| today (#92 + C1) | 371k | 371k | 371k | 372k | measured / model |
| 1 whole-build entry | 2 | 371k | 371k | 372k | by construction |
| 2 frontier types never nested | 2 | 387k | 387k | 387k | model; this is a write-side stage (§4.5) and costs 4% more lookups until stage 4 |
| 3 requested key at the source cut | 2 | 33k | 387k | 387k | model |
| 4 frontier deep entries | 2 | 29k | 38k | 96k–124k | model (narrowing looked up) |
| 5 narrowing evaluated locally | 2 | 968 | 9.9k | 68k–95k | model |
| 5 + F3 on the same builder | 0–2 | ~0 | hundreds | hundreds to thousands | reasoning, §7 |

## 6. Staged plan

Each stage is useful alone and has one number to check. Stage 0 is done: C1 is upstream (f026edf7).

1. **Whole-build entry.** A tag keyed by the action tag key, the requested keys and the override values, pointing at the stored `Result`, with coverage references to every lookup result of the build (a B-tree of 185k references, built where the outcomes B-tree is built today). Only successful builds are stored. Measure: no-op resolves 371k → 2; one tag write per build; an edit after a week of no-ops still hits the cache.
2. **Frontier types never nested**, as a change to #92's gatherer. Measure with the replay harness: nested entries 194k → 11k, bytes written and read, lookups +4%. Raise with the #92 review, since it subsumes finding 1.
3. **Deep entry for requested keys at the source cut**, with the `DEEP` scope, the `Initial` lists and coverage references in place. Measure: a build after touching an unread file, 387k → 33k.
4. **Deep entries for the repo, loading, analysis and execution tiers.** Measure: recorded source edit 387k → 38k; a recorded `BUILD` edit (to be recorded) against the 96k–124k modelled.
5. **Narrowing evaluated locally.** Measure: −28k resolves in every build; builder CPU for 14k narrowings; object downloads on a cold builder.
6. **Outcomes for deep hits** (browser), once Ed has chosen between on-demand evaluation and coverage navigation.

In parallel, independent of all stages: the builder tag cache (F3; an uncommitted prototype exists in the worktree under `pkg/storage/tag/caching/`) and soft affinity.

## 7. Builder-local caches (F3) and soft affinity

Neither is needed for correctness; both only remove resolves that F6 still makes.

- **What F6 leaves.** After stage 5 a source edit makes about 9.9k resolves, nearly all of them "is this clean frontier key still what it was". These are the same tags in every build of the workspace.
- **What F3 adds.** A builder that remembers tag resolutions answers those from memory. Only tags with a new key hash go to storage: the entries above the changed values, a few hundred. That is Bazel's live-server behaviour, reached as a cache hit, not as kept state. **Plausible.**
- **What F6 adds to F3.** F3 alone still walks 186k keys in memory per build (15–25 s estimated in `read-cost.md` §5) and does nothing on another builder or after a restart. With F6 the walk is 4,752 cached keys plus 14k narrowings, and a cold builder starts from 9.9k resolves instead of 371k. F3's memory falls from two entries for each of 186k keys to the visited keys.
- **Leases under F3.** A deep hit served from memory skips the resolve that renews it. The dirty-set renewal of `read-cost.md` §7a applies unchanged, and there are far fewer tags to re-resolve; each of them covers a region through its coverage references.
- **Soft affinity.** The scheduler already has `worker_invocation_stickiness_limits` (`bonanza_scheduler.proto:132-158`). Keying invocations by workspace makes a client's next build prefer the builder whose cache is warm. A miss costs the F6 numbers, nothing more. **Plausible**; the invocation key extractor for builds was not read.
- **Order independence.** A builder cache that returns a stale tag can cause a miss or an older, still valid, entry. It cannot change a value. That holds for deep entries exactly as for today's (`read-cost.md` Q4).

## 8. Recommendation

Adopt E in the stages of §6. Do stage 1 and stage 2 now: both are small, both stand alone, and stage 2 belongs in the #92 discussion. Treat stages 3–5 as one design to agree with Ed before code, because they add a scope to the cache protocol and change what outcomes mean. Build F3 and affinity alongside; the combination, not either half, is what gets an interactive edit to a few hundred lookups.

Do not pursue: source-level deep entries for every key (D), subgraph digests (G), reverse indexes (H), client-supplied previous results as overrides.

## 9. Model and its limits

- Scripts and outputs: `/home/user/bench92/readcost/f6/` (`sim.py` loads the graph and re-implements #92's gatherer from `nestsim.py`; `sim_final.py` runs every stage on every scenario and is the source of the tables in §1 and §5; `sim_frontier.py` has the cut sizes; `sim_frontier_target.py`, `sim_allkeys.py`, `sim_levels.py` are the rejected variants).
- Check against reality: the model gives 371,374 resolves for today's no-op (real 371,224) and 371,531 for the edit (real 371,526). **Confirmed.**
- Counting: one resolve for the initial entry, one per deep stop set tried, one for the graphlet scope, one for the value scope. A key is dirty for a stop set if a cut key's value differs between the two recorded builds.
- Not modelled:
  - changes to the dependency *set* (the `missing_dependencies` chains);
  - the extra keys #92's gatherer must look at when a recomputed key rebuilds its graphlet (bounded by 64 per recomputed key);
  - builder CPU, object downloads, the renewal walk;
  - F1 (one resolve per key), which would roughly halve every count here.
- The `BUILD` edit is synthetic: one package's value, 1–11 of its targets and their 1–12 configured targets are marked changed, on top of the recorded source edit. Two packages were tried (median and 90th percentile by number of parents). No real `BUILD` or `.bzl` edit was recorded.
- One graph, one target, one module layout. Cut sizes on a monorepo with tens of thousands of packages were not estimated; the requested key's lists grow with packages and source directories.

## 10. Open questions for Ed Schouten

1. **Is a per-type frontier annotation acceptable**, given that #92 just removed `isLookup`? Is there an intrinsic rule you would prefer for "validation may stop here"? The model only needs the five tiers of §4.1.
2. **Leases.** Is "a tag's object references the lookup results it stands for" the right way to keep skipped entries alive, or should storage have a first-class way to renew a set? Is a synchronous O(graph) renewal walk once per renewal period acceptable?
3. **Outcomes.** Does anything rely on `outcomes_reference` listing every variable key of a build? Would on-demand evaluation of a key for the browser be acceptable?
4. **Narrowing.** Would you split `SourceTree` into a fetching and a narrowing type, or let a function mark its result as not worth caching?
5. **Never nesting frontier types** changes #92's layout (fewer nested entries, 4% more lookups without deep entries). Fold it into #92, or follow up?
6. **Whole-build entry.** Should it live in the builder as a cache entry (proposed), or is an action cache in front of the evaluation action preferred? Should failed builds ever be stored?
7. **Precision of root readers.** Should `ModuleExtensionRepos`, `PackagesAtAndBelow` and the root `FilesInPackage` narrow to what they read, so that the repo tier is not needed?
8. **Builder version.** `CommonKeyData` holds the public key, reference format and encoders, not the code version. Deep entries make an entry stand for more computation. Is key rotation on upgrade the intended guard?
9. **Client scan.** The client rebuilds every module's Merkle tree per invocation. Is a client-side digest cache planned? It bounds what any server-side design can reach.
10. **Mirrored storage.** With two replicas every resolve doubles (`read-cost.md` Q2). Does a coverage walk need both replicas to agree before a deep hit counts as complete?

## 11. Not verified

- Everything marked plausible or speculative above; in particular no part of the design has run.
- The coverage stability rule (§4.4) and the soundness argument (§4.9) are arguments, not proofs or tests.
- Tag record retention for untouched keys depends on the lossy map's displacement behaviour, read only at the comparator.
- `bonanza_browser`, the scheduler's invocation key extraction, and two-replica behaviour were not read.
- Wall-time figures are scaled from one saturated 4-core machine.
