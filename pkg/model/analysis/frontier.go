package analysis

import (
	"os"
	"slices"

	"bonanza.build/pkg/model/evaluation"
)

// PROTOTYPE: the global frontier set "G" of frontier-set.md §1.
//
// Keys of these types are never nested into the graphlets of their
// parents. The set is global: two builders using different sets write
// differently shaped graphlets under the same keys, which is why its
// hash is part of ActionTagKeyData.
//
// Tiers are listed from the bottom of the build graph to the top. Keys
// in every tier but the source tier have a deep entry, whose cut stops
// at the tiers listed in DeepStopSet. The deep entries of cached source
// keys of frontier-set.md are left out, as SourceTree keys narrowing
// directories are still looked up (f6-design.md §4.6), making a deep
// entry for them as costly as the graphlet lookup it would replace.
var frontierTiers = []evaluation.FrontierTier{
	{
		// Cached source keys: the source trees of repos and
		// directories, and keys that extract a small value from
		// the build specification or the repo platform (the set
		// that used to be marked isLookup).
		Name: "source",
		KeyTypes: []string{
			"bonanza.model.analysis.SourceTree.Key",
			"bonanza.model.analysis.ActionEncoders.Key",
			"bonanza.model.analysis.AnalysisEncoders.Key",
			"bonanza.model.analysis.BuiltinsModuleNames.Key",
			"bonanza.model.analysis.DirectoryAccessParameters.Key",
			"bonanza.model.analysis.DirectoryCreationParameters.Key",
			"bonanza.model.analysis.FileAccessParameters.Key",
			"bonanza.model.analysis.FileCreationParameters.Key",
			"bonanza.model.analysis.ModuleRegistryUrls.Key",
			"bonanza.model.analysis.ModuleWithLocalOverrideRootDirectory.Key",
			"bonanza.model.analysis.ModulesWithLocalOverrides.Key",
			"bonanza.model.analysis.RegisteredFetchPlatform.Key",
			"bonanza.model.analysis.RegisteredRepoPlatform.Key",
			"bonanza.model.analysis.RegisteredRepoPlatformOperatingSystem.Key",
			"bonanza.model.analysis.RepoEnvironmentVariable.Key",
			"bonanza.model.analysis.RepoEnvironmentVariables.Key",
			"bonanza.model.analysis.RepoStrategy.Key",
			"bonanza.model.analysis.RootModule.Key",
			"bonanza.model.analysis.RuleImplementationWrappersIdentifiers.Key",
			"bonanza.model.analysis.StarlarkValueEncoders.Key",
		},
	},
	{
		Name:        "repo",
		DeepStopSet: []string{"source"},
		KeyTypes: []string{
			"bonanza.model.analysis.ModuleExtensionRepos.Key",
			"bonanza.model.analysis.PackagesAtAndBelow.Key",
			"bonanza.model.analysis.FilesInPackage.Key",
		},
	},
	{
		Name:        "loading",
		DeepStopSet: []string{"source", "repo"},
		KeyTypes: []string{
			"bonanza.model.analysis.Package.Key",
			"bonanza.model.analysis.CompiledBzlFile.Key",
		},
	},
	{
		Name:        "analysis",
		DeepStopSet: []string{"source", "repo", "loading"},
		KeyTypes: []string{
			"bonanza.model.analysis.ConfiguredTarget.Key",
			"bonanza.model.analysis.TargetProvider.Key",
			"bonanza.model.analysis.ResolvedToolchains.Key",
		},
	},
	{
		Name:        "execution",
		DeepStopSet: []string{"source", "repo", "loading", "analysis", "execution"},
		KeyTypes: []string{
			"bonanza.model.analysis.TargetActionResult.Key",
			"bonanza.model.analysis.FilesRoot.Key",
		},
	},
	{
		// PROTOTYPE: fan-out units that are not part of G
		// (fanout-design.md §5.2, frontier-set.md §3).
		// BuildResult depends on one TargetCompletion per
		// requested target, so without it, the root of a large
		// build would hold the private keys of every target.
		// These keys only have a whole-input entry.
		Name: "completion",
		KeyTypes: []string{
			"bonanza.model.analysis.TargetCompletion.Key",
		},
	},
}

// requestedKeyStopSets are the stop sets of the deep entries of
// requested keys, ordered from coarse to fine. The empty stop set is
// the whole-build entry: its cut consists of the overridden keys.
var requestedKeyStopSets = [][]string{
	{},
	{"source"},
	{"source", "repo"},
	{"source", "repo", "loading"},
	{"source", "repo", "loading", "analysis", "execution"},
}

// Frontier is the global frontier set. It can be disabled by setting
// BONANZA_PROTO_FRONTIER=0 in the builder's environment, which yields
// tag keys and graphlets identical to the ones of builders without
// this prototype. Setting BONANZA_PROTO_FRONTIER=nodeep only disables
// deep entries. Setting BONANZA_PROTO_FRONTIER=nowholeinput disables
// the whole-input entries of keys that are not requested, and lets
// outcomes include keys below frontier keys (fanout-design.md §3.2).
var Frontier = newFrontier()

func newFrontier() *evaluation.Frontier {
	switch os.Getenv("BONANZA_PROTO_FRONTIER") {
	case "0":
		return nil
	case "nodeep":
		tiers := slices.Clone(frontierTiers)
		for i := range tiers {
			tiers[i].DeepStopSet = nil
		}
		return evaluation.NewFrontier(tiers, nil)
	case "nowholeinput":
		return evaluation.NewFrontier(frontierTiers, requestedKeyStopSets)
	default:
		return evaluation.NewFrontier(frontierTiers, requestedKeyStopSets).WithWholeInputEntries()
	}
}

// GetFrontier returns the frontier that the evaluation executor should
// use for computers created by this factory.
func (baseComputerFactory[TReference, TMetadata]) GetFrontier() *evaluation.Frontier {
	return Frontier
}
