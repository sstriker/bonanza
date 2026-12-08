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
		for _, keyPath := range []string{"myrepo+/", "myrepo+//file1", "myrepo+/./file1", "myrepo+/dir1/.."} {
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

func TestSourceTreeRepoPlatform(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	file := func(name string) *testFileNode {
		return &testFileNode{Name: name, Properties: &model_filesystem_pb.FilePropertiesBuilder{}}
	}

	// hostPathValue describes the value of RepoPlatformHostPath for
	// a given path.
	type hostPathValue struct {
		rootDirectory          []*model_filesystem_pb.DirectoryEntryBuilder
		uncapturedSymlinkPaths []string
	}

	compute := func(t *testing.T, keyPath string, hostPaths map[string]hostPathValue) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], error) {
		e := NewMockSourceTreeEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryCreationParametersObject(
			eqKey(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{}),
		).Return(bct.newDirectoryCreationParameters(), true).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(
			eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}),
		).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: model_parser.LookupParsedObjectReader(
				bct.parsedObjectPoolIngester,
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
			),
		}, true).AnyTimes()
		for hostPath, value := range hostPaths {
			// Each path should only be requested once, even
			// if symbolic links form a cycle.
			e.EXPECT().GetRepoPlatformHostPathValue(
				eqKey((&model_analysis_pb.RepoPlatformHostPath_KeyBuilder{}).SetAbsolutePath(hostPath)),
			).Return(newBuilderView[model_analysis_pb.RepoPlatformHostPath_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformHostPath_ValueBuilder {
				return setTestStrings(
					setTestMessages(&model_analysis_pb.RepoPlatformHostPath_ValueBuilder{}, value.rootDirectory, (*model_analysis_pb.RepoPlatformHostPath_ValueBuilder).SetRootDirectory),
					value.uncapturedSymlinkPaths,
					(*model_analysis_pb.RepoPlatformHostPath_ValueBuilder).SetUncapturedSymlinkPaths,
				)
			}))
		}
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
				return model_core.CreatedObjectTree(createdObject), nil
			}).AnyTimes()
		return bct.computer.ComputeSourceTreeValue(
			ctx,
			testBuilderView[model_analysis_pb.SourceTree_KeyView]((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(keyPath)),
			e,
		)
	}

	requireValue := func(t *testing.T, value model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], err error, want []*model_filesystem_pb.DirectoryEntryBuilder) {
		t.Helper()
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, want, (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		}, value)
		value.Discard()
	}

	t.Run("RootDirectory", func(t *testing.T) {
		_, err := compute(t, "copied_from_repo_platform", nil)
		require.EqualError(t, err, "the root directory of the repo platform cannot be captured")
	})

	t.Run("Closure", func(t *testing.T) {
		// On a system with a merged /usr, capturing a JDK
		// through /lib yields a symbolic link for /lib. The JDK
		// contains a symbolic link pointing to /etc, which
		// needs to be captured separately. That symbolic link
		// points back into the JDK.
		value, err := compute(t, "copied_from_repo_platform/lib/jvm/java-17", map[string]hostPathValue{
			"/lib/jvm/java-17": {
				rootDirectory: withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "lib", Target: "usr/lib"}},
					}),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("lib", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("jvm", withDirectories(newTestDirectory(emptyLeaves),
								directoryNode("java-17", withDirectories(newTestDirectory(emptyLeaves),
									directoryNode("bin", newTestDirectory(&testLeaves{
										Files: []*testFileNode{file("java")},
										Symlinks: []*testSymlinkNode{
											{Name: "javac", Target: "../../../../../etc/alternatives/javac"},
										},
									})),
								)),
							)),
						)),
					)),
				),
				uncapturedSymlinkPaths: []string{"/usr/lib/jvm/java-17/bin/javac"},
			},
			"/usr/lib/jvm/java-17/bin/javac": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("etc", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("alternatives", newTestDirectory(&testLeaves{
							Symlinks: []*testSymlinkNode{
								{Name: "javac", Target: "../../usr/lib/jvm/java-17/bin/java"},
							},
						})),
					)),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("lib", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("jvm", withDirectories(newTestDirectory(emptyLeaves),
								directoryNode("java-17", withDirectories(newTestDirectory(emptyLeaves),
									directoryNode("bin", newTestDirectory(&testLeaves{
										Files: []*testFileNode{file("java")},
										Symlinks: []*testSymlinkNode{
											{Name: "javac", Target: "../../../../../etc/alternatives/javac"},
										},
									})),
								)),
							)),
						)),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform", withDirectories(
				newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "lib", Target: "usr/lib"}},
				}),
				directoryNode("etc", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("alternatives", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "javac", Target: "../../usr/lib/jvm/java-17/bin/java"},
						},
					})),
				)),
				directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("lib", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("jvm", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("java-17", withDirectories(newTestDirectory(emptyLeaves),
								directoryNode("bin", newTestDirectory(&testLeaves{
									Files: []*testFileNode{file("java")},
									Symlinks: []*testSymlinkNode{
										{Name: "javac", Target: "../../../../../etc/alternatives/javac"},
									},
								})),
							)),
						)),
					)),
				)),
			)),
		))
	})

	t.Run("Cycle", func(t *testing.T) {
		// Symbolic links forming a cycle that spans multiple
		// captured paths should not cause paths to be requested
		// repeatedly.
		value, err := compute(t, "copied_from_repo_platform/a", map[string]hostPathValue{
			"/a": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("a", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "x", Target: "../b"}},
					})),
				),
				uncapturedSymlinkPaths: []string{"/a/x"},
			},
			"/a/x": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("a", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "x", Target: "../b"}},
					})),
					directoryNode("b", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "y", Target: "../a"}},
					})),
				),
				uncapturedSymlinkPaths: []string{"/b/y"},
			},
			"/b/y": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("a", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "x", Target: "../b"}},
					})),
					directoryNode("b", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "y", Target: "../a"}},
					})),
				),
				uncapturedSymlinkPaths: []string{"/a/x"},
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("a", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "x", Target: "../b"}},
				})),
				directoryNode("b", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "y", Target: "../a"}},
				})),
			)),
		))
	})

	t.Run("DotDotAfterSymlink", func(t *testing.T) {
		// ".." components in paths on the repo platform should
		// be resolved physically. As /lib is a symbolic link to
		// usr/lib, /lib/../bin/java refers to /usr/bin/java, not
		// /bin/java.
		value, err := compute(t, "copied_from_repo_platform/lib/../bin/java", map[string]hostPathValue{
			"/lib/../bin/java": {
				rootDirectory: withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "lib", Target: "usr/lib"}},
					}),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("bin", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("java")},
						})),
						directoryNode("lib", newTestDirectory(emptyLeaves)),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform", withDirectories(
				newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "lib", Target: "usr/lib"}},
				}),
				directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("bin", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("java")},
					})),
					directoryNode("lib", newTestDirectory(emptyLeaves)),
				)),
			)),
		))
	})

	t.Run("AboveRootDirectory", func(t *testing.T) {
		for _, keyPath := range []string{
			"copied_from_repo_platform/..",
			"copied_from_repo_platform/usr/../../etc",
		} {
			_, err := compute(t, keyPath, nil)
			require.ErrorContains(t, err, "resolves to a location above the root directory of the repo platform", keyPath)
		}
	})

	t.Run("InvalidPath", func(t *testing.T) {
		for _, keyPath := range []string{
			"copied_from_repo_platform/",
			"copied_from_repo_platform/usr//lib",
			"copied_from_repo_platform/usr/./lib",
		} {
			_, err := compute(t, keyPath, nil)
			require.ErrorContains(t, err, "invalid path component", keyPath)
		}
	})

	t.Run("NonExistent", func(t *testing.T) {
		value, err := compute(t, "copied_from_repo_platform/missing", map[string]hostPathValue{
			"/missing": {rootDirectory: newTestDirectory(emptyLeaves)},
		})
		requireValue(t, value, err, newTestDirectory(emptyLeaves))
	})
}
