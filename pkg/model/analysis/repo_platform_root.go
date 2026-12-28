package analysis

import (
	"context"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoPlatformRootValue(ctx context.Context, key model_analysis_pb.RepoPlatformRoot_KeyView, e RepoPlatformRootEnvironment[TReference, TMetadata]) (PatchedRepoPlatformRootValue[TMetadata], error) {
	repoPlatformName := key.GetRepoPlatformName()
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	repoPlatform := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(repoPlatformName))
	if !gotDirectoryReaders || !repoPlatform.IsSet() {
		return PatchedRepoPlatformRootValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	if !repoPlatform.Message.GetRepoPlatform().GetContainerImage().IsSet() {
		return PatchedRepoPlatformRootValue[TMetadata]{}, fmt.Errorf("repo platform %#v has no container image", repoPlatformName)
	}

	imageManifestReference, err := getRepoPlatformImageManifest(e, repoPlatformName, repoPlatform.Message.GetRepoPlatform())
	if err != nil {
		return PatchedRepoPlatformRootValue[TMetadata]{}, err
	}
	imageContents := e.GetOciImageContentsValue(
		(&model_analysis_pb.OciImageContents_KeyBuilder{}).
			SetImageManifest(protorecord.NewEmbedded(imageManifestReference, noReferences)),
	)
	if !imageContents.IsSet() {
		return PatchedRepoPlatformRootValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Module extensions and repository rules observe their input
	// root inside the file system of the repo platform. It can only
	// be placed there if the image does not contain anything at
	// that location.
	root := model_core.Nested(imageContents, imageContents.Message.GetContents())
	rootDirectory, err := model_filesystem.DirectoryDereference(ctx, directoryReaders.DirectoryEntries, root)
	if err != nil {
		return PatchedRepoPlatformRootValue[TMetadata]{}, fmt.Errorf("failed to load root directory of the container image of repo platform %#v: %w", repoPlatformName, err)
	}
	inputRootNode, _, err := model_filesystem.DirectoryLookupNode(ctx, directoryReaders.DirectoryEntries, rootDirectory, fixedInputRootComponent)
	if err != nil {
		return PatchedRepoPlatformRootValue[TMetadata]{}, fmt.Errorf("failed to load root directory of the container image of repo platform %#v: %w", repoPlatformName, err)
	}
	if inputRootNode.IsSet() {
		return PatchedRepoPlatformRootValue[TMetadata]{}, fmt.Errorf("the container image of repo platform %#v contains %#v, which is where the input root is placed", repoPlatformName, fixedInputRootPath.GetUNIXString())
	}

	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.RepoPlatformRoot_ValueBuilder {
		return (&model_analysis_pb.RepoPlatformRoot_ValueBuilder{}).
			SetRoot(model_core.Patch(e, root).Merge(patcher))
	}), nil
}

// RepoPlatformRootEnvironmentForTesting is used to generate mocks for
// testing ComputeRepoPlatformRootValue().
type RepoPlatformRootEnvironmentForTesting RepoPlatformRootEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
