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

func TestSourceTree(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	file := func(name string) *testFileNode {
		return &testFileNode{Name: name, Properties: &model_filesystem_pb.FilePropertiesBuilder{}}
	}

	// Source tree of repo "myrepo+", which also contains the parts
	// of "otherrepo+" that its symbolic links can reach. It is
	// returned as the value of the parent of any path that is
	// requested. As it is a closed superset of the actual value of
	// the parent, narrowing it yields the same results.
	parentRootDirectory := func() []*model_filesystem_pb.DirectoryEntryBuilder {
		return withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("file1"), file("file2"), file("file3")},
					Symlinks: []*testSymlinkNode{
						{Name: "dangling", Target: "dir1/nested/missing"},
						{Name: "loop", Target: "loop"},
					},
				}),
				directoryNode("dir1", withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "dir2", Target: "../dir2"},
							{Name: "file1", Target: "../file1"},
							{Name: "file5", Target: "../../otherrepo+/file5"},
							{Name: "missing", Target: "../../otherrepo+/missing"},
						},
					}),
					directoryNode("nested", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "file3", Target: "../../file3"},
						},
					})),
				)),
				directoryNode("dir2", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "file2", Target: "../file2"},
						{Name: "self", Target: "."},
					},
				})),
			)),
			directoryNode("otherrepo+", newTestDirectory(&testLeaves{
				Files: []*testFileNode{file("file5")},
			})),
		)
	}

	compute := func(t *testing.T, keyPath, parentPath string) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], error) {
		e := NewMockSourceTreeEnvironmentForTesting(ctrl)
		if parentPath != "" {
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
				eqKey((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(parentPath)),
			).Return(newBuilderView[model_analysis_pb.SourceTree_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
				return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, parentRootDirectory(), (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
			}))
			e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
					return model_core.CreatedObjectTree(createdObject), nil
				}).AnyTimes()
		}
		return bct.computer.ComputeSourceTreeValue(
			ctx,
			testBuilderView[model_analysis_pb.SourceTree_KeyView]((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(keyPath)),
			e,
		)
	}

	requireValue := func(t *testing.T, keyPath, parentPath string, want []*model_filesystem_pb.DirectoryEntryBuilder) {
		t.Helper()
		value, err := compute(t, keyPath, parentPath)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, want, (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		}, value)
		value.Discard()
	}

	t.Run("InvalidPath", func(t *testing.T) {
		// Keys must be in canonical form. In particular, they
		// may not have a trailing slash, as that would cause
		// the same path to be captured under multiple keys.
		for _, keyPath := range []string{"myrepo+/", "myrepo+//file1", "myrepo+/./file1", "myrepo+/dir1/..", "myrepo+/dir1/", "myrepo+/dir1/nested/"} {
			_, err := compute(t, keyPath, "")
			require.ErrorContains(t, err, "invalid path component", keyPath)
		}
	})

	t.Run("File", func(t *testing.T) {
		requireValue(t, "myrepo+/file1", "myrepo+", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", newTestDirectory(&testLeaves{
				Files: []*testFileNode{file("file1")},
			})),
		))
	})

	t.Run("Directory", func(t *testing.T) {
		// Directories are copied in full, together with
		// anything that symbolic links contained in them can
		// reach, including files in other repos. Dangling
		// symbolic links are copied as is.
		requireValue(t, "myrepo+/dir1", "myrepo+", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("file1"), file("file2"), file("file3")},
				}),
				directoryNode("dir1", withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "dir2", Target: "../dir2"},
							{Name: "file1", Target: "../file1"},
							{Name: "file5", Target: "../../otherrepo+/file5"},
							{Name: "missing", Target: "../../otherrepo+/missing"},
						},
					}),
					directoryNode("nested", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "file3", Target: "../../file3"},
						},
					})),
				)),
				directoryNode("dir2", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "file2", Target: "../file2"},
						{Name: "self", Target: "."},
					},
				})),
			)),
			directoryNode("otherrepo+", newTestDirectory(&testLeaves{
				Files: []*testFileNode{file("file5")},
			})),
		))
	})

	t.Run("SymlinkToOtherRepo", func(t *testing.T) {
		requireValue(t, "myrepo+/dir1/file5", "myrepo+/dir1", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("dir1", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "file5", Target: "../../otherrepo+/file5"},
					},
				})),
			)),
			directoryNode("otherrepo+", newTestDirectory(&testLeaves{
				Files: []*testFileNode{file("file5")},
			})),
		))
	})

	t.Run("SymlinksInPath", func(t *testing.T) {
		// Symbolic links that need to be followed to reach the
		// requested path should be copied as well.
		requireValue(t, "myrepo+/dir1/dir2/file2", "myrepo+/dir1/dir2", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("file2")},
				}),
				directoryNode("dir1", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "dir2", Target: "../dir2"},
					},
				})),
				directoryNode("dir2", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "file2", Target: "../file2"},
					},
				})),
			)),
		))
	})

	t.Run("NonExistent", func(t *testing.T) {
		requireValue(t, "myrepo+/dir1/nonexistent", "myrepo+/dir1", newTestDirectory(emptyLeaves))
	})

	t.Run("ParentIsFile", func(t *testing.T) {
		requireValue(t, "myrepo+/file1/child", "myrepo+/file1", newTestDirectory(emptyLeaves))
	})

	t.Run("ParentIsDanglingSymlink", func(t *testing.T) {
		requireValue(t, "myrepo+/dangling/child", "myrepo+/dangling", newTestDirectory(emptyLeaves))
	})

	t.Run("DanglingSymlink", func(t *testing.T) {
		// If the path is a symbolic link whose target does not
		// exist, everything up to the point where resolution
		// fails should be retained, so that resolving the path
		// within the value fails in the same way.
		requireValue(t, "myrepo+/dangling", "myrepo+", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "dangling", Target: "dir1/nested/missing"},
					},
				}),
				directoryNode("dir1", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("nested", newTestDirectory(emptyLeaves)),
				)),
			)),
		))
	})

	t.Run("SymlinkLoop", func(t *testing.T) {
		requireValue(t, "myrepo+/loop", "myrepo+", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", newTestDirectory(&testLeaves{
				Symlinks: []*testSymlinkNode{
					{Name: "loop", Target: "loop"},
				},
			})),
		))
	})
}
