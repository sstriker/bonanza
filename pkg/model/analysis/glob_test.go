package analysis_test

import (
	"testing"

	"bonanza.build/pkg/glob"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestGlob(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	file := func(name string) *testFileNode {
		return &testFileNode{Name: name, Properties: &model_filesystem_pb.FilePropertiesBuilder{}}
	}

	compute := func(t *testing.T, packageName string, filesInPackage []*model_filesystem_pb.DirectoryEntryBuilder, includes []string, includeDirectories bool) (model_analysis.PatchedGlobValue[model_core.CreatedObjectTree], error) {
		e := NewMockGlobEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryAccessParametersObject(
			eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}),
		).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: model_parser.LookupParsedObjectReader(
				bct.parsedObjectPoolIngester,
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
			),
		}, true)
		e.EXPECT().GetFilesInPackageValue(
			eqKey((&model_analysis_pb.FilesInPackage_KeyBuilder{}).SetPackage(packageName)),
		).Return(newBuilderView[model_analysis_pb.FilesInPackage_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FilesInPackage_ValueBuilder {
			return setTestMessages(&model_analysis_pb.FilesInPackage_ValueBuilder{}, filesInPackage, (*model_analysis_pb.FilesInPackage_ValueBuilder).SetRootDirectory)
		}))
		return bct.computer.ComputeGlobValue(
			ctx,
			testBuilderView[model_analysis_pb.Glob_KeyView]((&model_analysis_pb.Glob_KeyBuilder{}).
				SetPackage(packageName).
				SetPattern(util.Must(glob.NewNFAFromPatterns(includes, nil)).Bytes()).
				SetIncludeDirectories(includeDirectories)),
			e,
		)
	}

	requireMatchedPaths := func(t *testing.T, value model_analysis.PatchedGlobValue[model_core.CreatedObjectTree], err error, want []string) {
		t.Helper()
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.Glob_ValueBuilder {
			return setTestStrings(&model_analysis_pb.Glob_ValueBuilder{}, want, (*model_analysis_pb.Glob_ValueBuilder).SetMatchedPaths)
		}, value)
		value.Discard()
	}

	// Value of FilesInPackage for package "@@myrepo+//pkg". It
	// contains a nested package, and symbolic links pointing to
	// locations outside of the package.
	filesInPackage := func() []*model_filesystem_pb.DirectoryEntryBuilder {
		return withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("file_outside.txt")},
				}),
				directoryNode("pkg", withDirectories(
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD"), file("a.txt")},
						Symlinks: []*testSymlinkNode{
							{Name: "self", Target: "."},
							{Name: "to_file", Target: "../file_outside.txt"},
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
		)
	}

	t.Run("Recursive", func(t *testing.T) {
		// Symbolic links should be followed, even if they point
		// to locations outside the package. Directories that
		// are packages should not be traversed, regardless of
		// whether they are reached through symbolic links.
		value, err := compute(t, "@@myrepo+//pkg", filesInPackage(), []string{"**/*.txt"}, false)
		requireMatchedPaths(t, value, err, []string{
			"a.txt",
			"sub/b.txt",
			"to_nested_deeper/d.txt",
			"to_other/e.txt",
		})
	})

	t.Run("IncludeDirectories", func(t *testing.T) {
		// Directories that are packages should not be matched.
		value, err := compute(t, "@@myrepo+//pkg", filesInPackage(), []string{"*"}, true)
		requireMatchedPaths(t, value, err, []string{
			"BUILD",
			"a.txt",
			"sub",
			"to_file",
			"to_nested_deeper",
			"to_other",
		})
	})

	t.Run("SymlinkedPackageDirectory", func(t *testing.T) {
		// If the package directory is a symbolic link, ".."
		// should resolve relative to its target.
		value, err := compute(t, "@@myrepo+//pkg", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "pkg", Target: "real/pkg"},
					},
				}),
				directoryNode("real", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("pkg", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD")},
						Symlinks: []*testSymlinkNode{
							{Name: "up", Target: ".."},
						},
					})),
					directoryNode("stuff", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("x.txt")},
					})),
				)),
			)),
		), []string{"**"}, false)
		requireMatchedPaths(t, value, err, []string{
			"BUILD",
			"up/stuff/x.txt",
		})
	})

	t.Run("Cycle", func(t *testing.T) {
		// Symbolic links pointing to one of their parent
		// directories would cause infinite expansion.
		_, err := compute(t, "@@myrepo+//pkg", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("pkg", withDirectories(
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD")},
					}),
					directoryNode("sub", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "loop", Target: "../../other"},
						},
					})),
				)),
				directoryNode("other", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "back", Target: "../pkg/sub"},
					},
				})),
			)),
		), []string{"**"}, false)
		require.EqualError(t, err, "directory \"sub/loop/back\" resolves to one of its parent directories, causing infinite symbolic link expansion")
	})

	t.Run("DanglingSymlinks", func(t *testing.T) {
		// Just like Bazel, glob() should skip symbolic links
		// whose targets do not exist, instead of failing. This
		// includes targets that traverse missing directories
		// or regular files.
		filesInPackage := func() []*model_filesystem_pb.DirectoryEntryBuilder {
			return withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("myrepo+", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("pkg", withDirectories(
						newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("BUILD")},
						}),
						directoryNode("lib", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("real.so")},
							Symlinks: []*testSymlinkNode{
								{Name: "dangling.so", Target: "missing.so"},
								{Name: "missing_dir.so", Target: "../missing/dir/target.so"},
								{Name: "through_file.so", Target: "real.so/target.so"},
							},
						})),
					)),
				)),
			)
		}

		t.Run("Files", func(t *testing.T) {
			value, err := compute(t, "@@myrepo+//pkg", filesInPackage(), []string{"lib/**"}, false)
			requireMatchedPaths(t, value, err, []string{
				"lib/real.so",
			})
		})

		t.Run("IncludeDirectories", func(t *testing.T) {
			value, err := compute(t, "@@myrepo+//pkg", filesInPackage(), []string{"**"}, true)
			requireMatchedPaths(t, value, err, []string{
				"BUILD",
				"lib",
				"lib/real.so",
			})
		})
	})

	t.Run("NonExistentPackage", func(t *testing.T) {
		_, err := compute(t, "@@myrepo+//pkg", newTestDirectory(emptyLeaves), []string{"**"}, false)
		require.ErrorContains(t, err, "failed to resolve package directory")
	})
}
