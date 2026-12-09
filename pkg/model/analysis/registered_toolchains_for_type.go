package analysis

import (
	"context"
	"strings"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRegisteredToolchainsForTypeValue(ctx context.Context, key model_analysis_pb.RegisteredToolchainsForType_KeyView, e RegisteredToolchainsForTypeEnvironment[TReference, TMetadata]) (PatchedRegisteredToolchainsForTypeValue[TMetadata], error) {
	analysisReaders, gotAnalysisReaders := getAnalysisReaders(e)
	registeredToolchainsValue := e.GetRegisteredToolchainsValue(&model_analysis_pb.RegisteredToolchains_KeyBuilder{})
	if !registeredToolchainsValue.IsSet() || !gotAnalysisReaders {
		return PatchedRegisteredToolchainsForTypeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	toolchainType := key.GetToolchainType()
	registeredToolchainType, err := btree.Find(
		ctx,
		analysisReaders.RegisteredToolchainsValueToolchainType,
		model_core.Nested(registeredToolchainsValue, registeredToolchainsValue.Message.GetToolchainTypes()),
		registeredToolchainTypeListSummarizer,
		func(leaf model_analysis_pb.RegisteredToolchains_Value_RegisteredToolchainTypeView) int {
			return strings.Compare(toolchainType, leaf.GetToolchainType())
		},
		func(firstToolchainType string) int {
			return strings.Compare(toolchainType, firstToolchainType)
		},
	)
	if err != nil {
		return PatchedRegisteredToolchainsForTypeValue[TMetadata]{}, err
	}
	if !registeredToolchainType.IsSet() {
		// No toolchains registered for this type.
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.RegisteredToolchainsForType_ValueBuilder{}), nil
	}

	// Found one or more toolchains for this type.
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.RegisteredToolchainsForType_ValueBuilder {
		return (&model_analysis_pb.RegisteredToolchainsForType_ValueBuilder{}).SetToolchains(
			model_core.Patch(e, model_core.Nested(registeredToolchainType, registeredToolchainType.Message.GetToolchains())).Merge(patcher),
		)
	}), nil
}

// RegisteredToolchainsForTypeEnvironmentForTesting is used to generate
// mocks for testing ComputeRegisteredToolchainsForTypeValue().
type RegisteredToolchainsForTypeEnvironmentForTesting RegisteredToolchainsForTypeEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
