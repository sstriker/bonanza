package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// testTargetDependencies is the native representation of a
// TargetDependencies message, for comparison in tests.
type testTargetDependencies struct {
	TargetName string
	Explicit   []string
	Implicit   []string
	Unresolved []testUnresolvedDependency
}

type testUnresolvedDependency struct {
	Label      string
	Message    string
	IsImplicit bool
}

func getTestTargetDependencies(t *testing.T, value model_analysis_pb.PackageDependencies_ValueView) []testTargetDependencies {
	t.Helper()
	var targets []testTargetDependencies
	for node := range value.GetTargets().Values() {
		require.Equal(t, model_core_btree_pb.Node_Leaf_case, node.WhichLevel())
		leaf := node.GetLeaf()
		target := testTargetDependencies{
			TargetName: leaf.GetTargetName(),
		}
		if l := leaf.GetExplicitDependencies(); l.Len() > 0 {
			target.Explicit = l.ToSlice()
		}
		if l := leaf.GetImplicitDependencies(); l.Len() > 0 {
			target.Implicit = l.ToSlice()
		}
		for unresolved := range leaf.GetUnresolvedDependencies().Values() {
			target.Unresolved = append(target.Unresolved, testUnresolvedDependency{
				Label:      unresolved.GetLabel(),
				Message:    unresolved.GetMessage(),
				IsImplicit: unresolved.GetIsImplicit(),
			})
		}
		targets = append(targets, target)
	}
	return targets
}

func TestPackageDependencies(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const unknownX = "@@[unknown repo 'x' requested from @@main+]//:y"
	const unknownZ = "@@[unknown repo 'z' requested from @@main+]//:w"

	newEnvironment := func(t *testing.T) (*MockPackageDependenciesEnvironmentForTesting, *testTargetDefinitions) {
		e := NewMockPackageDependenciesEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		return e, expectTargetDefinitions(e.EXPECT())
	}
	expectRule := func(e *MockPackageDependenciesEnvironmentForTesting) {
		// A rule with an explicit attribute, an output
		// attribute, an attribute that falls back to its
		// default value and a private attribute.
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:defs.bzl%my_rule")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](newRuleDefinitionValue(
			model_starlark_pb.Rule_Definition_NON_EXECUTABLE,
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("_tool").
				SetAttr((&model_starlark_pb.AttrBuilder{}).
					SetDefault(labelValue("@@main+//:tool").Build()).
					SetLabel((&model_starlark_pb.Attr_LabelTypeBuilder{}).Build()).Build()),
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("deps").
				SetAttr((&model_starlark_pb.AttrBuilder{}).
					SetDefault(labelListValue().Build()).
					SetLabelList((&model_starlark_pb.Attr_LabelListTypeBuilder{}).Build()).Build()),
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("out").
				SetAttr((&model_starlark_pb.AttrBuilder{}).
					SetOutput((&model_starlark_pb.Attr_OutputTypeBuilder{}).Build()).Build()),
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("srcs").
				SetAttr((&model_starlark_pb.AttrBuilder{}).
					SetDefault(labelListValue("@@main+//:default_src", unknownX, unknownZ).Build()).
					SetLabelList((&model_starlark_pb.Attr_LabelListTypeBuilder{}).Build()).Build()),
		))).AnyTimes()
	}
	ruleTarget := func(deps ...string) *model_starlark_pb.Target_DefinitionBuilder {
		return (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@rules+//:defs.bzl%my_rule").
				SetPublicAttrValues(protorecord.BuildRepeatedMessage(
					// deps.
					(&model_starlark_pb.RuleTarget_PublicAttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup(labelListValue(deps...)).Build())).Build(),
					// out.
					(&model_starlark_pb.RuleTarget_PublicAttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup(labelValue("@@main+//foo:out.txt")).Build())).Build(),
					// srcs, falling back to the default value.
					(&model_starlark_pb.RuleTarget_PublicAttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build())).Build())).Build(),
				)).Build())
	}
	computePackageDependencies := func(e *MockPackageDependenciesEnvironmentForTesting) ([]testTargetDependencies, error) {
		value, err := bct.computer.ComputePackageDependenciesValue(ctx, testBuilderView[model_analysis_pb.PackageDependencies_KeyView]((&model_analysis_pb.PackageDependencies_KeyBuilder{}).SetPackage("@@main+//foo")), e)
		if err != nil {
			return nil, err
		}
		return getTestTargetDependencies(t, testBuilderView[model_analysis_pb.PackageDependencies_ValueView](value.Message)), nil
	}

	t.Run("Success", func(t *testing.T) {
		// Explicit and implicit dependencies of all targets in
		// the package should be returned, sorted by target
		// name. Labels that can't be made canonical should be
		// recorded per target, instead of causing failures.
		e, targetDefinitions := newEnvironment(t)
		expectRule(e)
		targetDefinitions.add("@@main+//foo:alias", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetAlias((&model_starlark_pb.AliasBuilder{}).
				SetActual(valueSelectGroup(labelValue(unknownX)).Build()).Build()).Build())
		targetDefinitions.add("@@main+//foo:gen", ruleTarget("@@main+//foo:src.txt", unknownX, "@@main+//:tool").Build())
		targetDefinitions.add("@@main+//foo:out.txt", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetPredeclaredOutputFileTarget((&model_starlark_pb.PredeclaredOutputFileTargetBuilder{}).
				SetOwnerTargetName("gen").Build()).Build())
		targetDefinitions.add("@@main+//foo:src.txt", newSourceFileTargetDefinition().Build())

		targets, err := computePackageDependencies(e)
		require.NoError(t, err)
		require.Equal(t, []testTargetDependencies{
			{
				TargetName: "alias",
				Unresolved: []testUnresolvedDependency{{
					Label:   unknownX,
					Message: "invalid label \"" + unknownX + "\": unknown repo 'x' requested from @@main+",
				}},
			},
			{
				TargetName: "gen",
				// @@main+//:tool is both an explicit and
				// an implicit dependency.
				Explicit: []string{"@@main+//:tool", "@@main+//foo:src.txt"},
				Implicit: []string{"@@main+//:default_src"},
				Unresolved: []testUnresolvedDependency{
					{
						Label:   unknownX,
						Message: "attr \"deps\": invalid label \"" + unknownX + "\": unknown repo 'x' requested from @@main+",
					},
					{
						Label:      unknownZ,
						Message:    "attr \"srcs\": invalid label \"" + unknownZ + "\": unknown repo 'z' requested from @@main+",
						IsImplicit: true,
					},
				},
			},
			{
				TargetName: "out.txt",
				Explicit:   []string{"@@main+//foo:gen"},
			},
			{
				TargetName: "src.txt",
			},
		}, targets)
	})

	t.Run("MacroInstances", func(t *testing.T) {
		// Targets declared by macro instances, including nested
		// ones, should be included, sorted by name together with
		// the targets declared at the top level.
		e := NewMockPackageDependenciesEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		for _, entry := range []struct {
			macroInstanceName []string
			declarations      declarations
		}{
			{nil, newDeclarations(newSourceFileTargetDeclaration("c")).withMacroExpansionContexts("b")},
			{[]string{"b"}, newDeclarations(newSourceFileTargetDeclaration("b"), newSourceFileTargetDeclaration("b_z")).withMacroExpansionContexts("_a")},
			{[]string{"b", "_a"}, newDeclarations(newSourceFileTargetDeclaration("b_a"))},
		} {
			e.EXPECT().GetPackageValue(
				eqKey((&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@main+//foo").SetMacroInstanceName(protorecord.BuildRepeatedString(entry.macroInstanceName...))),
			).Return(testMessageBuilderView[model_analysis_pb.Package_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestMessages(setTestMessages(&model_analysis_pb.Package_ValueBuilder{}, entry.declarations.targets, (*model_analysis_pb.Package_ValueBuilder).SetTargets), entry.declarations.macroExpansionContexts, (*model_analysis_pb.Package_ValueBuilder).SetMacroExpansionContexts)))).AnyTimes()
		}

		targets, err := computePackageDependencies(e)
		require.NoError(t, err)
		require.Equal(t, []testTargetDependencies{
			{TargetName: "b"},
			{TargetName: "b_a"},
			{TargetName: "b_z"},
			{TargetName: "c"},
		}, targets)
	})

	t.Run("MissingRuleDefinitions", func(t *testing.T) {
		// The rule definitions of all targets should be
		// requested before returning ErrMissingDependency.
		e, targetDefinitions := newEnvironment(t)
		for _, name := range []string{"a", "b"} {
			targetDefinitions.add("@@main+//foo:"+name, (&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier("@@rules+//:defs.bzl%rule_"+name).Build()).Build())
			e.EXPECT().GetCompiledBzlFileGlobalValue(
				eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:defs.bzl%rule_" + name)),
			).Return(model_core.Message[model_analysis_pb.CompiledBzlFileGlobal_ValueView, model_core.CreatedObjectTree]{})
		}

		_, err := computePackageDependencies(e)
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
	})
}
