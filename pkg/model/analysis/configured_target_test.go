package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestConfiguredTargetWithAspects(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newEnvironment := func() *MockConfiguredTargetEnvironmentForTesting {
		e := NewMockConfiguredTargetEnvironmentForTesting(ctrl)
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).
			AnyTimes()
		return e
	}
	expectTarget := func(e *MockConfiguredTargetEnvironmentForTesting, label string, definition *model_starlark_pb.Target_DefinitionBuilder) {
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel(label)),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition(definition.Build()))))
	}
	expectGeneratingRuleAspects := func(e *MockConfiguredTargetEnvironmentForTesting, aspectIdentifiers []string, aspectIndices []uint32) {
		e.EXPECT().GetGeneratingRuleAspectsValue(
			eqKey((&model_analysis_pb.GeneratingRuleAspects_KeyBuilder{}).SetAspectIdentifiers(protorecord.BuildRepeatedString(aspectIdentifiers...))),
		).Return(testMessageBuilderView[model_analysis_pb.GeneratingRuleAspects_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestIntList(&model_analysis_pb.GeneratingRuleAspects_ValueBuilder{}, aspectIndices, (*model_analysis_pb.GeneratingRuleAspects_ValueBuilder).SetAspectIndices))))
	}
	compute := func(e *MockConfiguredTargetEnvironmentForTesting, label string, aspects ...*model_starlark_pb.AppliedAspectBuilder) (model_core.PatchedMessage[*model_analysis_pb.ConfiguredTarget_ValueBuilder, model_core.CreatedObjectTree], error) {
		value, err := bct.computer.ComputeConfiguredTargetValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.ConfiguredTarget_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.ConfiguredTarget_KeyBuilder{}).
				SetLabel(label).
				SetVariant(newTestTargetVariant(aspects).Build()))),
			e,
		)
		if err != nil {
			return model_core.PatchedMessage[*model_analysis_pb.ConfiguredTarget_ValueBuilder, model_core.CreatedObjectTree]{}, err
		}
		return value, nil
	}
	aspect1 := (&model_starlark_pb.AppliedAspectBuilder{}).
		SetIdentifier("@@rules+//:defs.bzl%aspect1")
	aspect2 := (&model_starlark_pb.AppliedAspectBuilder{}).
		SetIdentifier("@@rules+//:defs.bzl%aspect2")
	aspect3 := (&model_starlark_pb.AppliedAspectBuilder{}).
		SetIdentifier("@@rules+//:defs.bzl%aspect3")
	predeclaredOutputFileTarget := (&model_starlark_pb.Target_DefinitionBuilder{}).
		SetPredeclaredOutputFileTarget((&model_starlark_pb.PredeclaredOutputFileTargetBuilder{}).
			SetOwnerTargetName("foo").Build())

	t.Run("MissingTarget", func(t *testing.T) {
		e := newEnvironment()
		e.EXPECT().GetTargetValue(gomock.Any()).
			Return(model_core.Message[model_analysis_pb.Target_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e, "@@main+//:foo", aspect1)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("SourceFile", func(t *testing.T) {
		// Aspects never apply to source files.
		e := newEnvironment()
		expectTarget(e, "@@main+//:foo.txt", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetSourceFileTarget((&model_starlark_pb.SourceFileTargetBuilder{}).Build()))

		value, err := compute(e, "@@main+//:foo.txt", aspect1)
		require.NoError(t, err)
		requireEqualBuilders(t, &model_analysis_pb.ConfiguredTarget_ValueBuilder{}, value.Message)
	})

	t.Run("PackageGroup", func(t *testing.T) {
		e := newEnvironment()
		expectTarget(e, "@@main+//:group", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetPackageGroup((&model_starlark_pb.PackageGroupBuilder{}).Build()))

		value, err := compute(e, "@@main+//:group", aspect1)
		require.NoError(t, err)
		requireEqualBuilders(t, &model_analysis_pb.ConfiguredTarget_ValueBuilder{}, value.Message)
	})

	t.Run("PredeclaredOutputFileNotApplyingToGeneratingRules", func(t *testing.T) {
		// If the last aspect does not set
		// apply_to_generating_rules, it does not apply.
		e := newEnvironment()
		expectTarget(e, "@@main+//:foo.out", predeclaredOutputFileTarget)
		expectGeneratingRuleAspects(e, []string{aspect1.GetIdentifier(), aspect2.GetIdentifier()}, []uint32{0})

		value, err := compute(e, "@@main+//:foo.out", aspect1, aspect2)
		require.NoError(t, err)
		requireEqualBuilders(t, &model_analysis_pb.ConfiguredTarget_ValueBuilder{}, value.Message)
	})

	t.Run("PredeclaredOutputFileApplyingToGeneratingRules", func(t *testing.T) {
		// If the last aspect sets apply_to_generating_rules, it
		// is applied to the rule target that generates the
		// output file. Preceding aspects that don't set
		// apply_to_generating_rules are omitted.
		e := newEnvironment()
		expectTarget(e, "@@main+//:foo.out", predeclaredOutputFileTarget)
		expectGeneratingRuleAspects(e, []string{aspect1.GetIdentifier(), aspect2.GetIdentifier(), aspect3.GetIdentifier()}, []uint32{1, 2})
		ownerProviderInstances := []*model_starlark_pb.StructBuilder{(&model_starlark_pb.StructBuilder{}).
			SetFields((&model_starlark_pb.Struct_FieldsBuilder{}).Build()).
			SetProviderInstanceProperties((&model_starlark_pb.Provider_InstancePropertiesBuilder{}).
				SetProviderIdentifier("@@rules+//:defs.bzl%AInfo").Build())}
		e.EXPECT().GetConfiguredTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredTarget_KeyBuilder {
				return (&model_analysis_pb.ConfiguredTarget_KeyBuilder{}).
					SetLabel("@@main+//:foo").
					SetVariant(newTestTargetVariant([]*model_starlark_pb.AppliedAspectBuilder{aspect2, aspect3}).Build())
			}),
		).Return(newBuilderView[model_analysis_pb.ConfiguredTarget_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredTarget_ValueBuilder {
			return setTestMessages(&model_analysis_pb.ConfiguredTarget_ValueBuilder{}, ownerProviderInstances, (*model_analysis_pb.ConfiguredTarget_ValueBuilder).SetProviderInstances)
		}))

		value, err := compute(e, "@@main+//:foo.out", aspect1, aspect2, aspect3)
		require.NoError(t, err)
		requireEqualBuilders(t, setTestMessages(&model_analysis_pb.ConfiguredTarget_ValueBuilder{}, ownerProviderInstances, (*model_analysis_pb.ConfiguredTarget_ValueBuilder).SetProviderInstances), value.Message)
	})
}

func TestConfiguredTargetExecCompatibleWith(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// newEnvironment creates a target of a rule having a label attr
	// with a default value, so that it depends on both
	// ConfiguredRule and ConfiguredRuleUsage. These should be
	// requested with the provided constraints.
	const ruleIdentifier = "@@rules+//:defs.bzl%my_rule"
	newEnvironment := func(execGroups []*model_starlark_pb.NamedExecGroupBuilder, constraints ...*model_analysis_pb.ConstraintBuilder) *MockConfiguredTargetEnvironmentForTesting {
		e := NewMockConfiguredTargetEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).MinTimes(1)
		e.EXPECT().GetActionEncodersObject(gomock.Any()).Return(bct.newActionEncoders(), true)
		e.EXPECT().GetDirectoryCreationParametersObject(gomock.Any()).Return(bct.newDirectoryCreationParameters(), true)
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(bct.newFileCreationParameters(), true).MinTimes(1)
		e.EXPECT().GetEmptyDefaultInfoValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.EmptyDefaultInfo_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.EmptyDefaultInfo_ValueBuilder{})))
		e.EXPECT().GetBuiltinsModuleNamesValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.BuiltinsModuleNames_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.BuiltinsModuleNames_ValueBuilder{})))
		e.EXPECT().GetRuleImplementationWrappersValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.RuleImplementationWrappers_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.RuleImplementationWrappers_ValueBuilder{})))
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier(ruleIdentifier)),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
			SetGlobal((&model_starlark_pb.ValueBuilder{}).
				SetRule((&model_starlark_pb.RuleBuilder{}).
					SetDefinition(setTestMessages(&model_starlark_pb.Rule_DefinitionBuilder{}, execGroups, (*model_starlark_pb.Rule_DefinitionBuilder).SetExecGroups).
						SetAttrs(protorecord.BuildRepeatedMessage((&model_starlark_pb.NamedAttrBuilder{}).
							SetName("dep").
							SetAttr((&model_starlark_pb.AttrBuilder{}).
								SetDefault(labelValue("@@rules+//:dep").Build()).
								SetLabel((&model_starlark_pb.Attr_LabelTypeBuilder{}).
									SetValueOptions((&model_starlark_pb.Attr_LabelOptionsBuilder{}).Build()).Build()).Build()).Build())).Build()).Build()).Build()))))
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel("@@main+//pkg:foo")),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier(ruleIdentifier).
					SetAttrValues(protorecord.BuildRepeatedMessage((&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_GroupBuilder{}).
							SetNoMatchValue((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build()).Build()).Build())).Build())).
					SetExecCompatibleWith(protorecord.BuildRepeatedString("@@platforms//os:linux")).Build()).Build()))))

		e.EXPECT().GetConfiguredRuleUsageValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredRuleUsage_KeyBuilder {
				return setTestMessages(
					(&model_analysis_pb.ConfiguredRuleUsage_KeyBuilder{}).SetIdentifier(ruleIdentifier),
					constraints,
					(*model_analysis_pb.ConfiguredRuleUsage_KeyBuilder).SetExecCompatibleWith,
				)
			}),
		).Return(model_core.Message[model_analysis_pb.ConfiguredRuleUsage_ValueView, model_core.CreatedObjectTree]{})
		e.EXPECT().GetConfiguredRuleValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredRule_KeyBuilder {
				return setTestMessages(
					(&model_analysis_pb.ConfiguredRule_KeyBuilder{}).SetIdentifier(ruleIdentifier),
					constraints,
					(*model_analysis_pb.ConfiguredRule_KeyBuilder).SetExecCompatibleWith,
				)
			}),
		).Return(model_core.Message[model_analysis_pb.ConfiguredRule_ValueView, model_core.CreatedObjectTree]{})
		return e
	}
	compute := func(e *MockConfiguredTargetEnvironmentForTesting) error {
		_, err := bct.computer.ComputeConfiguredTargetValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.ConfiguredTarget_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.ConfiguredTarget_KeyBuilder{}).
				SetLabel("@@main+//pkg:foo"))),
			e,
		)
		return err
	}

	t.Run("DefaultExecGroup", func(t *testing.T) {
		// The constraints should be resolved relative to the
		// package of the target, and be part of both keys.
		e := newEnvironment(
			[]*model_starlark_pb.NamedExecGroupBuilder{
				(&model_starlark_pb.NamedExecGroupBuilder{}).SetExecGroup((&model_starlark_pb.ExecGroupBuilder{}).Build()),
			},
			(&model_analysis_pb.ConstraintBuilder{}).
				SetSetting("@@platforms//os:os").
				SetValue("@@platforms//os:linux"),
		)
		targetPlatformRecorder{
			getVisibleTargetValue:  func(key any) *gomock.Call { return e.EXPECT().GetVisibleTargetValue(key) },
			getTargetProviderValue: func(key any) *gomock.Call { return e.EXPECT().GetTargetProviderValue(key) },
		}.expectConstraintValue("@@main+//pkg", "@@platforms//os:os", "@@platforms//os:linux")

		require.Equal(t, evaluation.ErrMissingDependency, compute(e))
	})

	t.Run("NoDefaultExecGroup", func(t *testing.T) {
		// Rules like toolchain() don't have a default exec
		// group. The constraints should not prevent properties
		// of the rule from being shared between targets.
		require.Equal(t, evaluation.ErrMissingDependency, compute(newEnvironment(nil)))
	})
}

func TestConfiguredTarget(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	t.Run("MissingStarlarkValueEncoders", func(t *testing.T) {
		// All dependencies should be requested, even if the
		// first ones are missing.
		e := NewMockConfiguredTargetEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(nil, false).MinTimes(1)
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(nil, true)
		e.EXPECT().GetEmptyDefaultInfoValue(gomock.Any()).Return(model_core.Message[model_analysis_pb.EmptyDefaultInfo_ValueView, model_core.CreatedObjectTree]{})
		e.EXPECT().GetTargetValue(gomock.Any()).Return(model_core.Message[model_analysis_pb.Target_ValueView, model_core.CreatedObjectTree]{})

		_, err := bct.computer.ComputeConfiguredTargetValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.ConfiguredTarget_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.ConfiguredTarget_KeyBuilder{}).
				SetLabel("@@main+//:foo"))),
			e,
		)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}
