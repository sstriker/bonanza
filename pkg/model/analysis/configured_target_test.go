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
				SetTarget((&model_analysis_pb.TargetIdBuilder{}).
					SetLabel(label).
					SetVariant(newTestTargetVariant(aspects).Build()).Build()))),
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
					SetTarget((&model_analysis_pb.TargetIdBuilder{}).
						SetLabel("@@main+//:foo").
						SetVariant(newTestTargetVariant([]*model_starlark_pb.AppliedAspectBuilder{aspect2, aspect3}).Build()).Build())
			}),
		).Return(newBuilderView[model_analysis_pb.ConfiguredTarget_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredTarget_ValueBuilder {
			return (&model_analysis_pb.ConfiguredTarget_ValueBuilder{}).SetAnalyzedTarget(setTestMessages(&model_analysis_pb.AnalyzedTargetBuilder{}, ownerProviderInstances, (*model_analysis_pb.AnalyzedTargetBuilder).SetProviderInstances).Build())
		}))

		value, err := compute(e, "@@main+//:foo.out", aspect1, aspect2, aspect3)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.ConfiguredTarget_ValueBuilder{}).SetAnalyzedTarget(setTestMessages(&model_analysis_pb.AnalyzedTargetBuilder{}, ownerProviderInstances, (*model_analysis_pb.AnalyzedTargetBuilder).SetProviderInstances).Build()), value.Message)
	})
}

func TestConfiguredTargetTransitiveRepos(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newEnvironment := func(definition *model_starlark_pb.Target_DefinitionBuilder) *MockConfiguredTargetEnvironmentForTesting {
		e := NewMockConfiguredTargetEnvironmentForTesting(ctrl)
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).
			AnyTimes()
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(bct.newFileCreationParameters(), true).AnyTimes()
		e.EXPECT().GetEmptyDefaultInfoValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.EmptyDefaultInfo_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.EmptyDefaultInfo_ValueBuilder{}).
				SetDefaultInfo((&model_starlark_pb.StructBuilder{}).
					SetFields((&model_starlark_pb.Struct_FieldsBuilder{}).Build()).
					SetProviderInstanceProperties((&model_starlark_pb.Provider_InstancePropertiesBuilder{}).
						SetProviderIdentifier("@@builtins_core+//:exports.bzl%DefaultInfo").Build()).Build())))).
			AnyTimes()
		e.EXPECT().GetTargetValue(eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel("@@main+//:foo"))).
			Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
				SetDefinition(definition.Build()))))
		return e
	}
	compute := func(e *MockConfiguredTargetEnvironmentForTesting) (model_core.PatchedMessage[*model_analysis_pb.ConfiguredTarget_ValueBuilder, model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeConfiguredTargetValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.ConfiguredTarget_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.ConfiguredTarget_KeyBuilder{}).
				SetTarget((&model_analysis_pb.TargetIdBuilder{}).SetLabel("@@main+//:foo").Build()))),
			e,
		)
	}
	requireTransitiveRepos := func(t *testing.T, expected []string, value *model_analysis_pb.ConfiguredTarget_ValueBuilder) {
		var actual []string
		for node := range testBuilderView[model_analysis_pb.ConfiguredTarget_ValueView](value).GetAnalyzedTarget().GetTransitiveRepos().Values() {
			actual = append(actual, node.GetLeaf().GetValue())
		}
		require.Equal(t, expected, actual)
	}

	for name, definition := range map[string]*model_starlark_pb.Target_DefinitionBuilder{
		"PackageGroup": (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetPackageGroup((&model_starlark_pb.PackageGroupBuilder{}).Build()),
		"SourceFile": (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetSourceFileTarget((&model_starlark_pb.SourceFileTargetBuilder{}).Build()),
		"TestSuite": (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetTestSuite((&model_starlark_pb.TestSuiteBuilder{}).Build()),
	} {
		t.Run(name, func(t *testing.T) {
			// Targets without any dependencies only list
			// the repo containing the target.
			value, err := compute(newEnvironment(definition))
			require.NoError(t, err)
			requireTransitiveRepos(t, []string{"main+"}, value.Message)
		})
	}

	predeclaredOutputFile := (&model_starlark_pb.Target_DefinitionBuilder{}).
		SetPredeclaredOutputFileTarget((&model_starlark_pb.PredeclaredOutputFileTargetBuilder{}).
			SetOwnerTargetName("rule").Build())
	ownerKey := eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetTransitiveRepos_KeyBuilder {
		return (&model_analysis_pb.TargetTransitiveRepos_KeyBuilder{}).
			SetTarget((&model_analysis_pb.TargetIdBuilder{}).SetLabel("@@main+//:rule").Build())
	})

	t.Run("PredeclaredOutputFileMissingOwner", func(t *testing.T) {
		e := newEnvironment(predeclaredOutputFile)
		e.EXPECT().GetTargetTransitiveReposValue(ownerKey).
			Return(model_core.Message[model_analysis_pb.TargetTransitiveRepos_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("PredeclaredOutputFile", func(t *testing.T) {
		// Predeclared output files use the transitive repos of
		// the rule target that generates them.
		e := newEnvironment(predeclaredOutputFile)
		e.EXPECT().GetTargetTransitiveReposValue(ownerKey).
			Return(testMessageBuilderView[model_analysis_pb.TargetTransitiveRepos_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetTransitiveRepos_ValueBuilder{}).
				SetTransitiveRepos(newTestRepoNameList("dep+", "main+")))))

		value, err := compute(e)
		require.NoError(t, err)
		requireTransitiveRepos(t, []string{"dep+", "main+"}, value.Message)
	})
}

func TestConfiguredTargetExecGroupCompatibleWith(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// newEnvironment creates a target of a rule having a label attr
	// with a default value, so that it depends on both
	// ConfiguredRule and ConfiguredRuleUsage. expectRuleProperties
	// expects these to be requested with the provided constraints.
	const ruleIdentifier = "@@rules+//:defs.bzl%my_rule"
	newEnvironment := func(constraintValues []*model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder, execGroups []*model_starlark_pb.NamedExecGroupBuilder) *MockConfiguredTargetEnvironmentForTesting {
		e := NewMockConfiguredTargetEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true)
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
					SetExecGroupCompatibleWith(protorecord.BuildAll(constraintValues)).Build()).Build()))))
		return e
	}
	expectRuleProperties := func(e *MockConfiguredTargetEnvironmentForTesting, constraints ...*model_analysis_pb.ExecGroupConstraintsBuilder) {
		e.EXPECT().GetConfiguredRuleUsageValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredRuleUsage_KeyBuilder {
				return setTestMessages(
					(&model_analysis_pb.ConfiguredRuleUsage_KeyBuilder{}).SetIdentifier(ruleIdentifier),
					constraints,
					(*model_analysis_pb.ConfiguredRuleUsage_KeyBuilder).SetExecGroupCompatibleWith,
				)
			}),
		).Return(model_core.Message[model_analysis_pb.ConfiguredRuleUsage_ValueView, model_core.CreatedObjectTree]{})
		e.EXPECT().GetConfiguredRuleValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredRule_KeyBuilder {
				return setTestMessages(
					(&model_analysis_pb.ConfiguredRule_KeyBuilder{}).SetIdentifier(ruleIdentifier),
					constraints,
					(*model_analysis_pb.ConfiguredRule_KeyBuilder).SetExecGroupCompatibleWith,
				)
			}),
		).Return(model_core.Message[model_analysis_pb.ConfiguredRule_ValueView, model_core.CreatedObjectTree]{})
	}
	compute := func(e *MockConfiguredTargetEnvironmentForTesting) error {
		_, err := bct.computer.ComputeConfiguredTargetValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.ConfiguredTarget_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.ConfiguredTarget_KeyBuilder{}).
				SetTarget((&model_analysis_pb.TargetIdBuilder{}).SetLabel("@@main+//pkg:foo").Build()))),
			e,
		)
		return err
	}

	newTargetPlatformRecorder := func(e *MockConfiguredTargetEnvironmentForTesting) targetPlatformRecorder {
		return targetPlatformRecorder{
			getVisibleTargetValue:  func(key any) *gomock.Call { return e.EXPECT().GetVisibleTargetValue(key) },
			getTargetProviderValue: func(key any) *gomock.Call { return e.EXPECT().GetTargetProviderValue(key) },
		}
	}
	newNamedExecGroup := func(name string) *model_starlark_pb.NamedExecGroupBuilder {
		return (&model_starlark_pb.NamedExecGroupBuilder{}).
			SetName(name).
			SetExecGroup((&model_starlark_pb.ExecGroupBuilder{}).Build())
	}
	newConstraintValues := func(constraintValues ...string) *model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder {
		return (&model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{}).
			SetConstraintValues(protorecord.BuildRepeatedString(constraintValues...))
	}
	newConstraints := func(setting, value string) *model_analysis_pb.ExecGroupConstraintsBuilder {
		return (&model_analysis_pb.ExecGroupConstraintsBuilder{}).
			SetConstraints(protorecord.BuildRepeatedMessage((&model_analysis_pb.ConstraintBuilder{}).
				SetSetting(setting).
				SetValue(value).
				Build()))
	}

	t.Run("NoConstraints", func(t *testing.T) {
		// Targets without any constraints should be able to
		// share all properties of the rule.
		e := newEnvironment(
			[]*model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{newConstraintValues(), newConstraintValues()},
			[]*model_starlark_pb.NamedExecGroupBuilder{newNamedExecGroup(""), newNamedExecGroup("test")},
		)
		expectRuleProperties(e)
		require.Equal(t, evaluation.ErrMissingDependency, compute(e))
	})

	t.Run("Constraints", func(t *testing.T) {
		// The visibility of constraint values should be checked
		// relative to the package of the target. The constraints
		// should be part of both keys.
		e := newEnvironment(
			[]*model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{
				newConstraintValues("@@platforms//os:linux"),
				newConstraintValues("@@platforms//cpu:x86_64"),
			},
			[]*model_starlark_pb.NamedExecGroupBuilder{newNamedExecGroup(""), newNamedExecGroup("test")},
		)
		expectRuleProperties(
			e,
			newConstraints("@@platforms//os:os", "@@platforms//os:linux"),
			newConstraints("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64"),
		)
		r := newTargetPlatformRecorder(e)
		r.expectConstraintValue("@@main+//pkg", "@@platforms//os:os", "@@platforms//os:linux")
		r.expectConstraintValue("@@main+//pkg", "@@platforms//cpu:cpu", "@@platforms//cpu:x86_64")

		require.Equal(t, evaluation.ErrMissingDependency, compute(e))
	})

	t.Run("RepeatedConstraintValue", func(t *testing.T) {
		// The same constraint value may be provided both
		// directly and through an alias.
		e := newEnvironment(
			[]*model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{
				newConstraintValues("@@main+//:linux", "@@platforms//os:linux"),
			},
			[]*model_starlark_pb.NamedExecGroupBuilder{newNamedExecGroup("")},
		)
		expectRuleProperties(e, newConstraints("@@platforms//os:os", "@@platforms//os:linux"))
		r := newTargetPlatformRecorder(e)
		r.expectConstraintValueAlias("@@main+//pkg", "@@platforms//os:os", "@@platforms//os:linux", "@@main+//:linux")
		r.expectConstraintValue("@@main+//pkg", "@@platforms//os:os", "@@platforms//os:linux")

		require.Equal(t, evaluation.ErrMissingDependency, compute(e))
	})

	t.Run("ConflictingConstraintValues", func(t *testing.T) {
		e := newEnvironment(
			[]*model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{
				newConstraintValues("@@platforms//os:linux", "@@platforms//os:macos"),
			},
			[]*model_starlark_pb.NamedExecGroupBuilder{newNamedExecGroup("")},
		)
		r := newTargetPlatformRecorder(e)
		r.expectConstraintValue("@@main+//pkg", "@@platforms//os:os", "@@platforms//os:linux")
		r.expectConstraintValue("@@main+//pkg", "@@platforms//os:os", "@@platforms//os:macos")

		require.EqualError(t, compute(e), "invalid constraint values for exec group \"\": got multiple constraint values for constraint setting \"@@platforms//os:os\"")
	})

	t.Run("SomeExecGroups", func(t *testing.T) {
		// If constraints are placed on at least one exec group,
		// there should be entries for all of them.
		e := newEnvironment(
			[]*model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{
				newConstraintValues(),
				newConstraintValues("@@platforms//os:linux"),
			},
			[]*model_starlark_pb.NamedExecGroupBuilder{newNamedExecGroup(""), newNamedExecGroup("test")},
		)
		expectRuleProperties(
			e,
			&model_analysis_pb.ExecGroupConstraintsBuilder{},
			newConstraints("@@platforms//os:os", "@@platforms//os:linux"),
		)
		newTargetPlatformRecorder(e).expectConstraintValue("@@main+//pkg", "@@platforms//os:os", "@@platforms//os:linux")
		require.Equal(t, evaluation.ErrMissingDependency, compute(e))
	})

	t.Run("LengthMismatch", func(t *testing.T) {
		e := newEnvironment(
			[]*model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{newConstraintValues()},
			[]*model_starlark_pb.NamedExecGroupBuilder{newNamedExecGroup(""), newNamedExecGroup("test")},
		)
		require.EqualError(t, compute(e), "rule target places constraints on a different number of exec groups than the rule definition has")
	})

	t.Run("MissingConstraintValues", func(t *testing.T) {
		// Properties of the rule should not be requested until
		// the constraints of all exec groups are known.
		e := newEnvironment(
			[]*model_starlark_pb.RuleTarget_ExecGroupConstraintValuesBuilder{
				newConstraintValues("@@platforms//os:linux"),
				newConstraintValues("@@platforms//cpu:x86_64"),
			},
			[]*model_starlark_pb.NamedExecGroupBuilder{newNamedExecGroup(""), newNamedExecGroup("test")},
		)
		e.EXPECT().GetVisibleTargetValue(gomock.Any()).
			Return(model_core.Message[model_analysis_pb.VisibleTarget_ValueView, model_core.CreatedObjectTree]{}).
			Times(2)

		require.Equal(t, evaluation.ErrMissingDependency, compute(e))
	})
}
