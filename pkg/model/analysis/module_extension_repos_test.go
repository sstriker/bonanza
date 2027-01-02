package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestModuleExtensionRepos(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newEnvironment := func() *MockModuleExtensionReposEnvironmentForTesting {
		e := NewMockModuleExtensionReposEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(bct.newFileReader(), true).AnyTimes()
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(bct.newFileCreationParameters(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		return e
	}

	// requireHubRepo requires that evaluation of a module extension
	// yields a single repo named "hub", having an attribute "dep"
	// whose value is a label that has not been resolved.
	requireHubRepo := func(t *testing.T, e *MockModuleExtensionReposEnvironmentForTesting, moduleExtension, labelBasePackage string) {
		t.Helper()
		value, err := bct.computer.ComputeModuleExtensionReposValue(
			ctx,
			testBuilderView[model_analysis_pb.ModuleExtensionRepos_KeyView]((&model_analysis_pb.ModuleExtensionRepos_KeyBuilder{}).
				SetModuleExtension(moduleExtension)),
			e,
		)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ModuleExtensionRepos_ValueBuilder {
			return (&model_analysis_pb.ModuleExtensionRepos_ValueBuilder{}).
				SetRepos(protorecord.BuildRepeatedMessage((&model_core_btree_pb.NodeBuilder[model_starlark_pb.RepoView, model_analysis_pb.RepoListSummaryView]{}).
					SetLeaf((&model_starlark_pb.RepoBuilder{}).
						SetName("hub").
						SetDefinition((&model_starlark_pb.Repo_DefinitionBuilder{}).
							SetRepositoryRuleIdentifier("@@rules+//ext:defs.bzl%my_repo_rule").
							SetAttrValues(newStructFields([]string{"dep"}, newStringValue(":x")).Build()).
							SetLabelBasePackage(labelBasePackage).Build()).Build()).Build()))
		}, value)
		value.Discard()
	}

	t.Run("UseRepoRule", func(t *testing.T) {
		// Labels in attributes of repos declared using
		// use_repo_rule() need to be resolved relative to the
		// root package of the module containing the call, even
		// if it is not the root module.
		e := newEnvironment()
		e.EXPECT().GetRootModuleValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.RootModule_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
				(&model_analysis_pb.RootModule_ValueBuilder{}).SetRootModuleName("my_module"),
			)))
		e.EXPECT().GetModuleDotBazelContentsValue(
			eqKey((&model_analysis_pb.ModuleDotBazelContents_KeyBuilder{}).SetModuleInstance("rules+")),
		).Return(newTestModuleDotBazelContentsValue(`
module(name = "rules")

my_repo_rule = use_repo_rule("//ext:defs.bzl", "my_repo_rule")
my_repo_rule(name = "hub", dep = ":x")
`))
		requireHubRepo(t, e, "rules++", "@@rules+")
	})

	t.Run("ModuleExtension", func(t *testing.T) {
		// For repos declared by a module extension, labels need
		// to be resolved relative to the package of the .bzl
		// file provided to use_extension().
		implementation, program := compileTestBzlFunction(t, "@@rules+//ext:defs.bzl", `
def _repo_impl(rctx):
    pass

my_repo_rule = repository_rule(implementation = _repo_impl, attrs = {"dep": attr.label()})

def _ext_impl(mctx):
    my_repo_rule(name = "hub", dep = ":x")
`, "_ext_impl")

		e := newEnvironment()
		e.EXPECT().GetBuiltinsModuleNamesValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.BuiltinsModuleNames_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.BuiltinsModuleNames_ValueBuilder{})))
		e.EXPECT().GetUsedModuleExtensionValue(
			eqKey((&model_analysis_pb.UsedModuleExtension_KeyBuilder{}).SetModuleExtension("rules++abcdef+ext")),
		).Return(testMessageBuilderView[model_analysis_pb.UsedModuleExtension_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.UsedModuleExtension_ValueBuilder{}).
			SetModuleExtension((&model_analysis_pb.ModuleExtensionBuilder{}).
				SetIdentifier("@@rules+//ext:defs.bzl%ext").Build()))))
		e.EXPECT().GetRepoStrategyValue(
			eqKey((&model_analysis_pb.RepoStrategy_KeyBuilder{}).SetStarlarkIdentifier("ext")),
		).Return(testMessageBuilderView[model_analysis_pb.RepoStrategy_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.RepoStrategy_ValueBuilder{}).
			SetRepoPlatformName("linux"))))
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//ext:defs.bzl%ext")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](model_core.Nested(implementation, (&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
			SetGlobal((&model_starlark_pb.ValueBuilder{}).
				SetModuleExtension((&model_starlark_pb.ModuleExtensionBuilder{}).
					SetImplementation(protorecordtest.EmbedWithSameLinks(implementation.Message)).Build()).Build()))))
		e.EXPECT().GetCompiledBzlFileValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFile_ValueView](model_core.Nested(program, (&model_analysis_pb.CompiledBzlFile_ValueBuilder{}).
				SetCompiledProgram(protorecordtest.EmbedWithSameLinks(program.Message))))).AnyTimes()
		requireHubRepo(t, e, "rules++abcdef+ext", "@@rules+//ext")
	})

	t.Run("MissingStarlarkValueEncoders", func(t *testing.T) {
		// Evaluation should be restarted if the encoders are
		// missing, while the other parameters are available.
		e := NewMockModuleExtensionReposEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(nil, false).MinTimes(1)
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(nil, true)

		_, err := bct.computer.ComputeModuleExtensionReposValue(
			ctx,
			testBuilderView[model_analysis_pb.ModuleExtensionRepos_KeyView]((&model_analysis_pb.ModuleExtensionRepos_KeyBuilder{}).
				SetModuleExtension("rules_foo++abcdef+ext")),
			e,
		)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}
