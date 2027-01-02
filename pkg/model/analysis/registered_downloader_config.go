package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRegisteredDownloaderConfigValue(ctx context.Context, key model_analysis_pb.RegisteredDownloaderConfig_KeyView, e RegisteredDownloaderConfigEnvironment[TReference, TMetadata]) (PatchedRegisteredDownloaderConfigValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedRegisteredDownloaderConfigValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	downloaderConfig := model_core.Patch(e, model_core.Nested(buildSpecification, buildSpecification.Message.GetDownloaderConfig()))
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RegisteredDownloaderConfig_ValueBuilder{}).SetDownloaderConfig(downloaderConfig.Message),
		downloaderConfig.Patcher,
	), nil
}
