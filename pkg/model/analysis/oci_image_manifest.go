package analysis

import (
	"context"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeOciImageManifestValue(ctx context.Context, key model_analysis_pb.OciImageManifest_KeyView, e OciImageManifestEnvironment[TReference, TMetadata]) (PatchedOciImageManifestValue[TMetadata], error) {
	image := key.GetImage()
	fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
	manifestFile := e.GetHTTPFileContentsValue(getOCIFileContentsKey[TMetadata](image, "manifests", image.GetManifestSha256()))
	if !gotFileReader || !manifestFile.IsSet() {
		return PatchedOciImageManifestValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	manifestDescription := getOCIManifestDescription(image)
	manifest, isIndex, err := readOCIManifest(ctx, fileReader, manifestFile, manifestDescription)
	if err != nil {
		return PatchedOciImageManifestValue[TMetadata]{}, err
	}
	if !isIndex {
		return model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.OciImageManifest_ValueBuilder{}).
				SetImageManifest(protorecord.NewEmbedded(image, noReferences)),
		), nil
	}

	// The image is an index. Pick the first entry that matches the
	// requested platform.
	requestedPlatform := key.GetPlatform()
	var requested *ociPlatform
	if requestedPlatform.IsSet() {
		p := newOCIPlatform(requestedPlatform)
		requested = &p
	}
	platforms := make([]protorecord.Built[model_analysis_pb.OciPlatformView], 0, len(manifest.Manifests))
	for _, entry := range manifest.Manifests {
		platform := entry.Platform
		if platform == nil {
			platform = &ociPlatform{}
		}
		if requested != nil && platform.matches(requested) {
			manifestSHA256, err := entry.getSHA256()
			if err != nil {
				return PatchedOciImageManifestValue[TMetadata]{}, fmt.Errorf("%s: entry for %s: %w", manifestDescription, platform, err)
			}
			return model_core.NewSimplePatchedMessage[TMetadata](
				(&model_analysis_pb.OciImageManifest_ValueBuilder{}).
					SetImageManifest((&model_analysis_pb.OciImageReferenceBuilder{}).
						SetRegistry(image.GetRegistry()).
						SetRepository(image.GetRepository()).
						SetManifestSha256(manifestSHA256).
						Build()),
			), nil
		}
		platforms = append(platforms, platform.build())
	}

	// No entry can be chosen. Return the platforms of the entries,
	// so that the caller can explain how to choose one.
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.OciImageManifest_ValueBuilder{}).
			SetIndexPlatforms(
				(&model_analysis_pb.OciImageManifest_Value_IndexPlatformsBuilder{}).
					SetPlatforms(protorecord.BuildRepeatedMessage(platforms...)).
					Build(),
			),
	), nil
}

// OciImageManifestEnvironmentForTesting is used to generate mocks for
// testing ComputeOciImageManifestValue().
type OciImageManifestEnvironmentForTesting OciImageManifestEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
