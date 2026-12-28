package analysis_test

import (
	"archive/tar"
	"crypto/sha256"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// newTestRepoPlatformValue returns the value of RegisteredRepoPlatform
// for a repo platform without workers.
func newTestRepoPlatformValue(repoPlatform *model_analysis_pb.RepoPlatformBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree] {
	return newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
		return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(repoPlatform.Build())
	})
}

func TestRepoPlatformHasImage(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	key := testBuilderView[model_analysis_pb.RepoPlatformHasImage_KeyView](
		(&model_analysis_pb.RepoPlatformHasImage_KeyBuilder{}).SetRepoPlatformName("linux"),
	)
	for _, testCase := range []struct {
		repoPlatform *model_analysis_pb.RepoPlatformBuilder
		hasImage     bool
	}{
		{&model_analysis_pb.RepoPlatformBuilder{}, false},
		{(&model_analysis_pb.RepoPlatformBuilder{}).SetExecPkixPublicKey([]byte("key")), false},
		{(&model_analysis_pb.RepoPlatformBuilder{}).SetContainerImage(testOCIImageReference(make([]byte, 32)).Build()), true},
	} {
		e := NewMockRepoPlatformHasImageEnvironmentForTesting(ctrl)
		e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("linux"))).
			Return(newTestRepoPlatformValue(testCase.repoPlatform))
		value, err := bct.computer.ComputeRepoPlatformHasImageValue(ctx, key, e)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformHasImage_ValueBuilder {
			return (&model_analysis_pb.RepoPlatformHasImage_ValueBuilder{}).SetHasImage(testCase.hasImage)
		}, value)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockRepoPlatformHasImageEnvironmentForTesting(ctrl)
		e.EXPECT().GetRegisteredRepoPlatformValue(gomock.Any()).
			Return(model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{})
		_, err := bct.computer.ComputeRepoPlatformHasImageValue(ctx, key, e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}

func TestRepoPlatformRoot(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	indexHash := sha256.Sum256([]byte("index"))
	manifestHash := sha256.Sum256([]byte("manifest"))
	key := testBuilderView[model_analysis_pb.RepoPlatformRoot_KeyView](
		(&model_analysis_pb.RepoPlatformRoot_KeyBuilder{}).SetRepoPlatformName("linux"),
	)
	// computeRepoPlatformRoot lets OciImageContents return the
	// contents of a tarball.
	computeRepoPlatformRoot := func(t *testing.T, entries []testArchiveEntry) (model_analysis.PatchedRepoPlatformRootValue[model_core.CreatedObjectTree], model_core.Message[model_analysis_pb.ArchiveContents_ValueView, model_core.CreatedObjectTree], error) {
		archiveContents := bct.computeArchiveContents(ctx, t, ctrl, model_analysis_pb.ExtractOptions_TAR, newTestTarball(t, newNopCompressor, entries), true)
		require.NoError(t, archiveContents.err)
		archiveContentsValue := model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(archiveContents.value)).Decay()

		e := NewMockRepoPlatformRootEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
				DirectoryEntries: newTestDirectoryEntriesReader(bct),
			}, true)
		e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("linux"))).
			Return(newTestRepoPlatformValue((&model_analysis_pb.RepoPlatformBuilder{}).SetContainerImage(testOCIImageReference(indexHash[:]).Build())))
		e.EXPECT().GetOciImageManifestValue(eqKey((&model_analysis_pb.OciImageManifest_KeyBuilder{}).SetImage(testOCIImageReference(indexHash[:]).Build()))).
			Return(newBuilderView[model_analysis_pb.OciImageManifest_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageManifest_ValueBuilder {
				return (&model_analysis_pb.OciImageManifest_ValueBuilder{}).SetImageManifest(testOCIImageReference(manifestHash[:]).Build())
			}))
		e.EXPECT().GetOciImageContentsValue(eqKey((&model_analysis_pb.OciImageContents_KeyBuilder{}).SetImageManifest(testOCIImageReference(manifestHash[:]).Build()))).
			Return(testMessageBuilderView[model_analysis_pb.OciImageContents_ValueView](model_core.Nested(archiveContentsValue, (&model_analysis_pb.OciImageContents_ValueBuilder{}).
				SetContents(protorecord.NewEmbedded(archiveContentsValue.Message.GetContents(), func(oldIndex int) *int { return &oldIndex })))))
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(createdObjectTreeCapturer{}.CaptureExistingObject).AnyTimes()
		value, err := bct.computer.ComputeRepoPlatformRootValue(ctx, key, e)
		return value, archiveContentsValue, err
	}

	t.Run("Success", func(t *testing.T) {
		// The root directory of the image should be returned
		// as is.
		value, archiveContentsValue, err := computeRepoPlatformRoot(t, []testArchiveEntry{
			{name: "etc/os-release", typeflag: tar.TypeReg, body: "ID=alpine"},
		})
		require.NoError(t, err)
		m := model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(value)).Decay()
		require.Equal(t,
			bct.readDirectoryReference(ctx, t, model_core.Nested(archiveContentsValue, archiveContentsValue.Message.GetContents())),
			bct.readDirectoryReference(ctx, t, model_core.Nested(m, m.Message.GetRoot())),
		)
	})

	t.Run("InputRootInImage", func(t *testing.T) {
		// The input root is placed at /input_root, meaning the
		// image can't contain anything there.
		_, _, err := computeRepoPlatformRoot(t, []testArchiveEntry{
			{name: "input_root", typeflag: tar.TypeReg},
		})
		require.EqualError(t, err, "the container image of repo platform \"linux\" contains \"/input_root\", which is where the input root is placed")
	})

	t.Run("AnnouncedOperatingSystem", func(t *testing.T) {
		// If the image is an index, the entry is chosen using
		// the operating system that the repo platform announces.
		for _, testCase := range []struct {
			arch, architecture, variant string
		}{
			{"amd64", "amd64", ""},
			{"x86_64", "amd64", ""},
			{"aarch64", "arm64", "v8"},
			{"arm", "arm", "v7"},
			{"x86", "386", ""},
		} {
			e := NewMockRepoPlatformRootEnvironmentForTesting(ctrl)
			e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
				Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{}, true)
			e.EXPECT().GetRegisteredRepoPlatformValue(gomock.Any()).
				Return(newTestRepoPlatformValue((&model_analysis_pb.RepoPlatformBuilder{}).
					SetContainerImage(testOCIImageReference(indexHash[:]).Build()).
					SetOperatingSystem((&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).SetArch(testCase.arch).SetName("linux").Build())))
			e.EXPECT().GetOciImageManifestValue(eqKey((&model_analysis_pb.OciImageManifest_KeyBuilder{}).
				SetImage(testOCIImageReference(indexHash[:]).Build()).
				SetPlatform((&model_analysis_pb.OciPlatformBuilder{}).
					SetOs("linux").
					SetArchitecture(testCase.architecture).
					SetVariant(testCase.variant).
					Build()))).
				Return(model_core.Message[model_analysis_pb.OciImageManifest_ValueView, model_core.CreatedObjectTree]{})
			_, err := bct.computer.ComputeRepoPlatformRootValue(ctx, key, e)
			require.Equal(t, evaluation.ErrMissingDependency, err)
		}
	})

	t.Run("ImageIndex", func(t *testing.T) {
		// If the operating system that the repo platform
		// announces chooses no entry of the image index, the
		// error should name the flags and the values that
		// choose each entry, as the flags take the names of
		// Java's properties, as opposed to those of OCI.
		indexPlatforms := newTestIndexPlatforms(
			[3]string{"linux", "amd64", ""},
			[3]string{"linux", "arm64", "v8"},
			[3]string{"linux", "arm", "v6"},
			[3]string{"windows", "amd64", ""},
		)
		for _, testCase := range []struct {
			operatingSystem *model_analysis_pb.RepoPlatform_OperatingSystemBuilder
			platform        *model_analysis_pb.OciPlatformBuilder
			problem         string
		}{
			{
				nil,
				nil,
				", whose entry can only be chosen by providing --repo_platform_os_name=linux=<value> and --repo_platform_os_arch=linux=<value>",
			},
			{
				(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).SetArch("aarch64").SetName("mac os x"),
				nil,
				" without an entry for --repo_platform_os_name=linux=mac os x and --repo_platform_os_arch=linux=aarch64",
			},
			{
				(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).SetArch("arm64").SetName("linux"),
				nil,
				" without an entry for --repo_platform_os_name=linux=linux and --repo_platform_os_arch=linux=arm64",
			},
			{
				(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).SetArch("s390x").SetName("linux"),
				(&model_analysis_pb.OciPlatformBuilder{}).SetOs("linux").SetArchitecture("s390x"),
				" without an entry for --repo_platform_os_name=linux=linux and --repo_platform_os_arch=linux=s390x",
			},
		} {
			repoPlatform := (&model_analysis_pb.RepoPlatformBuilder{}).
				SetContainerImage(testOCIImageReference(indexHash[:]).Build())
			if testCase.operatingSystem != nil {
				repoPlatform.SetOperatingSystem(testCase.operatingSystem.Build())
			}
			imageManifestKey := (&model_analysis_pb.OciImageManifest_KeyBuilder{}).
				SetImage(testOCIImageReference(indexHash[:]).Build())
			if testCase.platform != nil {
				imageManifestKey.SetPlatform(testCase.platform.Build())
			}

			e := NewMockRepoPlatformRootEnvironmentForTesting(ctrl)
			e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
				Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{}, true)
			e.EXPECT().GetRegisteredRepoPlatformValue(gomock.Any()).
				Return(newTestRepoPlatformValue(repoPlatform))
			e.EXPECT().GetOciImageManifestValue(eqKey(imageManifestKey)).
				Return(newBuilderView[model_analysis_pb.OciImageManifest_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageManifest_ValueBuilder {
					return (&model_analysis_pb.OciImageManifest_ValueBuilder{}).SetIndexPlatforms(indexPlatforms)
				}))
			_, err := bct.computer.ComputeRepoPlatformRootValue(ctx, key, e)
			require.EqualError(t, err, "the container image of repo platform \"linux\" is an image index"+testCase.problem+", which take the names of Java's \"os.name\" and \"os.arch\" properties; values for its entries: linux/amd64 (linux, amd64 or x86_64), linux/arm64/v8 (linux, aarch64), linux/arm/v6 (no corresponding values), windows/amd64 (no corresponding values)")
		}

		// An image index without entries can't be used.
		e := NewMockRepoPlatformRootEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{}, true)
		e.EXPECT().GetRegisteredRepoPlatformValue(gomock.Any()).
			Return(newTestRepoPlatformValue((&model_analysis_pb.RepoPlatformBuilder{}).
				SetContainerImage(testOCIImageReference(indexHash[:]).Build())))
		e.EXPECT().GetOciImageManifestValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.OciImageManifest_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageManifest_ValueBuilder {
				return (&model_analysis_pb.OciImageManifest_ValueBuilder{}).SetIndexPlatforms(newTestIndexPlatforms())
			}))
		_, err := bct.computer.ComputeRepoPlatformRootValue(ctx, key, e)
		require.EqualError(t, err, "the container image of repo platform \"linux\" is an image index, whose entry can only be chosen by providing --repo_platform_os_name=linux=<value> and --repo_platform_os_arch=linux=<value>, which take the names of Java's \"os.name\" and \"os.arch\" properties; it has no entries")
	})

	t.Run("NoImage", func(t *testing.T) {
		e := NewMockRepoPlatformRootEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{}, true)
		e.EXPECT().GetRegisteredRepoPlatformValue(gomock.Any()).
			Return(newTestRepoPlatformValue(&model_analysis_pb.RepoPlatformBuilder{}))
		_, err := bct.computer.ComputeRepoPlatformRootValue(ctx, key, e)
		require.EqualError(t, err, "repo platform \"linux\" has no container image")
	})
}
