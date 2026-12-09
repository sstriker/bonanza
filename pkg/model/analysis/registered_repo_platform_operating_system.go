package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRegisteredRepoPlatformOperatingSystemValue(ctx context.Context, key model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyView, e RegisteredRepoPlatformOperatingSystemEnvironment[TReference, TMetadata]) (PatchedRegisteredRepoPlatformOperatingSystemValue[TMetadata], error) {
	repoPlatformValue := e.GetRegisteredRepoPlatformValue(&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{})
	if !repoPlatformValue.IsSet() {
		return PatchedRegisteredRepoPlatformOperatingSystemValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	repoPlatform := repoPlatformValue.Message.GetRepoPlatform()
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}).
			SetArch(repoPlatform.GetOsArch()).
			SetName(repoPlatform.GetOsName()),
	), nil
}

// RegisteredRepoPlatformOperatingSystemEnvironmentForTesting is used
// to generate mocks for testing
// ComputeRegisteredRepoPlatformOperatingSystemValue().
type RegisteredRepoPlatformOperatingSystemEnvironmentForTesting RegisteredRepoPlatformOperatingSystemEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
