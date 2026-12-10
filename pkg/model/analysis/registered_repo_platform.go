package analysis

import (
	"context"
	"errors"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRegisteredRepoPlatformValue(ctx context.Context, key model_analysis_pb.RegisteredRepoPlatform_KeyView, e RegisteredRepoPlatformEnvironment[TReference, TMetadata]) (PatchedRegisteredRepoPlatformValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedRegisteredRepoPlatformValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// The repo platform is provided by the client through the
	// --repo_platform_* command line flags. Without it, we cannot
	// execute any commands as part of module extensions and
	// repository rules.
	repoPlatform := buildSpecification.Message.GetRepoPlatform()
	if !repoPlatform.IsSet() {
		return PatchedRegisteredRepoPlatformValue[TMetadata]{}, errors.New("no repo platform specified, meaning module extensions and repository rules cannot be evaluated")
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
			model_core.Patch(e, model_core.Nested(buildSpecification, repoPlatform)).Merge(patcher),
		),
		patcher,
	), nil
}
