package analysis_test

import (
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func labelValue(l string) *model_starlark_pb.ValueBuilder {
	return (&model_starlark_pb.ValueBuilder{}).
		SetLabel(l)
}

// testTargetDependencies is the native representation of a
// TargetDependencies message, for comparison in tests.
type testTargetDependencies struct {
	TargetName         string
	Explicit           []string
	Implicit           []string
	UnresolvedExplicit []string
	UnresolvedImplicit []string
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
			target.Explicit = getTargetLabels(t, l)
		}
		if l := leaf.GetImplicitDependencies(); l.Len() > 0 {
			target.Implicit = getTargetLabels(t, l)
		}
		if l := leaf.GetUnresolvedExplicitDependencies(); l.Len() > 0 {
			target.UnresolvedExplicit = l.ToSlice()
		}
		if l := leaf.GetUnresolvedImplicitDependencies(); l.Len() > 0 {
			target.UnresolvedImplicit = l.ToSlice()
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
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](newRuleDefinitionValueWithExecGroups(
			model_starlark_pb.Rule_Definition_NON_EXECUTABLE,
			[]string{"", "link"},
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
				SetExecGroupCompatibleWith(protorecord.BuildRepeatedMessage(
					(&model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{}).Build(),
					(&model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{}).Build(),
				)).
				SetAttrValues(protorecord.BuildRepeatedMessage(
					// _tool, left at its default value.
					(&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build())).Build())).Build(),
					// deps.
					(&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup(labelListValue(deps...)).Build())).Build(),
					// out.
					(&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup(labelValue("@@main+//foo:out.txt")).Build())).Build(),
					// srcs, falling back to the default value.
					(&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build())).Build())).Build(),
				)).Build())
	}
	computePackageDependencies := func(e *MockPackageDependenciesEnvironmentForTesting, macroInstanceName ...string) ([]testTargetDependencies, error) {
		value, err := bct.computer.ComputePackageDependenciesValue(ctx, testBuilderView[model_analysis_pb.PackageDependencies_KeyView]((&model_analysis_pb.PackageDependencies_KeyBuilder{}).
			SetPackage("@@main+//foo").
			SetMacroInstanceName(protorecord.BuildRepeatedString(macroInstanceName...))), e)
		if err != nil {
			return nil, err
		}
		return getTestTargetDependencies(t, testBuilderView[model_analysis_pb.PackageDependencies_ValueView](value.Message)), nil
	}

	t.Run("Success", func(t *testing.T) {
		// Explicit and implicit dependencies of all targets
		// declared at the top level of the package should be
		// returned, sorted by target name. Labels that can't be
		// made canonical should be recorded per target, instead
		// of causing failures.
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
				TargetName:         "alias",
				UnresolvedExplicit: []string{unknownX},
			},
			{
				TargetName: "gen",
				// @@main+//:tool and unknownX are both
				// explicit and implicit dependencies.
				Explicit:           []string{"@@main+//:tool", "@@main+//foo:src.txt"},
				Implicit:           []string{"@@main+//:default_src"},
				UnresolvedExplicit: []string{unknownX},
				UnresolvedImplicit: []string{unknownZ},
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

	t.Run("TargetKinds", func(t *testing.T) {
		e, targetDefinitions := newEnvironment(t)
		expectRule(e)
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:defs.bzl%my_test")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](newRuleDefinitionValue(model_starlark_pb.Rule_Definition_TEST)))

		// Like for rule targets, the constraint values and
		// select() conditions of target_compatible_with are
		// dependencies of an alias.
		targetDefinitions.add("@@main+//foo:alias", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetAlias((&model_starlark_pb.AliasBuilder{}).
				SetActual(valueSelectGroup(labelValue("@@main+//:actual")).Build()).
				SetTargetCompatibleWith(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_GroupBuilder{}).
					SetConditions(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_ConditionBuilder{}).
						SetConditionIdentifier("@@main+//:linux").
						SetValue(labelListValue().Build()).Build())).
					SetNoMatchValue(labelListValue("@@platforms+//:incompatible").Build()).Build())).Build()).Build())
		// Both branches of select() and the condition are
		// explicit dependencies, as are the constraint values
		// of exec_compatible_with and
		// exec_group_compatible_with. Private attributes,
		// default values and package metadata are implicit
		// dependencies. Outputs are not dependencies.
		targetDefinitions.add("@@main+//foo:rule", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@rules+//:defs.bzl%my_rule").
				SetAttrValues(protorecord.BuildRepeatedMessage(
					// _tool, left at its default value.
					(&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build())).Build())).Build(),
					// deps.
					(&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_GroupBuilder{}).
							SetConditions(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_ConditionBuilder{}).
								SetConditionIdentifier("@@main+//:linux").
								SetValue(labelListValue("@@main+//:a").Build()).Build())).
							SetNoMatchValue(labelListValue("@@main+//:b").Build()).Build())).Build(),
					// out.
					(&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup(labelValue("@@main+//foo:out.txt")).Build())).Build(),
					// srcs, falling back to the default value.
					(&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build())).Build())).Build(),
				)).
				SetExecGroupCompatibleWith(protorecord.BuildRepeatedMessage(
					(&model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{}).
						SetConstraintValues(protorecord.BuildRepeatedString("@@platforms+//os:linux")).Build(),
					(&model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{}).
						SetConstraintValues(protorecord.BuildRepeatedString("@@platforms+//cpu:x86_64")).Build(),
				)).
				SetInheritableAttrs((&model_starlark_pb.InheritableAttrsBuilder{}).
					SetPackageMetadata(protorecord.BuildRepeatedString("@@main+//:license")).Build()).Build()).Build())
		// Tests listed by a test suite are explicit
		// dependencies, regardless of the test suite's filters.
		targetDefinitions.add("@@main+//foo:suite", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetTestSuite((&model_starlark_pb.TestSuiteBuilder{}).
				SetTests(protorecord.BuildAll(newTestSuiteTests("@@main+//bar:nested_suite", "@@main+//foo:test"))).
				SetPositiveTags(protorecord.BuildRepeatedString("integration")).
				SetSizes(protorecord.BuildRepeatedInt[model_starlark_pb.TestSize](model_starlark_pb.TestSize_SMALL)).Build()).Build())
		// Conditions of select() expressions in attributes that
		// are specific to tests are dependencies as well.
		targetDefinitions.add("@@main+//foo:test", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@rules+//:defs.bzl%my_test").
				SetTest((&model_starlark_pb.RuleTarget_TestBuilder{}).
					SetShardCount(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_GroupBuilder{}).
						SetConditions(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_ConditionBuilder{}).
							SetConditionIdentifier("@@main+//:many_shards").
							SetValue((&model_starlark_pb.ValueBuilder{}).
								SetInt([]byte{8}).Build()).Build())).
						SetNoMatchValue((&model_starlark_pb.ValueBuilder{}).
							SetInt([]byte{1}).Build()).Build())).
					SetArgs(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_GroupBuilder{}).
						SetConditions(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_ConditionBuilder{}).
							SetConditionIdentifier("@@main+//:verbose").
							SetValue((&model_starlark_pb.ValueBuilder{}).
								SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).Build()).Build()).Build())).
						SetNoMatchValue((&model_starlark_pb.ValueBuilder{}).
							SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).Build()).Build()).Build())).Build()).Build()).Build())

		targets, err := computePackageDependencies(e)
		require.NoError(t, err)
		require.Equal(t, []testTargetDependencies{
			{
				TargetName: "alias",
				Explicit:   []string{"@@main+//:actual", "@@main+//:linux", "@@platforms+//:incompatible"},
			},
			{
				TargetName:         "rule",
				Explicit:           []string{"@@main+//:a", "@@main+//:b", "@@main+//:linux", "@@platforms+//cpu:x86_64", "@@platforms+//os:linux"},
				Implicit:           []string{"@@main+//:default_src", "@@main+//:license", "@@main+//:tool"},
				UnresolvedImplicit: []string{unknownX, unknownZ},
			},
			{
				TargetName: "suite",
				Explicit:   []string{"@@main+//bar:nested_suite", "@@main+//foo:test"},
			},
			{
				TargetName: "test",
				Explicit:   []string{"@@main+//:many_shards", "@@main+//:verbose"},
			},
		}, targets)
	})

	t.Run("MacroInstances", func(t *testing.T) {
		// Only the targets declared at the level of the key
		// should be returned. Macro instances should not be
		// expanded. The mock fails if a value of Package other
		// than the one of the key is requested.
		packages := map[string]declarations{
			"":  newDeclarations(newSourceFileTargetDeclaration("c")).withMacroExpansionContexts("b"),
			"b": newDeclarations(newSourceFileTargetDeclaration("b"), newSourceFileTargetDeclaration("b_z")).withMacroExpansionContexts("_a"),
		}
		for _, macroInstanceName := range [][]string{nil, {"b"}} {
			d := packages[strings.Join(macroInstanceName, "")]
			e := NewMockPackageDependenciesEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetPackageValue(
				eqKey((&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@main+//foo").SetMacroInstanceName(protorecord.BuildRepeatedString(macroInstanceName...))),
			).Return(testMessageBuilderView[model_analysis_pb.Package_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestMessages(setTestMessages(&model_analysis_pb.Package_ValueBuilder{}, d.targets, (*model_analysis_pb.Package_ValueBuilder).SetTargets), d.macroExpansionContexts, (*model_analysis_pb.Package_ValueBuilder).SetMacroExpansionContexts))))

			targets, err := computePackageDependencies(e, macroInstanceName...)
			require.NoError(t, err)
			if macroInstanceName == nil {
				require.Equal(t, []testTargetDependencies{{TargetName: "c"}}, targets)
			} else {
				require.Equal(t, []testTargetDependencies{{TargetName: "b"}, {TargetName: "b_z"}}, targets)
			}
		}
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
