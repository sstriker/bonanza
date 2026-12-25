package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoPlatformOperatingSystemValue(ctx context.Context, key model_analysis_pb.RepoPlatformOperatingSystem_KeyView, e RepoPlatformOperatingSystemEnvironment[TReference, TMetadata]) (PatchedRepoPlatformOperatingSystemValue[TMetadata], error) {
	repoPlatformValue := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(key.GetRepoPlatformName()))
	if !repoPlatformValue.IsSet() {
		return PatchedRepoPlatformOperatingSystemValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder {
		return (&model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}).SetOperatingSystem(
			model_core.Patch(e, model_core.Nested(repoPlatformValue, repoPlatformValue.Message.GetRepoPlatform().GetOperatingSystem())).Merge(patcher),
		)
	}), nil
}

// RepoPlatformOperatingSystemEnvironmentForTesting is used to generate
// mocks for testing ComputeRepoPlatformOperatingSystemValue().
type RepoPlatformOperatingSystemEnvironmentForTesting RepoPlatformOperatingSystemEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
