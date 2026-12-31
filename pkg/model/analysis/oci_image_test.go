package analysis_test

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/buildbarn/go-cdc"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// testOCIRegistry contains the manifests and blobs of a registry,
// keyed by their SHA-256 hash.
type testOCIRegistry map[[sha256.Size]byte][]byte

func (r testOCIRegistry) add(data []byte) []byte {
	hash := sha256.Sum256(data)
	r[hash] = data
	return hash[:]
}

func (r testOCIRegistry) addJSON(t *testing.T, value any) []byte {
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return r.add(data)
}

func testOCIDigest(hash []byte) string {
	return "sha256:" + hex.EncodeToString(hash)
}

func testOCIImageReference(hash []byte) *model_analysis_pb.OciImageReferenceBuilder {
	return (&model_analysis_pb.OciImageReferenceBuilder{}).
		SetRegistry("registry.example.com").
		SetRepository("p/img").
		SetManifestSha256(hash)
}

// testOCIFileContentsKey returns the key of HTTPFileContents that is
// expected to be requested for a manifest or blob. The integrity
// causes the fetcher to reject files whose contents don't match the
// hash.
func testOCIFileContentsKey(kind string, hash []byte) *model_analysis_pb.HttpFileContents_KeyBuilder {
	return (&model_analysis_pb.HttpFileContents_KeyBuilder{}).
		SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
			SetTarget((&model_fetch_pb.TargetBuilder{}).
				SetUrls(protorecord.BuildRepeatedString(fmt.Sprintf("oci://registry.example.com/p/img/%s/%s", kind, testOCIDigest(hash)))).
				SetIntegrity((&model_fetch_pb.SubresourceIntegrityBuilder{}).
					SetHashAlgorithm(model_fetch_pb.SubresourceIntegrity_SHA256).
					SetHash(hash).
					Build()).
				Build()).
			Build())
}

// eqOCIFileContentsKey matches the key of HTTPFileContents for a
// manifest or blob of a registry, which contains a message and is thus
// accompanied by its outgoing references.
func eqOCIFileContentsKey(kind string, hash []byte) gomock.Matcher {
	return eqPatchedBuilder(func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.HttpFileContents_KeyBuilder {
		return testOCIFileContentsKey(kind, hash)
	})
}

// newOCIFileContentsValue returns the value of HTTPFileContents for a
// manifest or blob of a registry, as the fetcher would.
func (bct *baseComputerTester) newOCIFileContentsValue(ctx context.Context, t *testing.T, data []byte) model_core.Message[model_analysis_pb.HttpFileContents_ValueView, model_core.CreatedObjectTree] {
	capturer := createdObjectTreeCapturer{}
	fileContents, err := model_filesystem.CreateFileMerkleTree(
		ctx,
		bct.newFileCreationParameters(),
		cdc.NewBytesPeeker(data),
		model_filesystem.NewSimpleFileMerkleTreeCapturer[model_core.CreatedObjectTree](capturer),
	)
	require.NoError(t, err)
	fileContentsMessage := model_core.Unpatch(capturer, fileContents).Decay()
	return testMessageBuilderView[model_analysis_pb.HttpFileContents_ValueView](model_core.Nested(fileContentsMessage, (&model_analysis_pb.HttpFileContents_ValueBuilder{}).
		SetExists((&model_fetch_pb.Result_SuccessBuilder{}).
			SetContents(protorecordtest.EmbedWithSameLinks(fileContentsMessage.Message)).
			Build())))
}

// newTestIndexPlatforms returns the platforms of the entries of an
// image index, each consisting of an operating system, architecture
// and variant.
func newTestIndexPlatforms(platforms ...[3]string) protorecord.Built[model_analysis_pb.OciImageManifest_Value_IndexPlatformsView] {
	var builtPlatforms []protorecord.Built[model_analysis_pb.OciPlatformView]
	for _, platform := range platforms {
		builtPlatforms = append(builtPlatforms, (&model_analysis_pb.OciPlatformBuilder{}).
			SetOs(platform[0]).
			SetArchitecture(platform[1]).
			SetVariant(platform[2]).
			Build())
	}
	return (&model_analysis_pb.OciImageManifest_Value_IndexPlatformsBuilder{}).
		SetPlatforms(protorecord.BuildRepeatedMessage(builtPlatforms...)).
		Build()
}

func TestOciImageManifest(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	registry := testOCIRegistry{}
	manifestHash := registry.addJSON(t, map[string]any{
		"mediaType": "application/vnd.oci.image.manifest.v1+json",
		"layers":    []any{},
	})
	manifestWithoutMediaTypeHash := registry.addJSON(t, map[string]any{
		"layers": []any{},
	})
	entries := []any{
		map[string]any{"digest": testOCIDigest([]byte("0123456789abcdef0123456789abcdef")), "platform": map[string]any{"os": "linux", "architecture": "amd64"}},
		map[string]any{"digest": testOCIDigest([]byte("1123456789abcdef0123456789abcdef")), "platform": map[string]any{"os": "linux", "architecture": "arm64", "variant": "v8"}},
		map[string]any{"digest": testOCIDigest([]byte("2123456789abcdef0123456789abcdef")), "platform": map[string]any{"os": "linux", "architecture": "arm", "variant": "v7"}},
		map[string]any{"digest": testOCIDigest([]byte("3123456789abcdef0123456789abcdef")), "platform": map[string]any{"os": "linux", "architecture": "ppc64le"}},
		map[string]any{"digest": testOCIDigest([]byte("4123456789abcdef0123456789abcdef")), "platform": map[string]any{"os": "unknown", "architecture": "unknown"}},
	}
	indexHash := registry.addJSON(t, map[string]any{
		"mediaType": "application/vnd.oci.image.index.v1+json",
		"manifests": entries,
	})
	dockerManifestListHash := registry.addJSON(t, map[string]any{
		"mediaType": "application/vnd.docker.distribution.manifest.list.v2+json",
		"manifests": entries,
	})
	indexWithoutMediaTypeHash := registry.addJSON(t, map[string]any{
		"manifests": entries,
	})
	neitherHash := registry.addJSON(t, map[string]any{
		"schemaVersion": 2,
	})

	computeOCIImageManifest := func(t *testing.T, hash []byte, os, architecture, variant string) (model_analysis.PatchedOciImageManifestValue[model_core.CreatedObjectTree], error) {
		e := NewMockOciImageManifestEnvironmentForTesting(ctrl)
		e.EXPECT().GetFileAccessParametersObject(eqKey(&model_analysis_pb.FileAccessParameters_KeyBuilder{})).
			Return(bct.newFileReader(), true)
		var hashArray [sha256.Size]byte
		copy(hashArray[:], hash)
		e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("manifests", hash)).
			Return(bct.newOCIFileContentsValue(ctx, t, registry[hashArray]))
		key := (&model_analysis_pb.OciImageManifest_KeyBuilder{}).
			SetImage(testOCIImageReference(hash).Build())
		if os != "" {
			key.SetPlatform(
				(&model_analysis_pb.OciPlatformBuilder{}).
					SetOs(os).
					SetArchitecture(architecture).
					SetVariant(variant).
					Build(),
			)
		}
		return bct.computer.ComputeOciImageManifestValue(
			ctx,
			testBuilderView[model_analysis_pb.OciImageManifest_KeyView](key),
			e,
		)
	}
	requireImageManifest := func(t *testing.T, hash []byte, value model_analysis.PatchedOciImageManifestValue[model_core.CreatedObjectTree]) {
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageManifest_ValueBuilder {
			return (&model_analysis_pb.OciImageManifest_ValueBuilder{}).SetImageManifest(testOCIImageReference(hash).Build())
		}, value)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockOciImageManifestEnvironmentForTesting(ctrl)
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(bct.newFileReader(), true)
		e.EXPECT().GetHTTPFileContentsValue(gomock.Any()).
			Return(model_core.Message[model_analysis_pb.HttpFileContents_ValueView, model_core.CreatedObjectTree]{})
		_, err := bct.computer.ComputeOciImageManifestValue(
			ctx,
			testBuilderView[model_analysis_pb.OciImageManifest_KeyView](
				(&model_analysis_pb.OciImageManifest_KeyBuilder{}).SetImage(testOCIImageReference(manifestHash).Build()),
			),
			e,
		)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("ImageManifest", func(t *testing.T) {
		// An image manifest is used as is. The platform does
		// not need to be provided.
		for _, hash := range [][]byte{manifestHash, manifestWithoutMediaTypeHash} {
			value, err := computeOCIImageManifest(t, hash, "", "", "")
			require.NoError(t, err)
			requireImageManifest(t, hash, value)

			value, err = computeOCIImageManifest(t, hash, "linux", "s390x", "")
			require.NoError(t, err)
			requireImageManifest(t, hash, value)
		}
	})

	t.Run("ImageIndex", func(t *testing.T) {
		for _, hash := range [][]byte{indexHash, dockerManifestListHash, indexWithoutMediaTypeHash} {
			for _, testCase := range []struct {
				os, architecture, variant string
				entry                     int
			}{
				{"linux", "amd64", "", 0},
				{"linux", "arm64", "v8", 1},
				{"linux", "arm", "v7", 2},
				{"linux", "ppc64le", "", 3},
				// Entries without a variant match
				// any variant.
				{"linux", "ppc64le", "power9", 3},
			} {
				value, err := computeOCIImageManifest(t, hash, testCase.os, testCase.architecture, testCase.variant)
				require.NoError(t, err)
				requireImageManifest(t, []byte(fmt.Sprintf("%d123456789abcdef0123456789abcdef", testCase.entry)), value)
			}
		}
	})

	requireIndexPlatforms := func(t *testing.T, value model_analysis.PatchedOciImageManifestValue[model_core.CreatedObjectTree]) {
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageManifest_ValueBuilder {
			return (&model_analysis_pb.OciImageManifest_ValueBuilder{}).SetIndexPlatforms(newTestIndexPlatforms(
				[3]string{"linux", "amd64", ""},
				[3]string{"linux", "arm64", "v8"},
				[3]string{"linux", "arm", "v7"},
				[3]string{"linux", "ppc64le", ""},
				[3]string{"unknown", "unknown", ""},
			))
		}, value)
	}

	t.Run("NoMatchingEntry", func(t *testing.T) {
		// If no entry matches the platform, the platforms of
		// the entries should be returned, so that the caller
		// can explain how to choose one.
		for _, platform := range [][3]string{
			{"linux", "arm64", "v9"},
			{"windows", "amd64", ""},
		} {
			value, err := computeOCIImageManifest(t, indexHash, platform[0], platform[1], platform[2])
			require.NoError(t, err)
			requireIndexPlatforms(t, value)
		}
	})

	t.Run("NoPlatform", func(t *testing.T) {
		// An entry of an index can only be chosen if the
		// platform is known.
		value, err := computeOCIImageManifest(t, indexHash, "", "", "")
		require.NoError(t, err)
		requireIndexPlatforms(t, value)
	})

	t.Run("Neither", func(t *testing.T) {
		_, err := computeOCIImageManifest(t, neitherHash, "linux", "amd64", "")
		require.EqualError(t, err, "manifest registry.example.com/p/img@"+testOCIDigest(neitherHash)+": manifest is neither an image index nor an image manifest")
	})
}

func TestOciImageContents(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// An image consisting of three layers. The top layer deletes a
	// file of the bottom layer, and replaces the contents of a
	// directory.
	registry := testOCIRegistry{}
	bottomLayer := newTestTarball(t, newGzipCompressor, []testArchiveEntry{
		{name: "etc/", typeflag: tar.TypeDir},
		{name: "etc/passwd", typeflag: tar.TypeReg, body: "root"},
		{name: "etc/hostname", typeflag: tar.TypeReg, body: "bottom"},
		{name: "usr/bin/sh", typeflag: tar.TypeReg, mode: 0o755, body: "#!"},
		{name: "var/cache/old", typeflag: tar.TypeReg, body: "old"},
	})
	middleLayer := newTestTarball(t, newNopCompressor, []testArchiveEntry{
		{name: "etc/hostname", typeflag: tar.TypeReg, body: "middle"},
		{name: "usr/bin/cc", typeflag: tar.TypeSymlink, linkname: "gcc"},
	})
	topLayer := newTestTarball(t, newZstdCompressor, []testArchiveEntry{
		{name: "etc/.wh.passwd", typeflag: tar.TypeReg},
		{name: "var/cache/.wh..wh..opq", typeflag: tar.TypeReg},
		{name: "var/cache/new", typeflag: tar.TypeReg, body: "new"},
	})
	layers := []struct {
		mediaType string
		format    model_analysis_pb.ExtractOptions_Format
		data      []byte
	}{
		{"application/vnd.docker.image.rootfs.diff.tar.gzip", model_analysis_pb.ExtractOptions_TAR_GZ, bottomLayer},
		{"application/vnd.oci.image.layer.v1.tar", model_analysis_pb.ExtractOptions_TAR, middleLayer},
		{"application/vnd.oci.image.layer.v1.tar+zstd", model_analysis_pb.ExtractOptions_TAR_ZST, topLayer},
	}
	var layerDescriptors []any
	for _, layer := range layers {
		layerDescriptors = append(layerDescriptors, map[string]any{
			"mediaType": layer.mediaType,
			"digest":    testOCIDigest(registry.add(layer.data)),
			"size":      len(layer.data),
		})
	}
	manifestHash := registry.addJSON(t, map[string]any{
		"mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config":    map[string]any{"digest": testOCIDigest(registry.add([]byte("{}")))},
		"layers":    layerDescriptors,
	})

	newEnvironment := func(t *testing.T, manifestHash []byte) *MockOciImageContentsEnvironmentForTesting {
		e := NewMockOciImageContentsEnvironmentForTesting(ctrl)
		e.EXPECT().GetFileAccessParametersObject(eqKey(&model_analysis_pb.FileAccessParameters_KeyBuilder{})).
			Return(bct.newFileReader(), true).AnyTimes()
		e.EXPECT().GetDirectoryCreationParametersObject(eqKey(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})).
			Return(bct.newDirectoryCreationParameters(), true).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
				DirectoryEntries: newTestDirectoryEntriesReader(bct),
			}, true).AnyTimes()
		capturer := createdObjectTreeCapturer{}
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(capturer.CaptureCreatedObject).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).
			DoAndReturn(capturer.ReferenceObject).AnyTimes()
		return e
	}
	computeOCIImageContents := func(e *MockOciImageContentsEnvironmentForTesting, hash []byte) (model_analysis.PatchedOciImageContentsValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeOciImageContentsValue(
			ctx,
			testBuilderView[model_analysis_pb.OciImageContents_KeyView](
				(&model_analysis_pb.OciImageContents_KeyBuilder{}).SetImageManifest(testOCIImageReference(hash).Build()),
			),
			e,
		)
	}

	t.Run("MissingLayers", func(t *testing.T) {
		// All layers should be requested at once.
		e := newEnvironment(t, manifestHash)
		e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("manifests", manifestHash)).
			Return(bct.newOCIFileContentsValue(ctx, t, registry[[sha256.Size]byte(manifestHash)]))
		for _, layer := range layers {
			hash := sha256.Sum256(layer.data)
			e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("blobs", hash[:])).
				Return(model_core.Message[model_analysis_pb.HttpFileContents_ValueView, model_core.CreatedObjectTree]{})
		}
		_, err := computeOCIImageContents(e, manifestHash)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Success", func(t *testing.T) {
		e := newEnvironment(t, manifestHash)
		e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("manifests", manifestHash)).
			Return(bct.newOCIFileContentsValue(ctx, t, registry[[sha256.Size]byte(manifestHash)]))
		for _, layer := range layers {
			hash := sha256.Sum256(layer.data)
			layerFile := bct.newOCIFileContentsValue(ctx, t, layer.data)
			e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("blobs", hash[:])).
				Return(layerFile)

			// Layers should be extracted with whiteouts
			// enabled, using the format of their media
			// type.
			archiveContents := bct.computeArchiveContents(ctx, t, ctrl, layer.format, layer.data, true)
			require.NoError(t, archiveContents.err)
			e.EXPECT().GetArchiveContentsValue(eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ArchiveContents_KeyBuilder {
				return (&model_analysis_pb.ArchiveContents_KeyBuilder{}).
					SetArchive(model_core.Patch(createdObjectTreeCapturer{}, model_core.Nested(layerFile, layerFile.Message.GetExists().GetContents())).Merge(patcher)).
					SetExtractOptions((&model_analysis_pb.ExtractOptionsBuilder{}).SetFormat(layer.format).Build()).
					SetOciWhiteouts(true)
			})).Return(model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(archiveContents.value)).Decay())
		}

		value, err := computeOCIImageContents(e, manifestHash)
		require.NoError(t, err)
		m := model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(value)).Decay()
		require.Equal(t, map[string]string{
			"etc/":          "directory",
			"etc/hostname":  "file:middle",
			"usr/":          "directory",
			"usr/bin/":      "directory",
			"usr/bin/cc":    "symlink:gcc",
			"usr/bin/sh":    "executable:#!",
			"var/":          "directory",
			"var/cache/":    "directory",
			"var/cache/new": "file:new",
		}, bct.readDirectoryReference(ctx, t, model_core.Nested(m, m.Message.GetContents())))
	})

	t.Run("ImageIndex", func(t *testing.T) {
		indexHash := registry.addJSON(t, map[string]any{
			"mediaType": "application/vnd.oci.image.index.v1+json",
			"manifests": []any{map[string]any{"digest": testOCIDigest(manifestHash), "platform": map[string]any{"os": "linux", "architecture": "amd64"}}},
		})
		e := newEnvironment(t, indexHash)
		e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("manifests", indexHash)).
			Return(bct.newOCIFileContentsValue(ctx, t, registry[[sha256.Size]byte(indexHash)]))
		_, err := computeOCIImageContents(e, indexHash)
		require.EqualError(t, err, "manifest registry.example.com/p/img@"+testOCIDigest(indexHash)+" is an image index, while an image manifest was expected")
	})

	t.Run("UnsupportedLayer", func(t *testing.T) {
		hash := registry.addJSON(t, map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"layers":    []any{map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar+bzip2", "digest": testOCIDigest(manifestHash)}},
		})
		e := newEnvironment(t, hash)
		e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("manifests", hash)).
			Return(bct.newOCIFileContentsValue(ctx, t, registry[[sha256.Size]byte(hash)]))
		_, err := computeOCIImageContents(e, hash)
		require.EqualError(t, err, "manifest registry.example.com/p/img@"+testOCIDigest(hash)+": layer 0 has unsupported media type \"application/vnd.oci.image.layer.v1.tar+bzip2\"")
	})

	t.Run("UnsupportedDigest", func(t *testing.T) {
		hash := registry.addJSON(t, map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"layers":    []any{map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": "sha512:0123"}},
		})
		e := newEnvironment(t, hash)
		e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("manifests", hash)).
			Return(bct.newOCIFileContentsValue(ctx, t, registry[[sha256.Size]byte(hash)]))
		_, err := computeOCIImageContents(e, hash)
		require.EqualError(t, err, "manifest registry.example.com/p/img@"+testOCIDigest(hash)+": layer 0: digest \"sha512:0123\" does not use SHA-256")
	})
}

func TestOciImageConfig(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	registry := testOCIRegistry{}
	// addImage adds an image whose configuration contains the
	// provided properties to the registry, returning the hashes of
	// its configuration and its manifest.
	addImage := func(config map[string]any) ([]byte, []byte) {
		configHash := registry.addJSON(t, config)
		manifestHash := registry.addJSON(t, map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"config":    map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": testOCIDigest(configHash)},
			"layers":    []any{},
		})
		return configHash, manifestHash
	}
	newEnvironment := func(manifestHash []byte) *MockOciImageConfigEnvironmentForTesting {
		e := NewMockOciImageConfigEnvironmentForTesting(ctrl)
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(bct.newActionEncoders(), true)
		e.EXPECT().GetFileAccessParametersObject(eqKey(&model_analysis_pb.FileAccessParameters_KeyBuilder{})).
			Return(bct.newFileReader(), true)
		e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("manifests", manifestHash)).
			Return(bct.newOCIFileContentsValue(ctx, t, registry[[sha256.Size]byte(manifestHash)]))
		return e
	}
	computeImageConfig := func(e *MockOciImageConfigEnvironmentForTesting, configHash, manifestHash []byte) (model_analysis.PatchedOciImageConfigValue[model_core.CreatedObjectTree], error) {
		e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("blobs", configHash)).
			Return(bct.newOCIFileContentsValue(ctx, t, registry[[sha256.Size]byte(configHash)]))
		return bct.computer.ComputeOciImageConfigValue(
			ctx,
			testBuilderView[model_analysis_pb.OciImageConfig_KeyView](
				(&model_analysis_pb.OciImageConfig_KeyBuilder{}).SetImageManifest(testOCIImageReference(manifestHash).Build()),
			),
			e,
		)
	}
	// requireImageConfig requires that the value contains the
	// platform linux/arm64/v8 and the provided environment
	// variables, provided as alternating names and values.
	requireImageConfig := func(t *testing.T, environment []string, got model_analysis.PatchedOciImageConfigValue[model_core.CreatedObjectTree]) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageConfig_ValueBuilder {
			environmentVariables := make([]*model_command_pb.EnvironmentVariableListBuilder, 0, len(environment)/2)
			for i := 0; i < len(environment); i += 2 {
				environmentVariables = append(environmentVariables, (&model_command_pb.EnvironmentVariableListBuilder{}).SetLeaf(
					(&model_command_pb.EnvironmentVariableBuilder{}).
						SetName(environment[i]).
						SetValue(model_command.NewPlainStringTemplate(environment[i+1])).
						Build(),
				))
			}
			return setTestMessages(
				(&model_analysis_pb.OciImageConfig_ValueBuilder{}).
					SetPlatform((&model_analysis_pb.OciPlatformBuilder{}).
						SetOs("linux").
						SetArchitecture("arm64").
						SetVariant("v8").
						Build()),
				environmentVariables,
				(*model_analysis_pb.OciImageConfig_ValueBuilder).SetEnvironmentVariables,
			)
		}, got)
	}
	newConfig := func(env []string) map[string]any {
		config := map[string]any{
			"os":           "linux",
			"architecture": "arm64",
			"variant":      "v8",
		}
		if env != nil {
			config["config"] = map[string]any{"Env": env}
		}
		return config
	}

	t.Run("MissingDependency", func(t *testing.T) {
		configHash, manifestHash := addImage(newConfig([]string{"PATH=/usr/bin"}))
		e := newEnvironment(manifestHash)
		e.EXPECT().GetHTTPFileContentsValue(eqOCIFileContentsKey("blobs", configHash)).
			Return(model_core.Message[model_analysis_pb.HttpFileContents_ValueView, model_core.CreatedObjectTree]{})
		_, err := bct.computer.ComputeOciImageConfigValue(
			ctx,
			testBuilderView[model_analysis_pb.OciImageConfig_KeyView](
				(&model_analysis_pb.OciImageConfig_KeyBuilder{}).SetImageManifest(testOCIImageReference(manifestHash).Build()),
			),
			e,
		)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Success", func(t *testing.T) {
		// The environment variables should be sorted by name.
		// Values should be taken literally, also if they
		// contain "=" or look like they reference other
		// variables.
		configHash, manifestHash := addImage(newConfig([]string{
			"PATH=/usr/local/bin:/usr/bin",
			"HOME=/root",
			"EMPTY=",
			"OPTIONS=a=b",
			"JAVA_HOME=${PWD}/jdk",
		}))
		value, err := computeImageConfig(newEnvironment(manifestHash), configHash, manifestHash)
		require.NoError(t, err)
		requireImageConfig(t, []string{
			"EMPTY", "",
			"HOME", "/root",
			"JAVA_HOME", "${PWD}/jdk",
			"OPTIONS", "a=b",
			"PATH", "/usr/local/bin:/usr/bin",
		}, value)
	})

	t.Run("NoEnvironment", func(t *testing.T) {
		configHash, manifestHash := addImage(newConfig(nil))
		value, err := computeImageConfig(newEnvironment(manifestHash), configHash, manifestHash)
		require.NoError(t, err)
		requireImageConfig(t, nil, value)
	})

	t.Run("DuplicateName", func(t *testing.T) {
		// The last value of a name should be retained.
		configHash, manifestHash := addImage(newConfig([]string{"PATH=/bin", "HOME=/root", "PATH=/usr/bin"}))
		value, err := computeImageConfig(newEnvironment(manifestHash), configHash, manifestHash)
		require.NoError(t, err)
		requireImageConfig(t, []string{"HOME", "/root", "PATH", "/usr/bin"}, value)
	})

	t.Run("InvalidEnvironmentVariable", func(t *testing.T) {
		for _, entry := range []string{"PATH", "=/usr/bin"} {
			configHash, manifestHash := addImage(newConfig([]string{"HOME=/root", entry}))
			_, err := computeImageConfig(newEnvironment(manifestHash), configHash, manifestHash)
			require.EqualError(t, err, fmt.Sprintf("configuration of manifest registry.example.com/p/img@%s: environment variable %#v is not of the form <name>=<value>", testOCIDigest(manifestHash), entry))
		}
	})
}
