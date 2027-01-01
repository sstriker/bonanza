package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRuleTargetIncomingEdgeTransition(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// A transition that writes the value of an attr into a label
	// setting. If the attr is not available, it writes a fallback.
	implementation, program := compileTestBzlFunction(
		t,
		"@@rules+//:defs.bzl",
		`
def _impl(settings, attr):
    return {"@@rules+//:setting": getattr(attr, "value", "@@main+//:unavailable")}
`,
		"_impl",
	)

	newEnvironment := func() *MockRuleTargetIncomingEdgeTransitionEnvironmentForTesting {
		e := NewMockRuleTargetIncomingEdgeTransitionEnvironmentForTesting(ctrl)
		capturer := createdObjectTreeCapturer{}
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(capturer.CaptureCreatedObject).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).
			DoAndReturn(capturer.ReferenceObject).AnyTimes()
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).
			Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).
			Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).
			Return(bct.newFileCreationParameters(), true).AnyTimes()
		e.EXPECT().GetBuiltinsModuleNamesValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.BuiltinsModuleNames_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuiltinsModuleNames_ValueBuilder {
				return &model_analysis_pb.BuiltinsModuleNames_ValueBuilder{}
			})).AnyTimes()
		e.EXPECT().GetCompiledBzlFileValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFile_ValueView](model_core.Nested(program, (&model_analysis_pb.CompiledBzlFile_ValueBuilder{}).
				SetCompiledProgram(protorecordtest.EmbedWithSameLinks(program.Message))))).
			AnyTimes()

		// Rule having a single attr that is accessed by its
		// incoming edge transition.
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:defs.bzl%my_rule")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](model_core.Nested(implementation, (&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
			SetGlobal((&model_starlark_pb.ValueBuilder{}).
				SetRule((&model_starlark_pb.RuleBuilder{}).
					SetDefinition((&model_starlark_pb.Rule_DefinitionBuilder{}).
						SetAttrs(protorecord.BuildRepeatedMessage((&model_starlark_pb.NamedAttrBuilder{}).
							SetName("value").
							SetAttr((&model_starlark_pb.AttrBuilder{}).
								SetString_((&model_starlark_pb.Attr_StringTypeBuilder{}).Build()).
								SetDefault(stringValue("@@main+//:default").Build()).Build()).Build())).
						SetCfgTransition((&model_starlark_pb.TransitionBuilder{}).
							SetUserDefined((&model_starlark_pb.Transition_UserDefinedBuilder{}).
								SetDefinition((&model_starlark_pb.Transition_UserDefined_DefinitionBuilder{}).
									SetCanonicalPackage("@@rules+").
									SetDynamic((&model_starlark_pb.Transition_UserDefined_Definition_DynamicBuilder{}).
										SetImplementation(protorecordtest.EmbedWithSameLinks(implementation.Message)).
										SetOutputs(protorecord.BuildRepeatedString("@@rules+//:setting")).Build()).Build()).Build()).Build()).Build()).Build()).Build())))).
			AnyTimes()

		// Label setting that is written by the transition.
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage("@@rules+").
					SetToLabel("@@rules+//:setting").
					SetStopAtLabelSetting(true)
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			(&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel("@@rules+//:setting"),
		))).AnyTimes()
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel("@@rules+//:setting")),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetLabelSetting((&model_starlark_pb.LabelSettingBuilder{}).Build()).Build())))).
			AnyTimes()
		return e
	}
	expectTarget := func(e *MockRuleTargetIncomingEdgeTransitionEnvironmentForTesting, valueParts ...protorecord.Built[model_starlark_pb.Select_GroupView]) {
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel("@@main+//:foo")),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier("@@rules+//:defs.bzl%my_rule").
					SetAttrValues(protorecord.BuildRepeatedMessage((&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueParts...)).Build())).Build()).Build()))))
	}
	// expectConfigSetting adds expectations for obtaining the build
	// settings on which the condition of the select() depends.
	expectConfigSetting := func(e *MockRuleTargetIncomingEdgeTransitionEnvironmentForTesting, flagLabels ...string) {
		// The condition should be visible from the package
		// containing the select(), but aliases should be
		// expanded from within the condition's own package.
		for _, fromPackage := range []string{"@@main+//settings", "@@main+"} {
			e.EXPECT().GetVisibleTargetValue(
				eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
					return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
						SetConfigurationReference(newTestConfigurationReference(patcher)).
						SetFromPackage(fromPackage).
						SetToLabel("@@main+//settings:condition")
				}),
			).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
				(&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel("@@main+//settings:condition"),
			)))
		}
		entries := make([]*model_starlark_pb.Dict_EntryNodeBuilder, 0, len(flagLabels))
		for _, flagLabel := range flagLabels {
			entries = append(entries, (&model_starlark_pb.Dict_EntryNodeBuilder{}).
				SetLeaf((&model_starlark_pb.Dict_EntryBuilder{}).
					SetKey(labelValue(flagLabel).Build()).
					SetValue(stringValue("x").Build()).Build()))
		}
		e.EXPECT().GetTargetProviderValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
				return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
					SetTarget((&model_analysis_pb.TargetIdBuilder{}).
						SetLabel("@@main+//settings:condition").
						SetVariant((&model_starlark_pb.TargetVariantBuilder{}).
							SetConfigurationReference(newTestConfigurationReference(patcher)).Build()).Build()).
					SetProviderIdentifier("@@builtins_core+//:exports.bzl%ConfigSettingInfo")
			}),
		).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
			SetFields(newStructFields(
				[]string{"flag_values"},
				(&model_starlark_pb.ValueBuilder{}).SetDict((&model_starlark_pb.DictBuilder{}).
					SetEntries(protorecord.BuildAll(entries)).Build()),
			).Build()))))
	}
	// expectFlag adds expectations for expanding aliases of a build
	// setting that is inspected by the condition.
	expectFlag := func(e *MockRuleTargetIncomingEdgeTransitionEnvironmentForTesting, flagLabel, actualLabel string) {
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetConfigurationReference(newTestConfigurationReference(patcher)).
					SetFromPackage("@@main+//settings").
					SetToLabel(flagLabel).
					SetStopAtLabelSetting(true)
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			(&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(actualLabel),
		)))
	}
	selectKey := eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.Select_KeyBuilder {
		return (&model_analysis_pb.Select_KeyBuilder{}).
			SetConditionIdentifiers(protorecord.BuildRepeatedString("@@main+//settings:condition")).
			SetConfigurationReference(newTestConfigurationReference(patcher)).
			SetFromPackage("@@main+")
	})
	expectSelect := func(e *MockRuleTargetIncomingEdgeTransitionEnvironmentForTesting, conditionIndices ...uint32) {
		e.EXPECT().GetSelectValue(selectKey).
			Return(testMessageBuilderView[model_analysis_pb.Select_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Select_ValueBuilder{}).
				SetConditionIndices(protorecord.BuildRepeatedInt(conditionIndices...)))))
	}
	newSelectGroup := func() *model_starlark_pb.Select_GroupBuilder {
		return (&model_starlark_pb.Select_GroupBuilder{}).
			SetConditions(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_ConditionBuilder{}).
				SetConditionIdentifier("@@main+//settings:condition").
				SetValue(stringValue("@@main+//:matching").Build()).Build()))
	}
	selectWithDefault := newSelectGroup().
		SetNoMatchValue(stringValue("@@main+//:not_matching").Build()).Build()

	compute := func(e *MockRuleTargetIncomingEdgeTransitionEnvironmentForTesting) (model_core.PatchedMessage[*model_analysis_pb.RuleTargetIncomingEdgeTransition_ValueBuilder, model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRuleTargetIncomingEdgeTransitionValue(
			ctx,
			newBuilderView[model_analysis_pb.RuleTargetIncomingEdgeTransition_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RuleTargetIncomingEdgeTransition_KeyBuilder {
				return (&model_analysis_pb.RuleTargetIncomingEdgeTransition_KeyBuilder{}).
					SetLabel("@@main+//:foo").
					SetConfigurationReference(newTestConfigurationReference(patcher))
			}),
			e,
		)
	}
	// requireSetting checks that the transition assigned a given
	// value to the label setting.
	requireSetting := func(t *testing.T, e *MockRuleTargetIncomingEdgeTransitionEnvironmentForTesting, want string) {
		t.Helper()
		value, err := compute(e)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RuleTargetIncomingEdgeTransition_ValueBuilder {
			return (&model_analysis_pb.RuleTargetIncomingEdgeTransition_ValueBuilder{}).
				SetOutputConfigurationReference(attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]] {
					return (&list_pb.ListBuilder[model_starlark_pb.BuildSettingOverrideListView]{}).SetElements(protorecord.BuildAll([]*model_starlark_pb.BuildSettingOverrideListBuilder{
						(&model_starlark_pb.BuildSettingOverrideListBuilder{}).
							SetLeaf((&model_starlark_pb.BuildSettingOverrideBuilder{}).
								SetLabel("@@bazel_tools+//command_line_option:platforms").
								SetValue(labelListValue("@@platforms+//host").Build()).Build()),
						(&model_starlark_pb.BuildSettingOverrideListBuilder{}).
							SetLeaf((&model_starlark_pb.BuildSettingOverrideBuilder{}).
								SetLabel("@@rules+//:setting").
								SetValue(labelValue(want).Build()).Build()),
					})).Build()
				})).Build())
		}, value)
	}

	t.Run("NoSelect", func(t *testing.T) {
		e := newEnvironment()
		expectTarget(e, valueSelectGroup(stringValue("@@main+//:plain")).Build())

		requireSetting(t, e, "@@main+//:plain")
	})

	t.Run("SelectMatching", func(t *testing.T) {
		// Selects should be resolved using the configuration
		// that is provided to the transition.
		e := newEnvironment()
		expectTarget(e, selectWithDefault)
		expectConfigSetting(e, "@@main+//:flag")
		expectFlag(e, "@@main+//:flag", "@@main+//:flag")
		expectSelect(e, 0)

		requireSetting(t, e, "@@main+//:matching")
	})

	t.Run("SelectDefault", func(t *testing.T) {
		// Conditions such as constraint values don't depend on
		// any build settings. rules_python uses these to set
		// the default value of "config_settings".
		e := newEnvironment()
		expectTarget(e, selectWithDefault)
		expectConfigSetting(e)
		expectSelect(e)

		requireSetting(t, e, "@@main+//:not_matching")
	})

	t.Run("SelectNone", func(t *testing.T) {
		// If the select() yields None, the default value of the
		// attr should be used.
		e := newEnvironment()
		expectTarget(e, newSelectGroup().SetNoMatchValue((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build()).Build()).Build())
		expectConfigSetting(e)
		expectSelect(e)

		requireSetting(t, e, "@@main+//:default")
	})

	t.Run("SelectNoMatch", func(t *testing.T) {
		// The attr should be omitted if none of the conditions
		// match, as opposed to causing a failure.
		e := newEnvironment()
		expectTarget(e, newSelectGroup().SetNoMatchError("no match").Build())
		expectConfigSetting(e)
		expectSelect(e)

		requireSetting(t, e, "@@main+//:unavailable")
	})

	t.Run("SelectOnTransitionOutput", func(t *testing.T) {
		// If the condition depends on a build setting that the
		// transition may change, the attr should be omitted.
		// This should also work if it is accessed through an
		// alias.
		e := newEnvironment()
		expectTarget(e, selectWithDefault)
		expectConfigSetting(e, "@@main+//:alias")
		expectFlag(e, "@@main+//:alias", "@@rules+//:setting")

		requireSetting(t, e, "@@main+//:unavailable")
	})

	t.Run("SelectMissingDependency", func(t *testing.T) {
		e := newEnvironment()
		expectTarget(e, selectWithDefault)
		expectConfigSetting(e)
		e.EXPECT().GetSelectValue(selectKey).
			Return(model_core.Message[model_analysis_pb.Select_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}
