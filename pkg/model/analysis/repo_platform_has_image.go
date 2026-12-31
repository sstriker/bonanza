package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoPlatformHasImageValue(ctx context.Context, key model_analysis_pb.RepoPlatformHasImage_KeyView, e RepoPlatformHasImageEnvironment[TReference, TMetadata]) (PatchedRepoPlatformHasImageValue[TMetadata], error) {
	repoPlatform := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(key.GetRepoPlatformName()))
	if !repoPlatform.IsSet() {
		return PatchedRepoPlatformHasImageValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RepoPlatformHasImage_ValueBuilder{}).
			SetHasImage(repoPlatform.Message.GetRepoPlatform().GetContainerImage().IsSet()),
	), nil
}

// RepoPlatformHasImageEnvironmentForTesting is used to generate mocks
// for testing ComputeRepoPlatformHasImageValue().
type RepoPlatformHasImageEnvironmentForTesting RepoPlatformHasImageEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
