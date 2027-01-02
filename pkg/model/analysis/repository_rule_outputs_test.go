package analysis_test

import (
	"maps"
	"slices"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// TestSourceTreeRepositoryRuleOutputs tests ComputeSourceTreeValue()
// for repos that are fetched by invoking a repository rule having an
// attribute that refers to a target. The output of the target should be
// accessible as if it were a source file.
func TestSourceTreeRepositoryRuleOutputs(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const (
		repoName       = "rules++abcdef+ext+myrepo"
		ruleIdentifier = "@@rules+//:defs.bzl%my_repo_rule"
		targetLabel    = "@@other+//sub/pkg:description"
		targetPath     = "other+/sub/pkg/description"
	)

	// newMockEnvironment creates an environment in which the repo is
	// declared with attribute "build_file" referring to the target.
	// Package "@@other+//sub/pkg" has the provided source files. If
	// these include "BUILD.bazel", it declares the target.
	newMockEnvironment := func(t *testing.T, source string, sourceFiles ...string) *MockSourceTreeEnvironmentForTesting {
		implementation, program := compileTestBzlFunction(t, "@@rules+//:defs.bzl", source, "_impl")

		e := NewMockSourceTreeEnvironmentForTesting(ctrl)
		expectCapture(e)
		expectDirectoryParameters(bct, e)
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
		bct.filePool.EXPECT().NewFile(gomock.Any(), gomock.Any()).
			DoAndReturn(func(pool.HoleSource, uint64) (filesystem.FileReadWriter, error) {
				return &inMemoryFile{}, nil
			}).AnyTimes()
		e.EXPECT().GetSourceTreeValue(gomock.Any()).
			DoAndReturn(func(*model_analysis_pb.SourceTree_KeyBuilder) model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree] {
				return newBuilderView[model_analysis_pb.SourceTree_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
					directory := newTestDirectory(emptyLeaves)
					if len(sourceFiles) > 0 {
						leaves := &testLeaves{}
						for _, name := range sourceFiles {
							leaves.Files = append(leaves.Files, fileWithContents(patcher, name, "source"))
						}
						directory = newTestDirectory(leaves)
						for _, name := range []string{"pkg", "sub", "other+"} {
							directory = singleChildDirectoryContents(name, directory)
						}
					}
					return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, directory, (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
				})
			}).AnyTimes()
		e.EXPECT().GetRepoStrategyValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.RepoStrategy_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoStrategy_ValueBuilder {
				return (&model_analysis_pb.RepoStrategy_ValueBuilder{}).SetRepoPlatformName("linux")
			})).AnyTimes()
		e.EXPECT().GetModuleExtensionRepoValue(
			eqKey((&model_analysis_pb.ModuleExtensionRepo_KeyBuilder{}).SetCanonicalRepo(repoName)),
		).Return(newBuilderView[model_analysis_pb.ModuleExtensionRepo_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ModuleExtensionRepo_ValueBuilder {
			return (&model_analysis_pb.ModuleExtensionRepo_ValueBuilder{}).
				SetDefinition((&model_starlark_pb.Repo_DefinitionBuilder{}).
					SetRepositoryRuleIdentifier(ruleIdentifier).
					SetAttrValues((&model_starlark_pb.Struct_FieldsBuilder{}).
						SetKeys(protorecord.BuildRepeatedString("build_file")).
						SetValues(protorecord.BuildRepeatedMessage(
							(&model_starlark_pb.ValueListBuilder{}).
								SetLeaf((&model_starlark_pb.ValueBuilder{}).SetLabel(targetLabel).Build()).Build(),
						)).Build()).
					SetLabelBasePackage("@@rules+").Build())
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
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier(ruleIdentifier)),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](model_core.Nested(implementation, (&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
			SetGlobal((&model_starlark_pb.ValueBuilder{}).
				SetRepositoryRule((&model_starlark_pb.RepositoryRuleBuilder{}).
					SetDefinition((&model_starlark_pb.RepositoryRule_DefinitionBuilder{}).
						SetAttrs(protorecord.BuildRepeatedMessage(
							(&model_starlark_pb.NamedAttrBuilder{}).
								SetName("build_file").
								SetAttr((&model_starlark_pb.AttrBuilder{}).
									SetLabel((&model_starlark_pb.Attr_LabelTypeBuilder{}).
										SetValueOptions((&model_starlark_pb.Attr_LabelOptionsBuilder{}).
											SetCfg((&model_starlark_pb.TransitionBuilder{}).SetTarget((&wellknown.EmptyBuilder{}).Build()).Build()).Build()).Build()).Build()).Build(),
						)).
						SetImplementation(protorecordtest.EmbedWithSameLinks(implementation.Message)).Build()).Build()).Build()))))
		e.EXPECT().GetCompiledBzlFileValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFile_ValueView](model_core.Nested(program, (&model_analysis_pb.CompiledBzlFile_ValueBuilder{}).
				SetCompiledProgram(protorecordtest.EmbedWithSameLinks(program.Message))))).AnyTimes()
		return e
	}

	newOutput := func(label string, fileType model_starlark_pb.File_Owner_Type) *model_starlark_pb.FileBuilder {
		return (&model_starlark_pb.FileBuilder{}).
			SetLabel(label).
			SetOwner((&model_starlark_pb.File_OwnerBuilder{}).
				SetTargetName("description").
				SetType(fileType).Build())
	}
	outputFile := func() *model_starlark_pb.FileBuilder {
		return newOutput(targetLabel, model_starlark_pb.File_Owner_FILE)
	}
	outputDirectory := func() *model_starlark_pb.FileBuilder {
		return newOutput(targetLabel, model_starlark_pb.File_Owner_DIRECTORY)
	}

	expectTarget := func(e *MockSourceTreeEnvironmentForTesting, value *model_analysis_pb.Target_ValueBuilder) {
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel(targetLabel)),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](value)))
	}
	ruleTarget := (&model_analysis_pb.Target_ValueBuilder{}).
		SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).Build()).Build())

	// expectFiles causes the target to have the provided files in
	// DefaultInfo.files.
	expectFiles := func(e *MockSourceTreeEnvironmentForTesting, files ...*model_starlark_pb.FileBuilder) {
		expectTarget(e, ruleTarget)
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

	// expectFileRoot causes an output to be built, such that package
	// "@@other+//sub/pkg" has the provided contents in bazel-out/.
	expectFileRoot := func(e *MockSourceTreeEnvironmentForTesting, file func() *model_starlark_pb.FileBuilder, packageContents func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder) {
		e.EXPECT().GetFileRootValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileRoot_KeyBuilder {
				return (&model_analysis_pb.FileRoot_KeyBuilder{}).
					SetFile(file().Build()).
					SetDirectoryLayout(model_analysis_pb.DirectoryLayout_INPUT_ROOT)
			}),
		).Return(newBuilderView[model_analysis_pb.FileRoot_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileRoot_ValueBuilder {
			directory := packageContents(patcher)
			for _, name := range []string{"pkg", "sub", "other+", "external", "bin", "none", "bazel-out"} {
				directory = singleChildDirectoryContents(name, directory)
			}
			return setTestMessages(&model_analysis_pb.FileRoot_ValueBuilder{}, directory, (*model_analysis_pb.FileRoot_ValueBuilder).SetRootDirectory)
		}))
	}

	compute := func(e *MockSourceTreeEnvironmentForTesting) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeSourceTreeValue(
			ctx,
			testBuilderView[model_analysis_pb.SourceTree_KeyView]((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(repoName)),
			e,
		)
	}

	// requireFiles requires that the repo consists of the provided
	// files.
	requireFiles := func(t *testing.T, value model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], files map[string]string) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			leaves := &testLeaves{}
			for _, name := range slices.Sorted(maps.Keys(files)) {
				leaves.Files = append(leaves.Files, fileWithContents(patcher, name, files[name]))
			}
			return setTestMessages(
				&model_analysis_pb.SourceTree_ValueBuilder{},
				singleChildDirectoryContents(repoName, newTestDirectory(leaves)),
				(*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory,
			)
		}, value)
		value.Discard()
	}

	const copyBuildFile = `
def _impl(rctx):
    rctx.file("BUILD.bazel", rctx.read(rctx.attr.build_file), executable = False)
`

	// The output of the target, either as a file or as a directory
	// that contains a single file.
	describedFile := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder {
		return newTestDirectory(&testLeaves{Files: []*testFileNode{fileWithContents(patcher, "description", "generated")}})
	}
	describedDirectory := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder {
		return singleChildDirectoryContents("description", newTestDirectory(&testLeaves{
			Files: []*testFileNode{fileWithContents(patcher, "file.txt", "generated")},
		}))
	}

	t.Run("File", func(t *testing.T) {
		e := newMockEnvironment(t, copyBuildFile, "BUILD.bazel")
		expectFiles(e, outputFile())
		expectFileRoot(e, outputFile, describedFile)
		value, err := compute(e)
		require.NoError(t, err)
		requireFiles(t, value, map[string]string{"BUILD.bazel": "generated"})
	})

	t.Run("FileAmongSourceFiles", func(t *testing.T) {
		// Source files in the same package should remain
		// accessible.
		e := newMockEnvironment(t, `
def _impl(rctx):
    rctx.file("BUILD.bazel", rctx.read(rctx.attr.build_file), executable = False)
    rctx.file("a.txt", rctx.read(rctx.path(rctx.attr.build_file).dirname.get_child("a.txt")), executable = False)
`, "BUILD.bazel", "a.txt")
		expectFiles(e, outputFile())
		expectFileRoot(e, outputFile, describedFile)
		value, err := compute(e)
		require.NoError(t, err)
		requireFiles(t, value, map[string]string{"BUILD.bazel": "generated", "a.txt": "source"})
	})

	t.Run("SourceFile", func(t *testing.T) {
		// Labels of source files should not cause any targets
		// to be built.
		value, err := compute(newMockEnvironment(t, copyBuildFile, "description"))
		require.NoError(t, err)
		requireFiles(t, value, map[string]string{"BUILD.bazel": "source"})
	})

	t.Run("NotAccessed", func(t *testing.T) {
		// Obtaining the path of a target should not cause it
		// to be built.
		value, err := compute(newMockEnvironment(t, `
def _impl(rctx):
    p = str(rctx.path(rctx.attr.build_file))
    if p != "/stable/external/`+targetPath+`":
        fail("unexpected path %s" % p)
    rctx.file("BUILD.bazel", "a", executable = False)
`))
		require.NoError(t, err)
		requireFiles(t, value, map[string]string{"BUILD.bazel": "a"})
	})

	t.Run("NotInAttribute", func(t *testing.T) {
		// Targets on which a repo depends should be known
		// without evaluating the repository rule.
		_, err := compute(newMockEnvironment(t, `
def _impl(rctx):
    rctx.read(Label("@@other+//sub/pkg:other"))
`))
		require.ErrorContains(t, err, `cannot resolve "/stable/external/other+/sub/pkg/other": path does not exist`)
	})

	t.Run("Directory", func(t *testing.T) {
		e := newMockEnvironment(t, `
def _impl(rctx):
    directory = rctx.path(rctx.attr.build_file)
    for child in directory.readdir():
        rctx.file(child.basename, rctx.read(child), executable = False)
`, "BUILD.bazel")
		expectFiles(e, outputDirectory())
		expectFileRoot(e, outputDirectory, describedDirectory)
		value, err := compute(e)
		require.NoError(t, err)
		requireFiles(t, value, map[string]string{"file.txt": "generated"})
	})

	t.Run("FileInDirectory", func(t *testing.T) {
		e := newMockEnvironment(t, `
def _impl(rctx):
    rctx.file("file.txt", rctx.read(rctx.path(rctx.attr.build_file).get_child("file.txt")), executable = False)
`, "BUILD.bazel")
		expectFiles(e, outputDirectory())
		expectFileRoot(e, outputDirectory, describedDirectory)
		value, err := compute(e)
		require.NoError(t, err)
		requireFiles(t, value, map[string]string{"file.txt": "generated"})
	})

	t.Run("Symlink", func(t *testing.T) {
		// The source tree should contain the output that the
		// symbolic link points to.
		e := newMockEnvironment(t, `
def _impl(rctx):
    rctx.symlink(rctx.attr.build_file, "include")
`, "BUILD.bazel")
		expectFiles(e, outputDirectory())
		expectFileRoot(e, outputDirectory, describedDirectory)
		value, err := compute(e)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("other+", singleChildDirectoryContents("sub", singleChildDirectoryContents("pkg", describedDirectory(patcher)))),
				directoryNode(repoName, newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "include", Target: "../" + targetPath}},
				})),
			), (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		}, value)
		value.Discard()
	})

	t.Run("EscapingSymlink", func(t *testing.T) {
		// As the directory ends up at a different location,
		// symbolic links pointing outside of it would dangle.
		e := newMockEnvironment(t, `
def _impl(rctx):
    rctx.path(rctx.attr.build_file).readdir()
`, "BUILD.bazel")
		expectFiles(e, outputDirectory())
		expectFileRoot(e, outputDirectory, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_filesystem_pb.DirectoryEntryBuilder {
			return singleChildDirectoryContents("description", singleChildDirectoryContents("include", newTestDirectory(&testLeaves{
				Symlinks: []*testSymlinkNode{{Name: "link", Target: "../../file"}},
			})))
		})
		_, err := compute(e)
		require.ErrorContains(t, err, `target "@@other+//sub/pkg:description": symlink "include/link" points to a location outside the output directory`)
	})

	t.Run("NoOutputs", func(t *testing.T) {
		e := newMockEnvironment(t, copyBuildFile, "BUILD.bazel")
		expectFiles(e)
		_, err := compute(e)
		require.ErrorContains(t, err, `target "@@other+//sub/pkg:description": target has no outputs, while repository rules can only access targets having exactly one`)
	})

	t.Run("MultipleOutputs", func(t *testing.T) {
		e := newMockEnvironment(t, copyBuildFile, "BUILD.bazel")
		expectFiles(e, outputFile(), newOutput("@@other+//sub/pkg:log", model_starlark_pb.File_Owner_FILE))
		expectFileRoot(e, outputFile, describedFile)
		_, err := compute(e)
		require.ErrorContains(t, err, `target "@@other+//sub/pkg:description": target has multiple outputs, while repository rules can only access targets having exactly one`)
	})

	// Repository rules may have attributes with labels of optional
	// files. If these don't exist, the repository rule should be
	// able to observe this.
	const checkMissing = `
def _impl(rctx):
    p = rctx.path(rctx.attr.build_file)
    if p.exists or p.is_dir:
        fail("path exists")
    rctx.file("BUILD.bazel", "a", executable = False)
`

	t.Run("NoPackage", func(t *testing.T) {
		value, err := compute(newMockEnvironment(t, checkMissing))
		require.NoError(t, err)
		requireFiles(t, value, map[string]string{"BUILD.bazel": "a"})
	})

	t.Run("NoTarget", func(t *testing.T) {
		e := newMockEnvironment(t, checkMissing, "BUILD.bazel")
		expectTarget(e, &model_analysis_pb.Target_ValueBuilder{})
		expectTarget(e, &model_analysis_pb.Target_ValueBuilder{})
		value, err := compute(e)
		require.NoError(t, err)
		requireFiles(t, value, map[string]string{"BUILD.bazel": "a"})
	})

	t.Run("MissingSourceFile", func(t *testing.T) {
		// Packages may export source files that don't exist.
		e := newMockEnvironment(t, copyBuildFile, "BUILD.bazel")
		expectTarget(e, (&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetSourceFileTarget((&model_starlark_pb.SourceFileTargetBuilder{}).Build()).Build()))
		_, err := compute(e)
		require.ErrorContains(t, err, `cannot resolve "/stable/external/`+targetPath+`": path does not exist`)
	})

	t.Run("MissingDependency", func(t *testing.T) {
		e := newMockEnvironment(t, copyBuildFile, "BUILD.bazel")
		expectTarget(e, ruleTarget)
		e.EXPECT().GetVisibleTargetValue(gomock.Any())
		_, err := compute(e)
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
	})
}
