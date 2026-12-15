package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestFileTransitiveLoads(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const buildFileContents = "load(\":a.bzl\", \"a\")\n" +
		"load(\"@@rules+//:r.bzl\", \"r\")\n" +
		"load(\":a.bzl\", \"a2\")\n" +
		"a(name = \"x\")\n"

	newEnvironment := func(t *testing.T) *MockFileTransitiveLoadsEnvironmentForTesting {
		e := NewMockFileTransitiveLoadsEnvironmentForTesting(ctrl)
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(bct.newFileReader(), true).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: model_parser.LookupParsedObjectReader(
				bct.parsedObjectPoolIngester,
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
			),
		}, true).AnyTimes()
		e.EXPECT().GetSourceTreeValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.SourceTree_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
				return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, singleChildDirectoryContents(
					"main+",
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{{
							Name: "BUILD.bazel",
							Properties: (&model_filesystem_pb.FilePropertiesBuilder{}).
								SetContents((&model_filesystem_pb.FileContentsBuilder{}).
									SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
										SetChunkReference(attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[wellknown.BytesValueView] {
											return (&wellknown.BytesValueBuilder{}).SetValue([]byte(buildFileContents)).Build()
										})).Build()).
										SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).
											SetTotalSizeBytes(uint64(len(buildFileContents))).
											SetUtf8Stat(1).Build()).Build()).Build()),
						}},
					}),
				), (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
			})).AnyTimes()
		return e
	}
	compute := func(e *MockFileTransitiveLoadsEnvironmentForTesting, l string) (model_analysis_pb.FileTransitiveLoads_ValueView, error) {
		value, err := bct.computer.ComputeFileTransitiveLoadsValue(ctx, testBuilderView[model_analysis_pb.FileTransitiveLoads_KeyView]((&model_analysis_pb.FileTransitiveLoads_KeyBuilder{}).SetLabel(l)), e)
		if err != nil {
			return model_analysis_pb.FileTransitiveLoads_ValueView{}, err
		}
		return testBuilderView[model_analysis_pb.FileTransitiveLoads_ValueView](value.Message), nil
	}
	expectLoads := func(e *MockFileTransitiveLoadsEnvironmentForTesting, l string, transitiveLoads ...string) {
		e.EXPECT().GetFileTransitiveLoadsValue(
			eqKey((&model_analysis_pb.FileTransitiveLoads_KeyBuilder{}).SetLabel(l)),
		).Return(testMessageBuilderView[model_analysis_pb.FileTransitiveLoads_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			(&model_analysis_pb.FileTransitiveLoads_ValueBuilder{}).
				SetExists(true).
				SetTransitiveLoads(protorecord.BuildRepeatedString(transitiveLoads...)),
		))).AnyTimes()
	}

	t.Run("Loads", func(t *testing.T) {
		// Files loaded directly and through other files should
		// be returned, sorted and without duplicates.
		e := newEnvironment(t)
		expectLoads(e, "@@main+//:a.bzl", "@@main+//:b.bzl", "@@rules+//:r.bzl")
		expectLoads(e, "@@rules+//:r.bzl")

		value, err := compute(e, "@@main+//:BUILD.bazel")
		require.NoError(t, err)
		require.True(t, value.GetExists())
		require.Equal(t, []string{"@@main+//:a.bzl", "@@main+//:b.bzl", "@@rules+//:r.bzl"}, value.GetTransitiveLoads().ToSlice())
	})

	t.Run("DoesNotExist", func(t *testing.T) {
		// Callers use this to determine whether a package is
		// declared by BUILD.bazel or BUILD.
		e := newEnvironment(t)

		value, err := compute(e, "@@main+//:BUILD")
		require.NoError(t, err)
		require.False(t, value.GetExists())
	})

	t.Run("LoadedFileDoesNotExist", func(t *testing.T) {
		e := newEnvironment(t)
		e.EXPECT().GetFileTransitiveLoadsValue(
			eqKey((&model_analysis_pb.FileTransitiveLoads_KeyBuilder{}).SetLabel("@@main+//:a.bzl")),
		).Return(testMessageBuilderView[model_analysis_pb.FileTransitiveLoads_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			&model_analysis_pb.FileTransitiveLoads_ValueBuilder{},
		))).AnyTimes()
		expectLoads(e, "@@rules+//:r.bzl")

		_, err := compute(e, "@@main+//:BUILD.bazel")
		require.EqualError(t, err, "loaded file \"@@main+//:a.bzl\" does not exist")
	})
}
