package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestQueryResult(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// Apparent repo names should be resolved from the perspective
	// of the root module. The resulting canonical query should be
	// requested in normal form.
	e := NewMockQueryResultEnvironmentForTesting(ctrl)
	targetDefinitions := expectTargetDefinitions(e.EXPECT())
	e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
	e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(bct.newDirectoryReaders(), true).AnyTimes()
	e.EXPECT().GetSourceTreeValue(gomock.Any()).Return(newTestSourceTreeValue("foo+/BUILD.bazel")).AnyTimes()
	e.EXPECT().GetRootModuleValue(
		eqKey(&model_analysis_pb.RootModule_KeyBuilder{}),
	).Return(testMessageBuilderView[model_analysis_pb.RootModule_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.RootModule_ValueBuilder{}).
		SetRootModuleName("main")))).AnyTimes()
	e.EXPECT().GetCanonicalRepoNameValue(
		eqKey((&model_analysis_pb.CanonicalRepoName_KeyBuilder{}).SetFromCanonicalRepo("main+").SetToApparentRepo("foo")),
	).Return(testMessageBuilderView[model_analysis_pb.CanonicalRepoName_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.CanonicalRepoName_ValueBuilder{}).
		SetToCanonicalRepo("foo+")))).AnyTimes()
	e.EXPECT().GetQueryExpansionValue(
		eqKey((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery("let v0 = deps(@@foo+//:x) in $v0 - $v0").SetIncludeImplicitDeps(true)),
	).Return(testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](newQueryExpansionValue("@@foo+//:x")))
	targetDefinitions.addValue("@@foo+//:x", newSourceFileTargetValue())

	value, err := bct.computer.ComputeQueryResultValue(ctx, testMessageBuilderView[model_analysis_pb.QueryResult_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.QueryResult_KeyBuilder{}).
		SetQuery("deps(@foo//:x) - deps(@@foo+//:x)").
		SetIncludeImplicitDeps(true).
		SetDefinitionDetail(model_analysis_pb.QueryTarget_FULL))).Message, e)
	require.NoError(t, err)
	requireEqualBuilders(t, (&model_analysis_pb.QueryResult_ValueBuilder{}).
		SetTargets(protorecord.BuildRepeatedMessage((&model_analysis_pb.QueryTargetListBuilder{}).
			SetLeaf((&model_analysis_pb.QueryTargetBuilder{}).
				SetLabel("@@foo+//:x").
				SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
					SetSourceFileTarget((&model_starlark_pb.SourceFileTargetBuilder{}).Build()).Build()).Build()).Build())), value.Message)
}

func TestQueryResultDependencyOrder(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	e := NewMockQueryResultEnvironmentForTesting(ctrl)
	e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
	e.EXPECT().GetRootModuleValue(
		eqKey(&model_analysis_pb.RootModule_KeyBuilder{}),
	).Return(testMessageBuilderView[model_analysis_pb.RootModule_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.RootModule_ValueBuilder{}).
		SetRootModuleName("main")))).AnyTimes()
	e.EXPECT().GetQueryExpansionValue(
		eqKey((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery("@@main+//...").SetIncludeImplicitDeps(false)),
	).Return(testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](newQueryExpansionValue(
		"@@main+//a:x",
		"@@main+//a/c:v",
		"@@main+//a-b:w",
		"@@main+//b:y",
		"@@main+//tools:defs.bzl",
		"@@other+//:z",
	)))

	// Directory //tools is not a package, as it does not contain
	// a BUILD file. Its value of PackageDependencies must thus not
	// be requested.
	e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(bct.newDirectoryReaders(), true).AnyTimes()
	e.EXPECT().GetSourceTreeValue(gomock.Any()).Return(newTestSourceTreeValue(
		"main+/a/BUILD.bazel",
		"main+/a/c/BUILD.bazel",
		"main+/a-b/BUILD.bazel",
		"main+/b/BUILD.bazel",
		"main+/tools/defs.bzl",
		"other+/BUILD.bazel",
	)).AnyTimes()

	// Dependencies on targets that are not part of the results
	// must be ignored, as must dependencies that cannot be resolved,
	// and implicit dependencies if they are not requested. There is
	// a cycle between //a:x and //b:y.
	expectPackageDependencies := func(canonicalPackage string, targets ...*model_analysis_pb.TargetDependenciesBuilder) {
		elements := make([]protorecord.Built[model_analysis_pb.TargetDependenciesListView], 0, len(targets))
		for _, target := range targets {
			elements = append(elements, (&model_analysis_pb.TargetDependenciesListBuilder{}).SetLeaf(target.Build()).Build())
		}
		e.EXPECT().GetPackageDependenciesValue(
			eqKey((&model_analysis_pb.PackageDependencies_KeyBuilder{}).SetPackage(canonicalPackage)),
		).Return(testMessageBuilderView[model_analysis_pb.PackageDependencies_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			(&model_analysis_pb.PackageDependencies_ValueBuilder{}).SetTargets(protorecord.BuildRepeatedMessage(elements...)),
		))).AnyTimes()
	}
	targetDependencies := func(targetName string, explicitDependencies, implicitDependencies []string) *model_analysis_pb.TargetDependenciesBuilder {
		b := setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels(explicitDependencies...), (*model_analysis_pb.TargetDependenciesBuilder).SetExplicitDependencies)
		return setTestMessages(b, newTargetLabels(implicitDependencies...), (*model_analysis_pb.TargetDependenciesBuilder).SetImplicitDependencies).
			SetTargetName(targetName)
	}
	expectPackageDependencies("@@main+//a", targetDependencies("x", []string{"@@main+//b:y", "@@main+//d:outside", "@@other+//:z"}, []string{"@@main+//a/c:v"}))
	expectPackageDependencies("@@main+//a/c", targetDependencies("v", []string{"@@main+//a:x"}, nil))
	expectPackageDependencies("@@main+//a-b", targetDependencies("w", nil, nil).
		SetUnresolvedExplicitDependencies(protorecord.BuildRepeatedString("@@[unknown repo 'foo' requested from @@main+]//:x")))
	expectPackageDependencies("@@main+//b", targetDependencies("y", []string{"@@main+//a:x", "@@main+//a-b:w"}, nil))
	// Source files that are not referenced by exports_files()
	// have no entries. The package is then checked for macro
	// instances that may declare them.
	expectPackageDependencies("@@other+")
	e.EXPECT().GetPackageValue(
		eqKey((&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@other+")),
	).Return(testMessageBuilderView[model_analysis_pb.Package_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.Package_ValueBuilder{}))).AnyTimes()

	value, err := bct.computer.ComputeQueryResultValue(ctx, testMessageBuilderView[model_analysis_pb.QueryResult_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.QueryResult_KeyBuilder{}).
		SetQuery("@@main+//...").
		SetDefinitionDetail(model_analysis_pb.QueryTarget_NONE).
		SetOrder(model_analysis_pb.QueryResult_DEPENDENCIES))).Message, e)
	require.NoError(t, err)

	// Like Bazel, labels in the root module's repo come first, and
	// package paths are compared as strings, so that //a-b sorts
	// before //a/c. A depth-first search is performed from //a:x,
	// which visits //b:y, //a-b:w and @@other+//:z. Searches
	// performed from //a/c:v and //tools:defs.bzl visit no other
	// targets.
	var labels []string
	for target := range testBuilderView[model_analysis_pb.QueryResult_ValueView](value.Message).GetTargets().Values() {
		labels = append(labels, target.GetLeaf().GetLabel())
	}
	require.Equal(t, []string{
		"@@main+//tools:defs.bzl",
		"@@main+//a/c:v",
		"@@main+//a:x",
		"@@other+//:z",
		"@@main+//b:y",
		"@@main+//a-b:w",
	}, labels)
}

func TestQueryResultDependencyOrderMissingDependencies(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// If the dependencies of the targets are not available yet,
	// the definitions of the targets should still be requested
	// before returning ErrMissingDependency, so that they can be
	// computed in parallel.
	e := NewMockQueryResultEnvironmentForTesting(ctrl)
	e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
	e.EXPECT().GetRootModuleValue(
		eqKey(&model_analysis_pb.RootModule_KeyBuilder{}),
	).Return(testMessageBuilderView[model_analysis_pb.RootModule_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.RootModule_ValueBuilder{}).
		SetRootModuleName("main")))).AnyTimes()
	e.EXPECT().GetQueryExpansionValue(
		eqKey((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery("@@main+//a:x").SetIncludeImplicitDeps(false)),
	).Return(testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](newQueryExpansionValue("@@main+//a:x")))
	e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(bct.newDirectoryReaders(), true).AnyTimes()
	e.EXPECT().GetSourceTreeValue(gomock.Any()).Return(newTestSourceTreeValue("main+/a/BUILD.bazel")).AnyTimes()
	e.EXPECT().GetPackageDependenciesValue(
		eqKey((&model_analysis_pb.PackageDependencies_KeyBuilder{}).SetPackage("@@main+//a")),
	).Return(model_core.Message[model_analysis_pb.PackageDependencies_ValueView, model_core.CreatedObjectTree]{})
	e.EXPECT().GetPackageValue(
		eqKey((&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@main+//a")),
	).Return(model_core.Message[model_analysis_pb.Package_ValueView, model_core.CreatedObjectTree]{})

	_, err := bct.computer.ComputeQueryResultValue(ctx, testMessageBuilderView[model_analysis_pb.QueryResult_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.QueryResult_KeyBuilder{}).
		SetQuery("@@main+//a:x").
		SetDefinitionDetail(model_analysis_pb.QueryTarget_KIND).
		SetOrder(model_analysis_pb.QueryResult_DEPENDENCIES))).Message, e)
	require.Equal(t, evaluation.ErrMissingDependency, err)
}
