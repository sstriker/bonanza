package analysis

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoStrategyValue(ctx context.Context, key model_analysis_pb.RepoStrategy_KeyView, e RepoStrategyEnvironment[TReference, TMetadata]) (PatchedRepoStrategyValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedRepoStrategyValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	identifier, err := label.NewCanonicalStarlarkIdentifier(key.GetIdentifier())
	if err != nil {
		return PatchedRepoStrategyValue[TMetadata]{}, fmt.Errorf("invalid identifier: %w", err)
	}

	// The build specification lists entries sorted by rule. An
	// entry for the identifier takes precedence over one for just
	// its name, which in turn takes precedence over the default.
	repoStrategy := buildSpecification.Message.GetRepoStrategy()
	repoPlatformName := repoStrategy.GetDefaultRepoPlatformName()
	if repoPlatformName == "" {
		return PatchedRepoStrategyValue[TMetadata]{}, errors.New("build specification does not provide a default repo strategy")
	}
	entries := repoStrategy.GetEntries()
	if index, ok := findRepoRuleEntry(identifier, entries.Len(), func(i int) string { return entries.At(i).GetRule() }); ok {
		repoPlatformName = entries.At(index).GetRepoPlatformName()
	}

	// Only return the name of the repo platform, so that changes to
	// the entries of other module extensions and repository rules
	// don't cause this value to change.
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RepoStrategy_ValueBuilder{}).SetRepoPlatformName(repoPlatformName),
	), nil
}

// findRepoRuleEntry finds the entry of a flag of shape
// [<rule>=]<value> that applies to a module extension or repository
// rule, given entries that are sorted by rule. An entry for the
// canonical Starlark identifier of the module extension or repository
// rule takes precedence over one for just its name. If neither is
// present, the caller should use the value provided without a rule.
func findRepoRuleEntry(identifier label.CanonicalStarlarkIdentifier, entriesCount int, getRule func(i int) string) (int, bool) {
	for _, rule := range []string{
		identifier.String(),
		identifier.GetStarlarkIdentifier().String(),
	} {
		if index, ok := sort.Find(
			entriesCount,
			func(i int) int { return strings.Compare(rule, getRule(i)) },
		); ok {
			return index, true
		}
	}
	return 0, false
}

// RepoStrategyEnvironmentForTesting is used to generate mocks for
// testing ComputeRepoStrategyValue().
type RepoStrategyEnvironmentForTesting RepoStrategyEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
