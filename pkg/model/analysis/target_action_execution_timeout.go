package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeTargetActionExecutionTimeoutValue(ctx context.Context, key model_analysis_pb.TargetActionExecutionTimeout_KeyView, e TargetActionExecutionTimeoutEnvironment[TReference, TMetadata]) (PatchedTargetActionExecutionTimeoutValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedTargetActionExecutionTimeoutValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	patchedExecutionTimeout := model_core.Patch(e, model_core.Nested(buildSpecification, buildSpecification.Message.GetTargetActionExecutionTimeout()))
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.TargetActionExecutionTimeout_ValueBuilder{}).
			SetExecutionTimeout(patchedExecutionTimeout.Message),
		patchedExecutionTimeout.Patcher,
	), nil
}
