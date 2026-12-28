package analysis_test

import (
	"archive/tar"
	"context"
	"testing"

	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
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

func TestSourceTreeRepoPlatform(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	file := func(name string) *testFileNode {
		return &testFileNode{Name: name, Properties: &model_filesystem_pb.FilePropertiesBuilder{}}
	}

	// hostPathValue describes the value of RepoPlatformHostPath for
	// a given path.
	type hostPathValue struct {
		rootDirectory []*model_filesystem_pb.DirectoryEntryBuilder
	}

	computeOnRepoPlatform := func(t *testing.T, repoPlatformName, keyPath string, hostPaths map[string]hostPathValue) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], error) {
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
		// Files are captured from the workers of the repo
		// platform.
		e.EXPECT().GetRepoPlatformExecPkixPublicKeyValue(
			eqKey((&model_analysis_pb.RepoPlatformExecPkixPublicKey_KeyBuilder{}).SetRepoPlatformName(repoPlatformName)),
		).Return(newBuilderView[model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder {
			return (&model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder{}).SetExecPkixPublicKey([]byte("key"))
		})).AnyTimes()
		for hostPath, value := range hostPaths {
			// Each path should only be requested once, even
			// if symbolic links form a cycle.
			e.EXPECT().GetRepoPlatformHostPathValue(
				eqKey((&model_analysis_pb.RepoPlatformHostPath_KeyBuilder{}).
					SetRepoPlatformName(repoPlatformName).
					SetAbsolutePath(hostPath)),
			).Return(newBuilderView[model_analysis_pb.RepoPlatformHostPath_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformHostPath_ValueBuilder {
				return setTestMessages(&model_analysis_pb.RepoPlatformHostPath_ValueBuilder{}, value.rootDirectory, (*model_analysis_pb.RepoPlatformHostPath_ValueBuilder).SetRootDirectory)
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

	compute := func(t *testing.T, keyPath string, hostPaths map[string]hostPathValue) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], error) {
		return computeOnRepoPlatform(t, "linux", keyPath, hostPaths)
	}

	// copiedFromRepoPlatformNode returns the node of the fictive
	// repo containing the files copied from a single repo
	// platform.
	copiedFromRepoPlatformNode := func(repoPlatformName string, directory []*model_filesystem_pb.DirectoryEntryBuilder) testDirectoryNode {
		return directoryNode("copied_from_repo_platform", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode(repoPlatformName, directory),
		))
	}

	requireValue := func(t *testing.T, value model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], err error, want []*model_filesystem_pb.DirectoryEntryBuilder) {
		t.Helper()
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, want, (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		}, value)

		// Symbolic links contained in copied_from_repo_platform
		// should not escape it. As it is the only directory
		// contained in the root directory, its contents are
		// stored in the first entry.
		for entry := range testBuilderView[model_analysis_pb.SourceTree_ValueView](value.Message).GetRootDirectory().Values() {
			levels, err := model_filesystem.GetDirectoryMaximumSymlinkEscapementLevels(entry.GetLeaf().GetDirectoryContents().GetElements())
			require.NoError(t, err)
			require.Equal(t, uint32(0), *levels)
			break
		}
		value.Discard()
	}

	t.Run("RootDirectory", func(t *testing.T) {
		_, err := compute(t, "copied_from_repo_platform/linux", nil)
		require.EqualError(t, err, "the root directory of the repo platform cannot be captured")
	})

	t.Run("NoRepoPlatformName", func(t *testing.T) {
		_, err := compute(t, "copied_from_repo_platform", nil)
		require.EqualError(t, err, "path does not contain the name of a repo platform")
	})

	t.Run("Closure", func(t *testing.T) {
		// On a system with a merged /usr, capturing a JDK
		// through /lib yields a symbolic link for /lib. The JDK
		// contains a symbolic link pointing to /etc, which
		// needs to be captured separately. That symbolic link
		// points back into the JDK.
		value, err := compute(t, "copied_from_repo_platform/linux/lib/jvm/java-17", map[string]hostPathValue{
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
			copiedFromRepoPlatformNode("linux", withDirectories(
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

	t.Run("DebianJDK", func(t *testing.T) {
		// Debian's OpenJDK packages contain symbolic links
		// whose targets ascend above the JDK's directory, or
		// are absolute. One of them is dangling, as it points
		// into a package that is not installed. All of them
		// should be captured, without symbolic links being
		// removed. The dangling symbolic link should be made to
		// point to itself.
		jdk := func(libatkWrapperTarget string) testDirectoryNode {
			return directoryNode("java-21-openjdk-amd64", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("RELEASE")},
					Symlinks: []*testSymlinkNode{
						{Name: "docs", Target: "../../../share/doc/openjdk-21-jre-headless"},
						{Name: "release", Target: "RELEASE"},
					},
				}),
				directoryNode("lib", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "libatk-wrapper.so", Target: libatkWrapperTarget},
						{Name: "release", Target: "../release"},
						{Name: "security", Target: "../../../../../etc/java-21-openjdk/security"},
						{Name: "src.zip", Target: "../../openjdk-21/src.zip"},
					},
				})),
			))
		}
		usrLib := func(jvmDirectories []testDirectoryNode, libDirectories ...testDirectoryNode) testDirectoryNode {
			return directoryNode("lib", withDirectories(newTestDirectory(emptyLeaves),
				append(libDirectories, directoryNode("jvm", withDirectories(newTestDirectory(emptyLeaves), jvmDirectories...)))...,
			))
		}
		// Symbolic links contained in the JDK directory are
		// captured when following them, even though the JDK
		// directory itself is only partially captured.
		partialJDK := func(name, target string) testDirectoryNode {
			return directoryNode("java-21-openjdk-amd64", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("lib", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: name, Target: target}},
				})),
			))
		}
		jdkPath := "/usr/lib/jvm/java-21-openjdk-amd64"
		value, err := compute(t, "copied_from_repo_platform/linux/usr/lib/jvm/java-21-openjdk-amd64", map[string]hostPathValue{
			jdkPath: {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib([]testDirectoryNode{jdk("../../../x86_64-linux-gnu/jni/libatk-wrapper.so")}),
					)),
				),
			},
			jdkPath + "/docs": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib([]testDirectoryNode{
							directoryNode("java-21-openjdk-amd64", newTestDirectory(&testLeaves{
								Symlinks: []*testSymlinkNode{
									{Name: "docs", Target: "../../../share/doc/openjdk-21-jre-headless"},
								},
							})),
						}),
						directoryNode("share", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("doc", withDirectories(newTestDirectory(emptyLeaves),
								directoryNode("openjdk-21-jre-headless", newTestDirectory(&testLeaves{
									Files: []*testFileNode{file("copyright")},
								})),
							)),
						)),
					)),
				),
			},
			// The path is dangling on the host. Only the
			// symbolic link and the directories leading up
			// to the missing component are captured.
			jdkPath + "/lib/libatk-wrapper.so": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib(
							[]testDirectoryNode{
								partialJDK("libatk-wrapper.so", "../../../x86_64-linux-gnu/jni/libatk-wrapper.so"),
							},
							directoryNode("x86_64-linux-gnu", newTestDirectory(emptyLeaves)),
						),
					)),
				),
			},
			jdkPath + "/lib/security": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("etc", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("java-21-openjdk", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("security", newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("java.security")},
							})),
						)),
					)),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib([]testDirectoryNode{
							partialJDK("security", "../../../../../etc/java-21-openjdk/security"),
						}),
					)),
				),
			},
			jdkPath + "/lib/src.zip": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib([]testDirectoryNode{
							partialJDK("src.zip", "../../openjdk-21/src.zip"),
							directoryNode("openjdk-21", newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("src.zip")},
							})),
						}),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			copiedFromRepoPlatformNode("linux", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("etc", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("java-21-openjdk", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("security", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("java.security")},
						})),
					)),
				)),
				directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
					usrLib(
						[]testDirectoryNode{
							jdk("libatk-wrapper.so"),
							directoryNode("openjdk-21", newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("src.zip")},
							})),
						},
					),
					directoryNode("share", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("doc", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("openjdk-21-jre-headless", newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("copyright")},
							})),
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
		value, err := compute(t, "copied_from_repo_platform/linux/a", map[string]hostPathValue{
			"/a": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("a", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "x", Target: "../b"}},
					})),
				),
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
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			copiedFromRepoPlatformNode("linux", withDirectories(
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

	t.Run("DotDotAfterDirectory", func(t *testing.T) {
		// ".." components following other components may cause
		// the target of a symbolic link to resolve to a location
		// above the root directory. On the repo platform this
		// resolves to the root directory itself. The target
		// should be rewritten, so that it does not escape
		// copied_from_repo_platform.
		value, err := compute(t, "copied_from_repo_platform/linux/opt/foo", map[string]hostPathValue{
			"/opt/foo": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("etc", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("x")},
					})),
					directoryNode("opt", withDirectories(
						newTestDirectory(&testLeaves{
							Symlinks: []*testSymlinkNode{{Name: "foo", Target: "a/../../../etc/x"}},
						}),
						directoryNode("a", newTestDirectory(emptyLeaves)),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			copiedFromRepoPlatformNode("linux", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("etc", newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("x")},
				})),
				directoryNode("opt", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "foo", Target: "../etc/x"}},
				})),
			)),
		))
	})

	t.Run("DotDotAfterDirectoryInsideRoot", func(t *testing.T) {
		// Even if ".." components following other components
		// don't cause the target to escape the root directory,
		// the target should be rewritten, so that the maximum
		// symlink escapement level remains bounded.
		value, err := compute(t, "copied_from_repo_platform/linux/opt/foo", map[string]hostPathValue{
			"/opt/foo": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("opt", withDirectories(
						newTestDirectory(&testLeaves{
							Files:    []*testFileNode{file("x")},
							Symlinks: []*testSymlinkNode{{Name: "foo", Target: "a/../x"}},
						}),
						directoryNode("a", newTestDirectory(emptyLeaves)),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			copiedFromRepoPlatformNode("linux", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("opt", newTestDirectory(&testLeaves{
					Files:    []*testFileNode{file("x")},
					Symlinks: []*testSymlinkNode{{Name: "foo", Target: "x"}},
				})),
			)),
		))
	})

	t.Run("DotDotAfterDirectoryDangling", func(t *testing.T) {
		// If such a symbolic link is dangling, it should be
		// made to point to itself. This prevents it from
		// escaping copied_from_repo_platform, and from
		// resolving if files are merged into it later on.
		for _, target := range []string{
			// The final component does not exist.
			"a/../../../missing",
			// Resolution of the target fails before its
			// final component.
			"a/../../../missing/x",
		} {
			value, err := compute(t, "copied_from_repo_platform/linux/opt/foo", map[string]hostPathValue{
				"/opt/foo": {
					rootDirectory: withDirectories(
						newTestDirectory(emptyLeaves),
						directoryNode("opt", withDirectories(
							newTestDirectory(&testLeaves{
								Symlinks: []*testSymlinkNode{{Name: "foo", Target: target}},
							}),
							directoryNode("a", newTestDirectory(emptyLeaves)),
						)),
					),
				},
			})
			requireValue(t, value, err, withDirectories(
				newTestDirectory(emptyLeaves),
				copiedFromRepoPlatformNode("linux", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("opt", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "foo", Target: "foo"}},
					})),
				)),
			))
		}
	})

	t.Run("InvalidPath", func(t *testing.T) {
		// Keys must be in canonical form. In particular, they
		// may not have a trailing slash, as that would cause
		// the same path to be captured under multiple keys.
		// They may not contain ".." components either, as
		// callers resolve these physically.
		for _, keyPath := range []string{
			"copied_from_repo_platform/",
			"copied_from_repo_platform/./usr",
			"copied_from_repo_platform/../usr",
			"copied_from_repo_platform/linux/",
			"copied_from_repo_platform/linux/usr//lib",
			"copied_from_repo_platform/linux/usr/./lib",
			"copied_from_repo_platform/linux/etc/foo/",
			"copied_from_repo_platform/linux/lib/../bin/java",
			"copied_from_repo_platform/linux/opt/foo/..",
			"copied_from_repo_platform/linux/..",
			"copied_from_repo_platform/linux/usr/../../etc",
		} {
			_, err := compute(t, keyPath, nil)
			require.ErrorContains(t, err, "invalid path component", keyPath)
		}
	})

	t.Run("NamedRepoPlatform", func(t *testing.T) {
		// Paths in the directory of a named repo platform
		// should be captured from that repo platform, and be
		// placed in that directory.
		value, err := computeOnRepoPlatform(t, "macos", "copied_from_repo_platform/macos/usr/bin/java", map[string]hostPathValue{
			"/usr/bin/java": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("bin", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("java")},
						})),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(newTestDirectory(emptyLeaves),
			copiedFromRepoPlatformNode("macos", withDirectories(newTestDirectory(emptyLeaves),
				directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("bin", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("java")},
					})),
				)),
			)),
		))
	})

	t.Run("NonExistent", func(t *testing.T) {
		value, err := compute(t, "copied_from_repo_platform/linux/missing", map[string]hostPathValue{
			"/missing": {rootDirectory: newTestDirectory(emptyLeaves)},
		})
		requireValue(t, value, err, newTestDirectory(emptyLeaves))
	})
}

func TestSourceTreeRepoPlatformImage(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// An image containing a JDK, in which symbolic links point to
	// files of the JDK, of other packages and to unrelated files.
	// The image also contains files in directories that the sandbox
	// mounts, which commands can't observe.
	root := bct.newTestRepoPlatformRootValue(t, ctrl, []testArchiveEntry{
		{name: "usr/lib/jvm/default-java", typeflag: tar.TypeSymlink, linkname: "java-21"},
		{name: "usr/lib/jvm/absolute-java", typeflag: tar.TypeSymlink, linkname: "/usr/lib/jvm/java-21"},
		{name: "usr/lib/jvm/java-21/bin/java", typeflag: tar.TypeReg, mode: 0o755, body: "ELF"},
		{name: "usr/lib/jvm/java-21/release", typeflag: tar.TypeReg, mode: 0o644, body: "JAVA_VERSION=21"},
		{name: "usr/lib/jvm/java-21/conf", typeflag: tar.TypeSymlink, linkname: "/etc/java-21"},
		{name: "usr/lib/jvm/java-21/legal", typeflag: tar.TypeSymlink, linkname: "../../../share/doc/java"},
		{name: "usr/lib/jvm/java-21/lib/missing", typeflag: tar.TypeSymlink, linkname: "/opt/missing"},
		{name: "usr/lib/jvm/java-21/lib/mounts", typeflag: tar.TypeSymlink, linkname: "/proc/self/mounts"},
		{name: "usr/lib/jvm/java-21/lib/null", typeflag: tar.TypeSymlink, linkname: "/dev/null"},
		{name: "usr/lib/jvm/java-21/lib/scratch", typeflag: tar.TypeSymlink, linkname: "../../../../../tmp/scratch"},
		{name: "proc/self/mounts", typeflag: tar.TypeReg, mode: 0o644, body: "image"},
		{name: "tmp/scratch", typeflag: tar.TypeReg, mode: 0o644, body: "image"},
		{name: "usr/share/doc/java/LICENSE", typeflag: tar.TypeReg, mode: 0o644, body: "GPL"},
		{name: "usr/share/doc/other/README", typeflag: tar.TypeReg, mode: 0o644, body: "unrelated"},
		{name: "etc/java-21/security/java.security", typeflag: tar.TypeReg, mode: 0o644, body: "security"},
		{name: "usr/bin/gcc", typeflag: tar.TypeReg, mode: 0o755, body: "unrelated"},
	})

	compute := func(t *testing.T, keyPath string) map[string]string {
		e := NewMockSourceTreeEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryCreationParametersObject(gomock.Any()).
			Return(bct.newDirectoryCreationParameters(), true).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
				DirectoryEntries: newTestDirectoryEntriesReader(bct),
			}, true).AnyTimes()
		// The repo platform has no workers, meaning no
		// RepoPlatformHostPath may be requested.
		e.EXPECT().GetRepoPlatformExecPkixPublicKeyValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder {
				return &model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder{}
			}))
		e.EXPECT().GetRepoPlatformHasImageValue(eqKey((&model_analysis_pb.RepoPlatformHasImage_KeyBuilder{}).SetRepoPlatformName("linux"))).
			Return(newBuilderView[model_analysis_pb.RepoPlatformHasImage_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformHasImage_ValueBuilder {
				return (&model_analysis_pb.RepoPlatformHasImage_ValueBuilder{}).SetHasImage(true)
			}))
		e.EXPECT().GetRepoPlatformRootValue(eqKey((&model_analysis_pb.RepoPlatformRoot_KeyBuilder{}).SetRepoPlatformName("linux"))).
			Return(root)
		capturer := createdObjectTreeCapturer{}
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(capturer.CaptureCreatedObject).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).
			DoAndReturn(capturer.ReferenceObject).AnyTimes()
		value, err := bct.computer.ComputeSourceTreeValue(
			ctx,
			testBuilderView[model_analysis_pb.SourceTree_KeyView]((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(keyPath)),
			e,
		)
		require.NoError(t, err)
		m := model_core.Unpatch(capturer, model_core.BuildPatched(value)).Decay()

		// Symbolic links should not escape the captured files.
		rootDirectory := m.Message.GetRootDirectory()
		levels, err := model_filesystem.GetDirectoryMaximumSymlinkEscapementLevels(rootDirectory)
		require.NoError(t, err)
		require.NotNil(t, levels)
		require.Equal(t, uint32(0), *levels)
		return bct.readDirectoryContents(ctx, t, model_core.Nested(m, rootDirectory))
	}

	t.Run("Closure", func(t *testing.T) {
		// Capturing a symbolic link with an absolute target
		// should capture the JDK it points to, and everything
		// that symbolic links contained in the JDK can reach.
		// Absolute targets are made relative. Files that are
		// not reachable are left out.
		const prefix = "copied_from_repo_platform/linux/"
		require.Equal(t, map[string]string{
			"copied_from_repo_platform/":                  "directory",
			prefix[:len(prefix)-1] + "/":                  "directory",
			prefix + "etc/":                               "directory",
			prefix + "etc/java-21/":                       "directory",
			prefix + "etc/java-21/security/":              "directory",
			prefix + "etc/java-21/security/java.security": "file:security",
			prefix + "usr/":                               "directory",
			prefix + "usr/lib/":                           "directory",
			prefix + "usr/lib/jvm/":                       "directory",
			prefix + "usr/lib/jvm/absolute-java":          "symlink:java-21",
			prefix + "usr/lib/jvm/java-21/":               "directory",
			prefix + "usr/lib/jvm/java-21/bin/":           "directory",
			prefix + "usr/lib/jvm/java-21/bin/java":       "executable:ELF",
			prefix + "usr/lib/jvm/java-21/conf":           "symlink:../../../../etc/java-21",
			prefix + "usr/lib/jvm/java-21/legal":          "symlink:../../../share/doc/java",
			prefix + "usr/lib/jvm/java-21/lib/":           "directory",
			prefix + "usr/lib/jvm/java-21/lib/missing":    "symlink:missing",
			prefix + "usr/lib/jvm/java-21/lib/mounts":     "symlink:mounts",
			prefix + "usr/lib/jvm/java-21/lib/null":       "symlink:null",
			prefix + "usr/lib/jvm/java-21/lib/scratch":    "symlink:scratch",
			prefix + "usr/lib/jvm/java-21/release":        "file:JAVA_VERSION=21",
			prefix + "usr/share/":                         "directory",
			prefix + "usr/share/doc/":                     "directory",
			prefix + "usr/share/doc/java/":                "directory",
			prefix + "usr/share/doc/java/LICENSE":         "file:GPL",
		}, compute(t, "copied_from_repo_platform/linux/usr/lib/jvm/absolute-java"))
	})

	t.Run("RelativeChain", func(t *testing.T) {
		// A chain of symbolic links with relative targets is
		// kept as is.
		contents := compute(t, "copied_from_repo_platform/linux/usr/lib/jvm/default-java")
		require.Equal(t, "symlink:java-21", contents["copied_from_repo_platform/linux/usr/lib/jvm/default-java"])
		require.Equal(t, "executable:ELF", contents["copied_from_repo_platform/linux/usr/lib/jvm/java-21/bin/java"])
		require.NotContains(t, contents, "copied_from_repo_platform/linux/usr/lib/jvm/absolute-java")
	})

	t.Run("NonExistent", func(t *testing.T) {
		require.Empty(t, compute(t, "copied_from_repo_platform/linux/opt/missing"))
	})

	t.Run("SandboxDirectories", func(t *testing.T) {
		// The directories that the sandbox mounts take the
		// place of the ones of the image, like they do for
		// path.readdir() and path.exists, meaning the files
		// that the image contains in them are not captured.
		require.Equal(t, map[string]string{
			"copied_from_repo_platform/":           "directory",
			"copied_from_repo_platform/linux/":     "directory",
			"copied_from_repo_platform/linux/tmp/": "directory",
		}, compute(t, "copied_from_repo_platform/linux/tmp"))
		require.Empty(t, compute(t, "copied_from_repo_platform/linux/proc/self/mounts"))

		// Devices can't be captured.
		require.Empty(t, compute(t, "copied_from_repo_platform/linux/dev/null"))
	})
}
