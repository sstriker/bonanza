package analysis

import (
	"os"

	"bonanza.build/pkg/model/evaluation"
)

// PROTOTYPE: the global frontier set "G" of frontier-set.md §1.
//
// Keys of these types are never nested into the graphlets of their
// parents. The set is global: two builders using different sets write
// differently shaped graphlets under the same keys, which is why its
// hash is part of ActionTagKeyData.
//
// Tiers are listed from the bottom of the build graph to the top.
var frontierTiers = []evaluation.FrontierTier{
	{
		// Cached source keys: the source trees of repos and
		// directories, and keys that extract a small value from
		// the build specification or the repo platform (the keys
		// that were marked isLookup before #92 removed the flag).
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
			"bonanza.model.analysis.ModuleWithLocalOverride.Key",
			"bonanza.model.analysis.ModulesWithLocalOverrides.Key",
			"bonanza.model.analysis.RegisteredFetchPlatform.Key",
			"bonanza.model.analysis.RegisteredRepoPlatform.Key",
			"bonanza.model.analysis.RootModule.Key",
			"bonanza.model.analysis.RuleImplementationWrappersIdentifiers.Key",
			"bonanza.model.analysis.StarlarkValueEncoders.Key",
		},
	},
	{
		Name: "repo",
		KeyTypes: []string{
			"bonanza.model.analysis.ModuleExtensionRepos.Key",
			"bonanza.model.analysis.PackagesAtAndBelow.Key",
			"bonanza.model.analysis.FilesInPackage.Key",
		},
	},
	{
		Name: "loading",
		KeyTypes: []string{
			"bonanza.model.analysis.Package.Key",
			"bonanza.model.analysis.CompiledBzlFile.Key",
		},
	},
	{
		Name: "analysis",
		KeyTypes: []string{
			"bonanza.model.analysis.ConfiguredTarget.Key",
			"bonanza.model.analysis.TargetProvider.Key",
			"bonanza.model.analysis.ResolvedToolchains.Key",
		},
	},
	{
		Name: "execution",
		KeyTypes: []string{
			"bonanza.model.analysis.TargetActionResult.Key",
			"bonanza.model.analysis.FilesRoot.Key",
		},
	},
	{
		// PROTOTYPE: units of fan-out that are not part of G
		// (fanout-design.md §5.2, frontier-set.md §3).
		// BuildResult depends on one TargetCompletion per
		// requested target, so without it, the root of a large
		// build would hold the private keys of every target.
		Name: "completion",
		KeyTypes: []string{
			"bonanza.model.analysis.TargetCompletion.Key",
		},
	},
	{
		// Keys that clients request: the results of builds and
		// queries.
		Name: "top",
		KeyTypes: []string{
			"bonanza.model.analysis.BuildResult.Key",
			"bonanza.model.analysis.QueryResult.Key",
		},
	},
}

// Frontier is the global frontier set. It can be disabled by setting
// BONANZA_PROTO_FRONTIER=0 in the builder's environment, which yields
// tag keys and graphlets identical to the ones of builders without
// this prototype.
var Frontier = newFrontier()

func newFrontier() *evaluation.Frontier {
	if os.Getenv("BONANZA_PROTO_FRONTIER") == "0" {
		return nil
	}
	return evaluation.NewFrontier(frontierTiers)
}

// GetFrontier returns the frontier that the evaluation executor should
// use for computers created by this factory.
func (baseComputerFactory[TReference, TMetadata]) GetFrontier() *evaluation.Frontier {
	return Frontier
}
