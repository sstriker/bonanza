package analysis

import (
	"context"
	"fmt"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// getOCILayerFormat returns the format of a layer of an OCI image,
// based on its media type.
func getOCILayerFormat(mediaType string) (model_analysis_pb.ExtractOptions_Format, bool) {
	switch mediaType {
	case "application/vnd.oci.image.layer.v1.tar",
		"application/vnd.docker.image.rootfs.diff.tar":
		return model_analysis_pb.ExtractOptions_TAR, true
	case "application/vnd.oci.image.layer.v1.tar+gzip",
		"application/vnd.docker.image.rootfs.diff.tar.gzip":
		return model_analysis_pb.ExtractOptions_TAR_GZ, true
	case "application/vnd.oci.image.layer.v1.tar+zstd":
		return model_analysis_pb.ExtractOptions_TAR_ZST, true
	default:
		return model_analysis_pb.ExtractOptions_UNKNOWN, false
	}
}

// newOCIOverlayWhiteouts converts the whiteouts and implicit
// directories of a layer of an OCI image reported by ArchiveContents to
// the form that is used to merge layers.
func newOCIOverlayWhiteouts[TReference any](archiveContents model_core.Message[model_analysis_pb.ArchiveContents_ValueView, TReference]) (*model_filesystem.OverlayWhiteouts, error) {
	whiteouts := archiveContents.Message.GetOciWhiteouts()
	opaqueDirectories := archiveContents.Message.GetOciOpaqueDirectories()
	implicitDirectories := archiveContents.Message.GetOciImplicitDirectories()
	if whiteouts.Len() == 0 && opaqueDirectories.Len() == 0 && implicitDirectories.Len() == 0 {
		return nil, nil
	}
	var overlayWhiteouts model_filesystem.OverlayWhiteouts
	for whiteout := range whiteouts.Values() {
		whiteoutPath, err := parseForwardPath(whiteout, path.NewRelativeScopeWalker)
		if err != nil {
			return nil, fmt.Errorf("invalid whiteout %#v: %w", whiteout, err)
		}
		components := whiteoutPath.ToComponentPath()
		if len(components) == 0 {
			return nil, fmt.Errorf("whiteout %#v refers to the root directory", whiteout)
		}
		overlayWhiteouts.AddWhiteout(components[:len(components)-1], components[len(components)-1])
	}
	for opaqueDirectory := range opaqueDirectories.Values() {
		opaqueDirectoryPath, err := parseForwardPath(opaqueDirectory, path.NewRelativeScopeWalker)
		if err != nil {
			return nil, fmt.Errorf("invalid opaque directory %#v: %w", opaqueDirectory, err)
		}
		overlayWhiteouts.AddOpaqueDirectory(opaqueDirectoryPath.ToComponentPath())
	}
	for implicitDirectory := range implicitDirectories.Values() {
		implicitDirectoryPath, err := parseForwardPath(implicitDirectory, path.NewRelativeScopeWalker)
		if err != nil {
			return nil, fmt.Errorf("invalid implicit directory %#v: %w", implicitDirectory, err)
		}
		overlayWhiteouts.AddImplicitDirectory(implicitDirectoryPath.ToComponentPath())
	}
	return &overlayWhiteouts, nil
}

func (baseComputer[TReference, TMetadata]) ComputeOciImageContentsValue(ctx context.Context, key model_analysis_pb.OciImageContents_KeyView, e OciImageContentsEnvironment[TReference, TMetadata]) (PatchedOciImageContentsValue[TMetadata], error) {
	imageManifest := key.GetImageManifest()
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
	manifestFile := e.GetHTTPFileContentsValue(getOCIFileContentsKey[TMetadata](imageManifest, "manifests", imageManifest.GetManifestSha256()))
	if !gotDirectoryCreationParameters || !gotDirectoryReaders || !gotFileReader || !manifestFile.IsSet() {
		return PatchedOciImageContentsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	manifestDescription := getOCIManifestDescription(imageManifest)
	manifest, err := readOCIImageManifest(ctx, fileReader, manifestFile, manifestDescription)
	if err != nil {
		return PatchedOciImageContentsValue[TMetadata]{}, err
	}

	// Fetch all layers and extract them. Layers are extracted
	// separately, so that layers shared by multiple images are
	// only extracted once.
	layerFiles := make([]model_core.Message[model_analysis_pb.HttpFileContents_ValueView, TReference], 0, len(manifest.Layers))
	layerFormats := make([]model_analysis_pb.ExtractOptions_Format, 0, len(manifest.Layers))
	missingDependencies := false
	for i, layer := range manifest.Layers {
		format, ok := getOCILayerFormat(layer.MediaType)
		if !ok {
			return PatchedOciImageContentsValue[TMetadata]{}, fmt.Errorf("%s: layer %d has unsupported media type %#v", manifestDescription, i, layer.MediaType)
		}
		layerSHA256, err := layer.getSHA256()
		if err != nil {
			return PatchedOciImageContentsValue[TMetadata]{}, fmt.Errorf("%s: layer %d: %w", manifestDescription, i, err)
		}
		layerFile := e.GetHTTPFileContentsValue(getOCIFileContentsKey[TMetadata](imageManifest, "blobs", layerSHA256))
		if !layerFile.IsSet() {
			missingDependencies = true
			continue
		}
		if !layerFile.Message.GetExists().IsSet() {
			return PatchedOciImageContentsValue[TMetadata]{}, fmt.Errorf("%s: layer %s does not exist", manifestDescription, layer.Digest)
		}
		layerFiles = append(layerFiles, layerFile)
		layerFormats = append(layerFormats, format)
	}
	if missingDependencies {
		return PatchedOciImageContentsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	layerContents := make([]model_core.Message[model_analysis_pb.ArchiveContents_ValueView, TReference], 0, len(layerFiles))
	for i, layerFile := range layerFiles {
		v := e.GetArchiveContentsValue(
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.ArchiveContents_KeyBuilder {
				return (&model_analysis_pb.ArchiveContents_KeyBuilder{}).
					SetArchive(model_core.Patch(e, model_core.Nested(layerFile, layerFile.Message.GetExists().GetContents())).Merge(patcher)).
					SetExtractOptions((&model_analysis_pb.ExtractOptionsBuilder{}).
						SetFormat(layerFormats[i]).
						Build()).
					SetOciWhiteouts(true)
			}),
		)
		if !v.IsSet() {
			missingDependencies = true
			continue
		}
		layerContents = append(layerContents, v)
	}
	if missingDependencies {
		return PatchedOciImageContentsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Merge the layers, starting with the top layer, which is
	// listed last.
	var rootDirectory model_filesystem.MergedDirectory[TReference]
	for i := len(layerContents) - 1; i >= 0; i-- {
		whiteouts, err := newOCIOverlayWhiteouts(layerContents[i])
		if err != nil {
			return PatchedOciImageContentsValue[TMetadata]{}, fmt.Errorf("%s: layer %s: %w", manifestDescription, manifest.Layers[i].Digest, err)
		}
		if err := rootDirectory.MergeOverlayLayer(model_core.Nested(layerContents[i], layerContents[i].Message.GetContents()), whiteouts); err != nil {
			return PatchedOciImageContentsValue[TMetadata]{}, fmt.Errorf("%s: layer %s: %w", manifestDescription, manifest.Layers[i].Digest, err)
		}
	}
	createdRootDirectory, err := model_filesystem.CreateMergedDirectory(
		ctx,
		directoryReaders.DirectoryEntries,
		directoryCreationParameters,
		e,
		model_filesystem.MergeConflictPolicyOverlay,
		&rootDirectory,
	)
	if err != nil {
		return PatchedOciImageContentsValue[TMetadata]{}, fmt.Errorf("failed to merge layers of %s: %w", manifestDescription, err)
	}
	contentsReference, err := createdRootDirectory.CaptureDirectoryReference(ctx, directoryCreationParameters, e)
	if err != nil {
		return PatchedOciImageContentsValue[TMetadata]{}, err
	}
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.OciImageContents_ValueBuilder {
		return (&model_analysis_pb.OciImageContents_ValueBuilder{}).
			SetContents(contentsReference.Merge(patcher).Build())
	}), nil
}

// OciImageContentsEnvironmentForTesting is used to generate mocks for
// testing ComputeOciImageContentsValue().
type OciImageContentsEnvironmentForTesting OciImageContentsEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
