package analysis

import (
	"context"
	"errors"
	"strings"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeUsedModuleExtensionValue(ctx context.Context, key model_analysis_pb.UsedModuleExtension_KeyView, e UsedModuleExtensionEnvironment[TReference, TMetadata]) (PatchedUsedModuleExtensionValue[TMetadata], error) {
	analysisReaders, gotAnalysisReaders := getAnalysisReaders(e)
	usedModuleExtensions := e.GetUsedModuleExtensionsValue(&model_analysis_pb.UsedModuleExtensions_KeyBuilder{})
	if !gotAnalysisReaders || !usedModuleExtensions.IsSet() {
		return PatchedUsedModuleExtensionValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	moduleExtensionName := key.GetModuleExtension()
	var errLeaf error
	extension, err := btree.Find(
		ctx,
		analysisReaders.UsedModuleExtensionsModuleExtension,
		model_core.Nested(usedModuleExtensions, usedModuleExtensions.Message.GetModuleExtensions()),
		moduleExtensionListSummarizer{},
		func(leaf model_analysis_pb.ModuleExtensionView) int {
			name, err := moduleExtensionListSummarizer{}.LeafFromView(leaf)
			if err != nil {
				// Stop searching by reporting a match,
				// so that the error can be returned.
				errLeaf = err
				return 0
			}
			return strings.Compare(moduleExtensionName, name.String())
		},
		func(firstModuleExtension label.ModuleExtension) int {
			return strings.Compare(moduleExtensionName, firstModuleExtension.String())
		},
	)
	if err != nil {
		return PatchedUsedModuleExtensionValue[TMetadata]{}, err
	}
	if errLeaf != nil {
		return PatchedUsedModuleExtensionValue[TMetadata]{}, errLeaf
	}
	if !extension.IsSet() {
		return PatchedUsedModuleExtensionValue[TMetadata]{}, errors.New("module extension not found")
	}

	patchedExtension := model_core.Patch(e, extension)
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.UsedModuleExtension_ValueBuilder{}).SetModuleExtension(patchedExtension.Message),
		patchedExtension.Patcher,
	), nil
}

// UsedModuleExtensionEnvironmentForTesting is used to generate mocks
// for testing ComputeUsedModuleExtensionValue().
type UsedModuleExtensionEnvironmentForTesting UsedModuleExtensionEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
