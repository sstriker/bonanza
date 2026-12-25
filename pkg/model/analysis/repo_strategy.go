package analysis

import (
	"context"
	"fmt"
	"sort"
	"strings"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoStrategyValue(ctx context.Context, key model_analysis_pb.RepoStrategy_KeyView, e RepoStrategyEnvironment[TReference, TMetadata]) (PatchedRepoStrategyValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedRepoStrategyValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	var repoPlatformName string
	starlarkIdentifier := key.GetStarlarkIdentifier()
	repoStrategies := buildSpecification.Message.GetRepoStrategies()
	if index, ok := sort.Find(
		repoStrategies.Len(),
		func(i int) int {
			return strings.Compare(starlarkIdentifier, repoStrategies.At(i).GetStarlarkIdentifier())
		},
	); ok {
		repoPlatformName = repoStrategies.At(index).GetRepoPlatformName()
	} else if defaultRepoPlatformName := buildSpecification.Message.GetDefaultRepoPlatformName(); defaultRepoPlatformName != "" {
		repoPlatformName = defaultRepoPlatformName
	} else {
		return PatchedRepoStrategyValue[TMetadata]{}, fmt.Errorf("no matching repo platform found for repository rule or module extension %#v, while no default repo platform is set; use --repo_strategy=%s=<platform> or --repo_strategy=<platform> to set one", starlarkIdentifier, starlarkIdentifier)
	}

	// Only return the name of the repo platform, so that changes to
	// the entries of other module extensions and repository rules
	// don't cause this value to change.
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RepoStrategy_ValueBuilder{}).SetRepoPlatformName(repoPlatformName),
	), nil
}

// RepoStrategyEnvironmentForTesting is used to generate mocks for
// testing ComputeRepoStrategyValue().
type RepoStrategyEnvironmentForTesting RepoStrategyEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
