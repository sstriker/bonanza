package analysis

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	"bonanza.build/pkg/storage/object"
)

// ociManifestMaximumSizeBytes is the maximum size of manifests and
// configurations of OCI images that are read.
const ociManifestMaximumSizeBytes = 4 << 20

// noReferences can be provided to protorecord.NewEmbedded() to embed
// messages that are known to not contain any references.
func noReferences(int) *int {
	panic("message was expected to not contain any references")
}

// ociPlatform is the platform of an OCI image, as stored in the
// "platform" field of entries of image indices and in image
// configurations.
type ociPlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant"`
}

// newOCIPlatform converts the Protobuf message of a platform to an
// ociPlatform.
func newOCIPlatform(platform model_analysis_pb.OciPlatformView) ociPlatform {
	return ociPlatform{
		OS:           platform.GetOs(),
		Architecture: platform.GetArchitecture(),
		Variant:      platform.GetVariant(),
	}
}

// build converts the platform to a Protobuf message.
func (p *ociPlatform) build() protorecord.Built[model_analysis_pb.OciPlatformView] {
	return (&model_analysis_pb.OciPlatformBuilder{}).
		SetOs(p.OS).
		SetArchitecture(p.Architecture).
		SetVariant(p.Variant).
		Build()
}

// matches returns whether an entry of an image index for this platform
// is chosen for a requested platform. Entries whose variant is not set
// match any variant.
func (p *ociPlatform) matches(requested *ociPlatform) bool {
	return p.OS == requested.OS && p.Architecture == requested.Architecture && (p.Variant == "" || p.Variant == requested.Variant)
}

// String returns the platform in the form "${os}/${architecture}" or
// "${os}/${architecture}/${variant}" (e.g., "linux/arm64/v8").
func (p *ociPlatform) String() string {
	if p.Variant == "" {
		return p.OS + "/" + p.Architecture
	}
	return p.OS + "/" + p.Architecture + "/" + p.Variant
}

// ociDescriptor refers to a manifest or blob from within a manifest.
//
// https://github.com/opencontainers/image-spec/blob/main/descriptor.md
type ociDescriptor struct {
	MediaType string       `json:"mediaType"`
	Digest    string       `json:"digest"`
	Platform  *ociPlatform `json:"platform"`
}

// getSHA256 returns the SHA-256 hash of the manifest or blob that the
// descriptor refers to. Only SHA-256 is supported, as the fetcher can
// only verify fetched files against hashes of that algorithm.
func (d *ociDescriptor) getSHA256() ([]byte, error) {
	digestHex, ok := strings.CutPrefix(d.Digest, "sha256:")
	if !ok {
		return nil, fmt.Errorf("digest %#v does not use SHA-256", d.Digest)
	}
	digest, err := hex.DecodeString(digestHex)
	if err != nil || len(digest) != 32 {
		return nil, fmt.Errorf("invalid digest %#v", d.Digest)
	}
	return digest, nil
}

// ociManifest contains the fields of an OCI image index or image
// manifest, in either the OCI or the Docker format.
//
// https://github.com/opencontainers/image-spec/blob/main/image-index.md
// https://github.com/opencontainers/image-spec/blob/main/manifest.md
type ociManifest struct {
	MediaType string          `json:"mediaType"`
	Manifests []ociDescriptor `json:"manifests"`
	Config    *ociDescriptor  `json:"config"`
	Layers    []ociDescriptor `json:"layers"`
}

// isIndex returns whether the manifest is an image index or an image
// manifest. As the fetcher does not return the content type of the
// response, this is derived from the media type contained in the
// manifest. Older manifests may lack it, in which case the presence of
// its fields is used.
func (m *ociManifest) isIndex() (bool, error) {
	switch m.MediaType {
	case "application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json":
		return true, nil
	case "application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json":
		return false, nil
	case "":
		if m.Manifests != nil {
			return true, nil
		}
		if m.Layers != nil {
			return false, nil
		}
		return false, errors.New("manifest is neither an image index nor an image manifest")
	default:
		return false, fmt.Errorf("manifest has unsupported media type %#v", m.MediaType)
	}
}

// getOCIFileContentsKey returns the key of HTTPFileContents for a
// manifest or blob stored in the repository of an image. The fetcher
// verifies the file against the provided SHA-256 hash, so that every
// fetched byte is verified against the hash that the build pins.
func getOCIFileContentsKey[TMetadata model_core.ReferenceMetadata](image model_analysis_pb.OciImageReferenceView, kind string, sha256 []byte) model_core.PatchedMessage[*model_analysis_pb.HttpFileContents_KeyBuilder, TMetadata] {
	return model_core.NewSimplePatchedMessage[TMetadata]((&model_analysis_pb.HttpFileContents_KeyBuilder{}).
		SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
			SetTarget((&model_fetch_pb.TargetBuilder{}).
				SetUrls(protorecord.BuildRepeatedString(
					fmt.Sprintf("oci://%s/%s/%s/sha256:%s", image.GetRegistry(), image.GetRepository(), kind, hex.EncodeToString(sha256)),
				)).
				SetIntegrity((&model_fetch_pb.SubresourceIntegrityBuilder{}).
					SetHashAlgorithm(model_fetch_pb.SubresourceIntegrity_SHA256).
					SetHash(sha256).
					Build()).
				Build()).
			Build()))
}

// readOCIJSON reads a manifest or configuration of an OCI image that
// was fetched, and parses it.
func readOCIJSON[TReference object.BasicReference](ctx context.Context, fileReader *model_filesystem.FileReader[TReference], fileContents model_core.Message[model_analysis_pb.HttpFileContents_ValueView, TReference], description string, out any) error {
	exists := fileContents.Message.GetExists()
	if !exists.IsSet() {
		return fmt.Errorf("%s does not exist", description)
	}
	entry, err := model_filesystem.NewFileContentsEntry(model_core.Nested(fileContents, exists.GetContents()))
	if err != nil {
		return fmt.Errorf("invalid file contents of %s: %w", description, err)
	}
	if sizeBytes := entry.GetEndBytes(); sizeBytes > ociManifestMaximumSizeBytes {
		return fmt.Errorf("%s is %d bytes in size, which exceeds the permitted maximum of %d bytes", description, sizeBytes, ociManifestMaximumSizeBytes)
	}
	data, err := fileReader.FileReadAll(ctx, entry)
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", description, err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("failed to parse %s: %w", description, err)
	}
	return nil
}

// readOCIManifest reads an image index or image manifest that was
// fetched, and parses it. It also returns whether it is an image
// index.
func readOCIManifest[TReference object.BasicReference](ctx context.Context, fileReader *model_filesystem.FileReader[TReference], manifestFile model_core.Message[model_analysis_pb.HttpFileContents_ValueView, TReference], manifestDescription string) (*ociManifest, bool, error) {
	var manifest ociManifest
	if err := readOCIJSON(ctx, fileReader, manifestFile, manifestDescription, &manifest); err != nil {
		return nil, false, err
	}
	isIndex, err := manifest.isIndex()
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", manifestDescription, err)
	}
	return &manifest, isIndex, nil
}

// readOCIImageManifest is identical to readOCIManifest(), except that
// it fails if the manifest is an image index.
func readOCIImageManifest[TReference object.BasicReference](ctx context.Context, fileReader *model_filesystem.FileReader[TReference], manifestFile model_core.Message[model_analysis_pb.HttpFileContents_ValueView, TReference], manifestDescription string) (*ociManifest, error) {
	manifest, isIndex, err := readOCIManifest(ctx, fileReader, manifestFile, manifestDescription)
	if err != nil {
		return nil, err
	}
	if isIndex {
		return nil, fmt.Errorf("%s is an image index, while an image manifest was expected", manifestDescription)
	}
	return manifest, nil
}

// getOCIManifestDescription returns a description of the manifest
// that an OciImageReference refers to, for use in error messages.
func getOCIManifestDescription(reference model_analysis_pb.OciImageReferenceView) string {
	return fmt.Sprintf("manifest %s/%s@sha256:%s", reference.GetRegistry(), reference.GetRepository(), hex.EncodeToString(reference.GetManifestSha256()))
}
