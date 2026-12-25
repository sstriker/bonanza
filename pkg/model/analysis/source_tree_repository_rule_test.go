package analysis_test

import (
	"io"
	"slices"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// TestSourceTreeRepositoryRule tests ComputeSourceTreeValue() for
// repos that are fetched by invoking a repository rule. Other repos
// that are accessed by the repository rule should only be loaded
// partially, only causing dependencies on SourceTree values for the
// paths that are accessed.
func TestSourceTreeRepositoryRule(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// Name of the repo that is fetched by invoking repository rule
	// "@@rules+//:defs.bzl%my_repo_rule".
	const repoName = "rules++abcdef+ext+myrepo"

	fileWithContents := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], name, data string) *testFileNode {
		return &testFileNode{
			Name: name,
			Properties: (&model_filesystem_pb.FilePropertiesBuilder{}).
				SetContents((&model_filesystem_pb.FileContentsBuilder{}).
					SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
						SetChunkReference(attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[wellknown.BytesValueView] {
							return (&wellknown.BytesValueBuilder{}).SetValue([]byte(data)).Build()
						})).Build()).
						SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).
							SetTotalSizeBytes(uint64(len(data))).
							SetUtf8Stat(1).Build()).Build()).Build()),
		}
	}

	// Contents of files stored in repo "other+".
	const (
		fileContents     = "Hello"
		templateContents = "Hello, %NAME%!"
		patchContents    = "--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-old\n+new\n"
	)
	pkgFiles := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*testFileNode {
		return []*testFileNode{
			fileWithContents(patcher, "file.txt", fileContents),
			fileWithContents(patcher, "fix.patch", patchContents),
			fileWithContents(patcher, "template.txt", templateContents),
		}
	}

	// otherRepoRootDirectory returns the source tree of repo
	// "other+", which repository rules may access.
	otherRepoRootDirectory := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder {
		return withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("other+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{{Name: "BUILD.bazel", Properties: &model_filesystem_pb.FilePropertiesBuilder{}}},
				}),
				directoryNode("sub", withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "alias", Target: "pkg/file.txt"},
						},
					}),
					directoryNode("pkg", newTestDirectory(&testLeaves{
						Files: pkgFiles(patcher),
					})),
				)),
				directoryNode("unrelated", newTestDirectory(&testLeaves{
					Files: []*testFileNode{fileWithContents(patcher, "large.txt", "Not needed by any repository rule")},
				})),
			)),
		)
	}
	newOtherRepoSourceTreeValue := func() model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.SourceTree_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, otherRepoRootDirectory(patcher), (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		})
	}

	expectCapture := func(e *MockSourceTreeEnvironmentForTesting) {
		capturer := createdObjectTreeCapturer{}
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).DoAndReturn(capturer.CaptureCreatedObject).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).DoAndReturn(capturer.ReferenceObject).AnyTimes()
	}
	expectDirectoryParameters := func(e *MockSourceTreeEnvironmentForTesting) {
		e.EXPECT().GetDirectoryCreationParametersObject(gomock.Any()).
			Return(bct.newDirectoryCreationParameters(), true).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
				DirectoryEntries: model_parser.LookupParsedObjectReader(
					bct.parsedObjectPoolIngester,
					model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
				),
			}, true).AnyTimes()
	}

	// getOtherRepoSourceTreeValue computes the SourceTree value of a
	// path in repo "other+". Paths inside the repo are computed by
	// narrowing the source tree of the repo as a whole.
	getOtherRepoSourceTreeValue := func(t *testing.T, keyPath string) model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree] {
		if keyPath == "other+" {
			return newOtherRepoSourceTreeValue()
		}
		e := NewMockSourceTreeEnvironmentForTesting(ctrl)
		expectCapture(e)
		expectDirectoryParameters(e)
		e.EXPECT().GetSourceTreeValue(gomock.Any()).
			DoAndReturn(func(*model_analysis_pb.SourceTree_KeyBuilder) model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree] {
				// As the source tree of the repo as a
				// whole is a closed superset of the
				// parent directory, narrowing it yields
				// the same results.
				return newOtherRepoSourceTreeValue()
			}).AnyTimes()
		value, err := bct.computer.ComputeSourceTreeValue(
			ctx,
			testBuilderView[model_analysis_pb.SourceTree_KeyView]((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(keyPath)),
			e,
		)
		require.NoError(t, err, keyPath)
		_, metadata := value.Patcher.SortAndSetReferences()
		return testMessageBuilderView[model_analysis_pb.SourceTree_ValueView](
			model_core.NewMessage(value.Message, object.OutgoingReferencesList[model_core.CreatedObjectTree](metadata)),
		)
	}

	// compute fetches the repo by invoking a repository rule with
	// the provided implementation function. It returns the
	// resulting source tree, and the paths of the SourceTree values
	// that were requested while doing so.
	computeWithExpectations := func(t *testing.T, source string, expect func(e *MockSourceTreeEnvironmentForTesting)) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], []string, error) {
		implementation, program := compileTestBzlFunction(t, "@@rules+//:defs.bzl", source, "_impl")

		e := NewMockSourceTreeEnvironmentForTesting(ctrl)
		expect(e)
		expectCapture(e)
		expectDirectoryParameters(e)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).
			Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).
			Return(bct.newFileCreationParameters(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).
			Return(bct.newFileReader(), true).AnyTimes()
		e.EXPECT().GetStableInputRootPathObject(gomock.Any()).
			Return(util.Must(bct.computer.ComputeStableInputRootPathObject(
				model_core.NewSimpleMessage[model_core.CreatedObjectTree](
					testBuilderView[model_analysis_pb.StableInputRootPath_ValueView](
						(&model_analysis_pb.StableInputRootPath_ValueBuilder{}).SetInputRootPath("/stable"),
					),
				),
			)), true).AnyTimes()
		e.EXPECT().GetRepoStrategyValue(
			eqKey((&model_analysis_pb.RepoStrategy_KeyBuilder{}).SetStarlarkIdentifier("my_repo_rule")),
		).Return(newBuilderView[model_analysis_pb.RepoStrategy_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoStrategy_ValueBuilder {
			return (&model_analysis_pb.RepoStrategy_ValueBuilder{}).SetRepoPlatformName("linux")
		})).AnyTimes()
		bct.filePool.EXPECT().NewFile(gomock.Any(), gomock.Any()).
			DoAndReturn(func(pool.HoleSource, uint64) (filesystem.FileReadWriter, error) {
				return &inMemoryFile{}, nil
			}).AnyTimes()

		// Definition of the repo and the repository rule.
		e.EXPECT().GetModuleExtensionRepoValue(
			eqKey((&model_analysis_pb.ModuleExtensionRepo_KeyBuilder{}).SetCanonicalRepo(repoName)),
		).Return(newBuilderView[model_analysis_pb.ModuleExtensionRepo_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ModuleExtensionRepo_ValueBuilder {
			return (&model_analysis_pb.ModuleExtensionRepo_ValueBuilder{}).
				SetDefinition((&model_starlark_pb.Repo_DefinitionBuilder{}).
					SetRepositoryRuleIdentifier("@@rules+//:defs.bzl%my_repo_rule").
					SetAttrValues((&model_starlark_pb.Struct_FieldsBuilder{}).Build()).Build())
		}))
		e.EXPECT().GetRootModuleValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.RootModule_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RootModule_ValueBuilder {
				return (&model_analysis_pb.RootModule_ValueBuilder{}).SetRootModuleName("main")
			}))
		e.EXPECT().GetBuiltinsModuleNamesValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.BuiltinsModuleNames_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuiltinsModuleNames_ValueBuilder {
				return &model_analysis_pb.BuiltinsModuleNames_ValueBuilder{}
			}))
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:defs.bzl%my_repo_rule")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](model_core.Nested(implementation, (&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
			SetGlobal((&model_starlark_pb.ValueBuilder{}).
				SetRepositoryRule((&model_starlark_pb.RepositoryRuleBuilder{}).
					SetDefinition((&model_starlark_pb.RepositoryRule_DefinitionBuilder{}).
						SetImplementation(protorecordtest.EmbedWithSameLinks(implementation.Message)).Build()).Build()).Build()))))
		e.EXPECT().GetCompiledBzlFileValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFile_ValueView](model_core.Nested(program, (&model_analysis_pb.CompiledBzlFile_ValueBuilder{}).
				SetCompiledProgram(protorecordtest.EmbedWithSameLinks(program.Message))))).AnyTimes()

		// Record which parts of other repos are requested.
		var requestedPaths []string
		e.EXPECT().GetSourceTreeValue(gomock.Any()).
			DoAndReturn(func(key *model_analysis_pb.SourceTree_KeyBuilder) model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree] {
				keyPath := testBuilderView[model_analysis_pb.SourceTree_KeyView](key).GetPath()
				requestedPaths = append(requestedPaths, keyPath)
				return getOtherRepoSourceTreeValue(t, keyPath)
			}).AnyTimes()

		value, err := bct.computer.ComputeSourceTreeValue(
			ctx,
			testBuilderView[model_analysis_pb.SourceTree_KeyView]((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(repoName)),
			e,
		)
		return value, requestedPaths, err
	}

	compute := func(t *testing.T, source string) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], []string, error) {
		return computeWithExpectations(t, source, func(e *MockSourceTreeEnvironmentForTesting) {})
	}

	// requireRequestedPaths invokes the repository rule, and
	// requires that it succeeds after requesting the source trees
	// of the provided paths.
	requireRequestedPaths := func(t *testing.T, source string, wantRequestedPaths []string) model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree] {
		t.Helper()
		value, requestedPaths, err := compute(t, source)
		require.NoError(t, err)
		require.Equal(t, wantRequestedPaths, requestedPaths)
		return value
	}

	// requireValue requires that a source tree is equal to one
	// containing the provided directory contents of repo "other+",
	// and the provided symbolic links in the repo that is fetched.
	requireValue := func(t *testing.T, value model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], otherRepoContents func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder, symlinks []*testSymlinkNode) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("other+", otherRepoContents(patcher)),
				directoryNode(repoName, newTestDirectory(&testLeaves{Symlinks: symlinks})),
			), (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		}, value)
		value.Discard()
	}

	t.Run("Path", func(t *testing.T) {
		// Merely constructing a path pointing into another
		// repo should not cause any of its contents to be
		// loaded. aspect_rules_js does this to obtain the
		// path of the root directory of the main repo.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    p = str(rctx.path(Label("@@other+//:all")))
    if p != "/stable/external/other+/all":
        fail("unexpected path %s" % p)
    rctx.file("BUILD.bazel", "")
`, nil)
		value.Discard()
	})

	t.Run("Read", func(t *testing.T) {
		// Reading a file should only cause a dependency on
		// that file, as opposed to the directories that need
		// to be traversed to reach it. Reading multiple files
		// in the same directory should cause a dependency on
		// each of them.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    data = rctx.read(Label("@@other+//sub/pkg:file.txt"))
    if data != "Hello":
        fail("unexpected contents %r" % data)
    data = rctx.read(Label("@@other+//sub/pkg:template.txt"))
    if data != "Hello, %NAME%!":
        fail("unexpected contents %r" % data)
    rctx.file("BUILD.bazel", "")
`, []string{
			"other+/sub/pkg/file.txt",
			"other+/sub/pkg/template.txt",
		})
		value.Discard()
	})

	t.Run("ReadThroughSymlink", func(t *testing.T) {
		// The SourceTree value of a symbolic link also
		// contains its target, meaning that it can be read
		// without requesting the target separately.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    data = rctx.read(Label("@@other+//sub:alias"))
    if data != "Hello":
        fail("unexpected contents %r" % data)
    rctx.file("BUILD.bazel", "")
`, []string{"other+/sub/alias"})
		value.Discard()
	})

	t.Run("ReadThroughCreatedSymlinks", func(t *testing.T) {
		// Symbolic links created by the repository rule should
		// be followed when reading files. As the targets of
		// these symbolic links are loaded when they are
		// created, reading them should not cause any further
		// SourceTree values to be requested.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.symlink(Label("@@other+//sub/pkg:file.txt"), "file_link")
    data = rctx.read("file_link")
    if data != "Hello":
        fail("unexpected contents %r" % data)
    rctx.symlink(Label("@@other+//sub:pkg"), "dir_link")
    data = rctx.read("dir_link/template.txt")
    if data != "Hello, %NAME%!":
        fail("unexpected contents %r" % data)
    rctx.template(
        "out.txt",
        "dir_link/template.txt",
        substitutions = {"%NAME%": "World"},
    )
    data = rctx.read("out.txt")
    if data != "Hello, World!":
        fail("unexpected contents %r" % data)
`, []string{
			"other+/sub/pkg/file.txt",
			"other+/sub/pkg",
		})
		value.Discard()
	})

	t.Run("PathMethodsThroughSymlinks", func(t *testing.T) {
		// path.exists, path.is_dir and path.realpath should
		// follow symbolic links contained in the input root,
		// both ones created by the repository rule and ones
		// contained in other repos.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.symlink(Label("@@other+//sub:pkg"), "dir_link")
    rctx.symlink("nonexistent", "dangling")

    if not rctx.path("dir_link/file.txt").exists:
        fail("file behind symbolic link does not exist")
    if rctx.path("dangling").exists:
        fail("dangling symbolic link exists")
    if rctx.path("dangling/file.txt").exists:
        fail("file behind dangling symbolic link exists")

    if not rctx.path("dir_link").is_dir:
        fail("symbolic link to directory is not a directory")
    if rctx.path("dir_link/file.txt").is_dir:
        fail("file behind symbolic link is a directory")
    if rctx.path(Label("@@other+//sub:alias")).is_dir:
        fail("symbolic link to file is a directory")

    p = str(rctx.path("dir_link/file.txt").realpath)
    if p != "/stable/external/other+/sub/pkg/file.txt":
        fail("unexpected path %s" % p)
    p = str(rctx.path(Label("@@other+//sub:alias")).realpath)
    if p != "/stable/external/other+/sub/pkg/file.txt":
        fail("unexpected path %s" % p)
    p = str(rctx.path("dir_link").realpath)
    if p != "/stable/external/other+/sub/pkg":
        fail("unexpected path %s" % p)
`, []string{
			"other+/sub/pkg",
			"other+/sub/alias",
		})
		value.Discard()
	})

	t.Run("RealpathNonexistent", func(t *testing.T) {
		_, _, err := compute(t, `
def _impl(rctx):
    rctx.path(Label("@@other+//nonexistent:file.txt")).realpath
`)
		require.ErrorContains(t, err, `cannot resolve "/stable/external/other+/nonexistent/file.txt": path does not exist`)
	})

	t.Run("ReadDirectory", func(t *testing.T) {
		_, _, err := compute(t, `
def _impl(rctx):
    rctx.read(Label("@@other+//sub:pkg"))
`)
		require.ErrorContains(t, err, `"/stable/external/other+/sub/pkg" does not resolve to a file`)
	})

	t.Run("Exists", func(t *testing.T) {
		// TODO: The SourceTree value of a path whose parent
		// does not exist is empty. As that is also the case
		// when the parent is a regular file, resolving the
		// path causes the parent to be requested as well.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    if not rctx.path(Label("@@other+//sub/pkg:file.txt")).exists:
        fail("file does not exist")
    if rctx.path(Label("@@other+//nonexistent:file.txt")).exists:
        fail("nonexistent file exists")
    rctx.file("BUILD.bazel", "")
`, []string{
			"other+/sub/pkg/file.txt",
			"other+/nonexistent/file.txt",
			"other+/nonexistent",
		})
		value.Discard()
	})

	t.Run("Template", func(t *testing.T) {
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.template(
        "out.txt",
        Label("@@other+//sub/pkg:template.txt"),
        substitutions = {"%NAME%": "World"},
    )
    data = rctx.read("out.txt")
    if data != "Hello, World!":
        fail("unexpected contents %r" % data)
`, []string{"other+/sub/pkg/template.txt"})
		value.Discard()
	})

	t.Run("Patch", func(t *testing.T) {
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.file("a.txt", "old\n")
    rctx.patch(Label("@@other+//sub/pkg:fix.patch"), strip = 1)
    data = rctx.read("a.txt")
    if data != "new\n":
        fail("unexpected contents %r" % data)
`, []string{"other+/sub/pkg/fix.patch"})
		value.Discard()
	})

	t.Run("SymlinkToFile", func(t *testing.T) {
		// Symbolic links pointing into other repos cause the
		// target to be copied into the resulting source tree.
		// This should only include the target file, as opposed
		// to the directories that need to be traversed to
		// reach it.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.symlink(Label("@@other+//sub/pkg:file.txt"), "link")
`, []string{"other+/sub/pkg/file.txt"})
		requireValue(t, value, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder {
			return withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("sub", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("pkg", newTestDirectory(&testLeaves{
						Files: []*testFileNode{fileWithContents(patcher, "file.txt", fileContents)},
					})),
				)),
			)
		}, []*testSymlinkNode{
			{Name: "link", Target: "../other+/sub/pkg/file.txt"},
		})
	})

	t.Run("SymlinkToSymlink", func(t *testing.T) {
		// Symbolic links contained in other repos should be
		// followed when creating the source tree.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.symlink(Label("@@other+//sub:alias"), "link")
`, []string{"other+/sub/alias"})
		requireValue(t, value, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder {
			return withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("sub", withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "alias", Target: "pkg/file.txt"},
						},
					}),
					directoryNode("pkg", newTestDirectory(&testLeaves{
						Files: []*testFileNode{fileWithContents(patcher, "file.txt", fileContents)},
					})),
				)),
			)
		}, []*testSymlinkNode{
			{Name: "link", Target: "../other+/sub/alias"},
		})
	})

	t.Run("SymlinkToDirectory", func(t *testing.T) {
		// Symbolic links pointing to directories cause the
		// full contents of the directory to be copied.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.symlink(Label("@@other+//sub:pkg"), "link")
`, []string{"other+/sub/pkg"})
		requireValue(t, value, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder {
			return withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("sub", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("pkg", newTestDirectory(&testLeaves{
						Files: pkgFiles(patcher),
					})),
				)),
			)
		}, []*testSymlinkNode{
			{Name: "link", Target: "../other+/sub/pkg"},
		})
	})

	t.Run("SymlinkToPartiallyLoadedDirectory", func(t *testing.T) {
		// If a directory has been loaded partially, a
		// symbolic link pointing to it should still cause the
		// full contents of the directory to be copied.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.read(Label("@@other+//sub/pkg:file.txt"))
    rctx.symlink(Label("@@other+//sub:pkg"), "link")
`, []string{
			"other+/sub/pkg/file.txt",
			"other+/sub/pkg",
		})
		requireValue(t, value, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder {
			return withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("sub", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("pkg", newTestDirectory(&testLeaves{
						Files: pkgFiles(patcher),
					})),
				)),
			)
		}, []*testSymlinkNode{
			{Name: "link", Target: "../other+/sub/pkg"},
		})
	})

	t.Run("AccessLoadedDirectory", func(t *testing.T) {
		// The SourceTree value of a directory contains all of
		// its contents. Accessing paths inside it afterwards
		// should not cause any further SourceTree values to be
		// requested.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.symlink(Label("@@other+//sub:pkg"), "link")
    data = rctx.read(Label("@@other+//sub/pkg:file.txt"))
    if data != "Hello":
        fail("unexpected contents %r" % data)
    rctx.template(
        "out.txt",
        Label("@@other+//sub/pkg:template.txt"),
        substitutions = {"%NAME%": "World"},
    )
    if rctx.path(Label("@@other+//sub/pkg:nonexistent.txt")).exists:
        fail("nonexistent file exists")
`, []string{"other+/sub/pkg"})
		value.Discard()
	})

	t.Run("Readdir", func(t *testing.T) {
		// Listing a directory that is only partially present
		// should cause it to be loaded completely. Directory
		// listings should be sorted by name.
		value := requireRequestedPaths(t, `
def _impl(rctx):
    rctx.file("b.txt", "")
    rctx.file("sub/c.txt", "")
    rctx.symlink(Label("@@other+//sub:pkg"), "a_link")

    names = [p.basename for p in rctx.path("b.txt").dirname.readdir()]
    if names != ["a_link", "b.txt", "sub"]:
        fail("unexpected listing of repo directory: %s" % names)
    names = [p.basename for p in rctx.path("a_link").readdir()]
    if names != ["file.txt", "fix.patch", "template.txt"]:
        fail("unexpected listing through symbolic link: %s" % names)

    rctx.read(Label("@@other+//sub:alias"))
    names = [p.basename for p in rctx.path(Label("@@other+//:sub")).readdir()]
    if names != ["alias", "pkg"]:
        fail("unexpected listing of partially loaded directory: %s" % names)
`, []string{
			"other+/sub/pkg",
			"other+/sub/alias",
			"other+/sub",
		})
		value.Discard()
	})

	t.Run("ReaddirErrors", func(t *testing.T) {
		for _, testCase := range []struct {
			statement     string
			expectedError string
		}{
			{`rctx.path(Label("@@other+//sub/pkg:file.txt")).readdir()`, `"/stable/external/other+/sub/pkg/file.txt" is not a directory`},
			{`rctx.path(Label("@@other+//:nonexistent")).readdir()`, `cannot resolve "/stable/external/other+/nonexistent": path does not exist`},
		} {
			_, _, err := compute(t, `
def _impl(rctx):
    `+testCase.statement+`
`)
			require.ErrorContains(t, err, testCase.expectedError, testCase.statement)
		}
	})

	// expectTarget causes a target to be configured that has the
	// provided files in DefaultInfo.files.
	expectTarget := func(e *MockSourceTreeEnvironmentForTesting, targetLabel string, files ...*model_starlark_pb.FileBuilder) {
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage("@@other+//sub/pkg").
					SetToLabel(targetLabel)
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
			SetLabel(targetLabel))))
		elements := make([]protorecord.Built[model_starlark_pb.ValueListView], 0, len(files))
		for _, file := range files {
			elements = append(elements, (&model_starlark_pb.ValueListBuilder{}).
				SetLeaf((&model_starlark_pb.ValueBuilder{}).SetFile(file.Build()).Build()).Build())
		}
		e.EXPECT().GetTargetProviderValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
				return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
					SetLabel(targetLabel).
					SetProviderIdentifier("@@builtins_core+//:exports.bzl%DefaultInfo")
			}),
		).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
			SetFields((&model_starlark_pb.Struct_FieldsBuilder{}).
				SetKeys(protorecord.BuildRepeatedString("files")).
				SetValues(protorecord.BuildRepeatedMessage(
					(&model_starlark_pb.ValueListBuilder{}).
						SetLeaf((&model_starlark_pb.ValueBuilder{}).
							SetDepset((&model_starlark_pb.DepsetBuilder{}).
								SetElements(protorecord.BuildRepeatedMessage(elements...)).Build()).Build()).Build(),
				)).Build()))))
	}

	t.Run("Build", func(t *testing.T) {
		// Building a target should make its output files
		// available outside of external/, while its source
		// files should be placed in the repo they belong to.
		generatedFile := func() *model_starlark_pb.FileBuilder {
			return (&model_starlark_pb.FileBuilder{}).
				SetLabel("@@other+//sub/pkg:generated.txt").
				SetOwner((&model_starlark_pb.File_OwnerBuilder{}).
					SetTargetName("generate").
					SetType(model_starlark_pb.File_Owner_FILE).Build())
		}
		value, requestedPaths, err := computeWithExpectations(t, `
def _impl(rctx):
    generate = Label("@@other+//sub/pkg:generate")
    paths = rctx.build([generate])[generate]
    if len(paths) != 2:
        fail("unexpected paths %s" % paths)
    if not str(paths[0]).startswith("/stable/bazel-out/") or not str(paths[0]).endswith("/bin/external/other+/sub/pkg/generated.txt"):
        fail("unexpected path %s" % paths[0])
    if str(paths[1]) != "/stable/external/other+/sub/pkg/file.txt":
        fail("unexpected path %s" % paths[1])
    if rctx.read(paths[0]) != "Generated":
        fail("unexpected contents of output file")
    if rctx.read(paths[1]) != "Hello":
        fail("unexpected contents of source file")
    rctx.file("BUILD.bazel", "")
`, func(e *MockSourceTreeEnvironmentForTesting) {
			expectTarget(
				e,
				"@@other+//sub/pkg:generate",
				generatedFile(),
				(&model_starlark_pb.FileBuilder{}).SetLabel("@@other+//sub/pkg:file.txt"),
			)
			e.EXPECT().GetFileRootValue(
				eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileRoot_KeyBuilder {
					return (&model_analysis_pb.FileRoot_KeyBuilder{}).
						SetFile(generatedFile().Build()).
						SetDirectoryLayout(model_analysis_pb.DirectoryLayout_INPUT_ROOT)
				}),
			).Return(newBuilderView[model_analysis_pb.FileRoot_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileRoot_ValueBuilder {
				directory := newTestDirectory(&testLeaves{
					Files: []*testFileNode{fileWithContents(patcher, "generated.txt", "Generated")},
				})
				for _, name := range []string{"pkg", "sub", "other+", "external", "bin", "none", "bazel-out"} {
					directory = singleChildDirectoryContents(name, directory)
				}
				return setTestMessages(&model_analysis_pb.FileRoot_ValueBuilder{}, directory, (*model_analysis_pb.FileRoot_ValueBuilder).SetRootDirectory)
			}))
		})
		require.NoError(t, err)
		// The source file is requested both when building the
		// target and when reading it. No other parts of the
		// repo should be loaded.
		require.Equal(t, []string{"other+/sub/pkg/file.txt"}, slices.Compact(requestedPaths))
		value.Discard()
	})

	t.Run("BuildMissingDependency", func(t *testing.T) {
		// Targets should be built in parallel. If the first one
		// has not been configured yet, the second one should
		// still be requested.
		_, _, err := computeWithExpectations(t, `
def _impl(rctx):
    rctx.build(["@@other+//:a", "@@other+//:b"])
`, func(e *MockSourceTreeEnvironmentForTesting) {
			e.EXPECT().GetVisibleTargetValue(gomock.Any()).Times(2)
		})
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
	})

	t.Run("WriteOutsideRepo", func(t *testing.T) {
		// Like Bazel, repository rules may only write to their
		// own repo directory. In particular, other repos may
		// not be modified, as their contents are only loaded
		// partially.
		outsideRepoError := `", as it is located outside of "/stable/external/` + repoName + `"`
		for _, testCase := range []struct {
			statement     string
			expectedError string
		}{
			{`rctx.file(Label("@@other+//:new.txt"), "")`, outsideRepoError},
			{`rctx.file("../other+/new.txt", "")`, outsideRepoError},
			{`rctx.file("../../new.txt", "")`, outsideRepoError},
			{`rctx.symlink("BUILD.bazel", Label("@@other+//:link"))`, outsideRepoError},
			{`rctx.template(Label("@@other+//:out.txt"), Label("@@other+//sub/pkg:template.txt"))`, outsideRepoError},
			{`rctx.delete(Label("@@other+//sub/pkg:file.txt"))`, outsideRepoError},
			{`rctx.rename(Label("@@other+//sub/pkg:file.txt"), "file.txt")`, outsideRepoError},
			// Files at the top level of external/ are
			// rejected, as they don't belong to a valid repo.
			{`rctx.file("../new.txt", "")`, `invalid canonical repo "new.txt"`},
		} {
			_, requestedPaths, err := compute(t, `
def _impl(rctx):
    `+testCase.statement+`
`)
			require.ErrorContains(t, err, testCase.expectedError, testCase.statement)
			require.Empty(t, requestedPaths, testCase.statement)
		}
	})

	t.Run("InvalidRepoName", func(t *testing.T) {
		// Paths into external/ whose first component is not a
		// valid canonical repo name should be rejected.
		_, requestedPaths, err := compute(t, `
def _impl(rctx):
    rctx.path("../not:a:repo/file.txt")
`)
		require.ErrorContains(t, err, `invalid canonical repo "not:a:repo"`)
		require.Empty(t, requestedPaths)
	})
}

// inMemoryFile is a simple implementation of FileReadWriter that keeps
// its contents in memory. It can be returned by mocks of FilePool.
type inMemoryFile struct {
	data []byte
}

func (*inMemoryFile) Close() error {
	return nil
}

func (f *inMemoryFile) GetNextRegionOffset(offset int64, regionType filesystem.RegionType) (int64, error) {
	if offset >= int64(len(f.data)) {
		return 0, io.EOF
	}
	if regionType == filesystem.Data {
		return offset, nil
	}
	return int64(len(f.data)), nil
}

func (f *inMemoryFile) Len() (int64, error) {
	return int64(len(f.data)), nil
}

func (f *inMemoryFile) ReadAt(p []byte, offset int64) (int, error) {
	if offset >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[offset:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (*inMemoryFile) Sync() error {
	return nil
}

func (f *inMemoryFile) Truncate(size int64) error {
	if size <= int64(len(f.data)) {
		f.data = f.data[:size]
	} else {
		f.data = append(f.data, make([]byte, size-int64(len(f.data)))...)
	}
	return nil
}

func (f *inMemoryFile) WriteAt(p []byte, offset int64) (int, error) {
	if end := offset + int64(len(p)); end > int64(len(f.data)) {
		if err := f.Truncate(end); err != nil {
			return 0, err
		}
	}
	return copy(f.data[offset:], p), nil
}
