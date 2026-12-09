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

func (baseComputer[TReference, TMetadata]) ComputeRegisteredRepoPlatformHostAccessValue(ctx context.Context, key model_analysis_pb.RegisteredRepoPlatformHostAccess_KeyView, e RegisteredRepoPlatformHostAccessEnvironment[TReference, TMetadata]) (PatchedRegisteredRepoPlatformHostAccessValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedRegisteredRepoPlatformHostAccessValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// The build specification lists identifiers in sorted order.
	identifiers := buildSpecification.Message.GetRepoPlatformHostAccessForbiddenRepositoryRuleIdentifiers()
	if _, ok := sort.Find(
		identifiers.Len(),
		func(i int) int { return strings.Compare(key.GetRepositoryRuleIdentifier(), identifiers.At(i)) },
	); !ok {
		// Host access is not forbidden for this repository
		// rule. Return an empty value, so that changes to the
		// entries of other repository rules don't cause this
		// value to change.
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.RegisteredRepoPlatformHostAccess_ValueBuilder{}), nil
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RegisteredRepoPlatformHostAccess_ValueBuilder{}).SetForbidden(true),
	), nil
}

// RegisteredRepoPlatformHostAccessEnvironmentForTesting is used to
// generate mocks for testing
// ComputeRegisteredRepoPlatformHostAccessValue().
type RegisteredRepoPlatformHostAccessEnvironmentForTesting RegisteredRepoPlatformHostAccessEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

// checkHostAccess returns an error if the repository rule whose
// implementation function is being evaluated may not access the host
// of the repo platform. It needs to be called before requesting the
// result of a command that is run on behalf of the repository rule by
// a worker of the repo platform, or a file captured from such a
// worker.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) checkHostAccess() error {
	if mrc.repositoryRuleIdentifier == "" {
		return nil
	}
	hostAccess := mrc.environment.GetRegisteredRepoPlatformHostAccessValue(
		(&model_analysis_pb.RegisteredRepoPlatformHostAccess_KeyBuilder{}).
			SetRepositoryRuleIdentifier(mrc.repositoryRuleIdentifier),
	)
	if !hostAccess.IsSet() {
		return evaluation.ErrMissingDependency
	}
	if hostAccess.Message.GetForbidden() {
		return fmt.Errorf("repository rule %#v may not access the host of the repo platform", mrc.repositoryRuleIdentifier)
	}
	return nil
}
