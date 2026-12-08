package analysis_test

import (
	"context"
	"testing"

	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestFilesInPackage(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	file := func(name string) *testFileNode {
		return &testFileNode{Name: name, Properties: &model_filesystem_pb.FilePropertiesBuilder{}}
	}
	executable := func(name string) *testFileNode {
		return &testFileNode{Name: name, Properties: (&model_filesystem_pb.FilePropertiesBuilder{}).SetIsExecutable(true)}
	}

	compute := func(t *testing.T, packageName, sourceTreePath string, sourceTree []*model_filesystem_pb.DirectoryEntryBuilder) (model_analysis.PatchedFilesInPackageValue[model_core.CreatedObjectTree], error) {
		e := NewMockFilesInPackageEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryCreationParametersObject(
			eqKey(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{}),
		).Return(bct.newDirectoryCreationParameters(), true)
		e.EXPECT().GetDirectoryAccessParametersObject(
			eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}),
		).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: model_parser.LookupParsedObjectReader(
				bct.parsedObjectPoolIngester,
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
			),
		}, true)
		e.EXPECT().GetSourceTreeValue(
			eqKey((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(sourceTreePath)),
		).Return(newBuilderView[model_analysis_pb.SourceTree_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, sourceTree, (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		}))
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
				return model_core.CreatedObjectTree(createdObject), nil
			}).AnyTimes()
		return bct.computer.ComputeFilesInPackageValue(
			ctx,
			testBuilderView[model_analysis_pb.FilesInPackage_KeyView]((&model_analysis_pb.FilesInPackage_KeyBuilder{}).SetPackage(packageName)),
			e,
		)
	}

	t.Run("Success", func(t *testing.T) {
		// SourceTree of package "@@myrepo+//pkg". The package
		// contains a nested package, and symbolic links pointing
		// to locations outside of the package. The SourceTree
		// also contains "myrepo+/unrelated", which is only
		// reachable through the nested package.
		value, err := compute(t, "@@myrepo+//pkg", "myrepo+/pkg", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("file_outside")},
				}),
				directoryNode("pkg", withDirectories(
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD"), executable("a.sh")},
						Symlinks: []*testSymlinkNode{
							{Name: "dangling", Target: "missing"},
							{Name: "self", Target: "."},
							{Name: "to_file", Target: "../file_outside"},
							{Name: "to_nested", Target: "nested"},
							{Name: "to_nested_deeper", Target: "nested/deeper"},
							{Name: "to_other", Target: "../../otherrepo+/dir"},
						},
					}),
					directoryNode("nested", withDirectories(
						newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("BUILD.bazel"), file("c.txt")},
							Symlinks: []*testSymlinkNode{
								{Name: "to_unrelated", Target: "../../unrelated"},
							},
						}),
						directoryNode("deeper", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("d.txt")},
						})),
					)),
					directoryNode("sub", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("b.txt")},
					})),
				)),
				directoryNode("unrelated", newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("u.txt")},
				})),
			)),
			directoryNode("otherrepo+", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("dir", withDirectories(
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("e.txt")},
					}),
					directoryNode("pkg2", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD"), file("f.txt")},
					})),
				)),
			)),
		))
		require.NoError(t, err)

		// Nested packages should only retain their BUILD
		// files, except for parts that are reachable through
		// symbolic links in the package. Everything that is
		// only reachable from within nested packages should be
		// omitted.
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FilesInPackage_ValueBuilder {
			return setTestMessages(&model_analysis_pb.FilesInPackage_ValueBuilder{}, withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("myrepo+", withDirectories(
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("file_outside")},
					}),
					directoryNode("pkg", withDirectories(
						newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("BUILD"), executable("a.sh")},
							Symlinks: []*testSymlinkNode{
								{Name: "dangling", Target: "missing"},
								{Name: "self", Target: "."},
								{Name: "to_file", Target: "../file_outside"},
								{Name: "to_nested", Target: "nested"},
								{Name: "to_nested_deeper", Target: "nested/deeper"},
								{Name: "to_other", Target: "../../otherrepo+/dir"},
							},
						}),
						directoryNode("nested", withDirectories(
							newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("BUILD.bazel")},
							}),
							directoryNode("deeper", newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("d.txt")},
							})),
						)),
						directoryNode("sub", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("b.txt")},
						})),
					)),
				)),
				directoryNode("otherrepo+", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("dir", withDirectories(
						newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("e.txt")},
						}),
						directoryNode("pkg2", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("BUILD")},
						})),
					)),
				)),
			), (*model_analysis_pb.FilesInPackage_ValueBuilder).SetRootDirectory)
		}, value)
		value.Discard()
	})

	t.Run("SymlinkedPackageDirectory", func(t *testing.T) {
		// The directory of the package may itself be a symbolic
		// link. Paths in it should be resolved relative to the
		// target.
		value, err := compute(t, "@@myrepo+//pkg", "myrepo+/pkg", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "pkg", Target: "real/pkg"},
					},
				}),
				directoryNode("real", withDirectories(
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("sibling"), file("unreachable")},
					}),
					directoryNode("pkg", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD")},
						Symlinks: []*testSymlinkNode{
							{Name: "to_sibling", Target: "../sibling"},
						},
					})),
				)),
			)),
		))
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FilesInPackage_ValueBuilder {
			return setTestMessages(&model_analysis_pb.FilesInPackage_ValueBuilder{}, withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("myrepo+", withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "pkg", Target: "real/pkg"},
						},
					}),
					directoryNode("real", withDirectories(
						newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("sibling")},
						}),
						directoryNode("pkg", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("BUILD")},
							Symlinks: []*testSymlinkNode{
								{Name: "to_sibling", Target: "../sibling"},
							},
						})),
					)),
				)),
			), (*model_analysis_pb.FilesInPackage_ValueBuilder).SetRootDirectory)
		}, value)
		value.Discard()
	})

	t.Run("NonExistent", func(t *testing.T) {
		// SourceTree returns an empty directory for paths that
		// don't exist.
		_, err := compute(t, "@@myrepo+//pkg", "myrepo+/pkg", newTestDirectory(emptyLeaves))
		require.EqualError(t, err, "package directory does not exist")
	})

	t.Run("RegularFile", func(t *testing.T) {
		_, err := compute(t, "@@myrepo+//pkg", "myrepo+/pkg", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", newTestDirectory(&testLeaves{
				Files: []*testFileNode{file("pkg")},
			})),
		))
		require.EqualError(t, err, "package directory does not exist")
	})
}
