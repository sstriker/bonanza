package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestConfiguredRuleExecGroupCompatibleWith(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const ruleIdentifier = "@@rules+//:defs.bzl%my_rule"
	newConstraint := func(setting, value string) *model_analysis_pb.ConstraintBuilder {
		return (&model_analysis_pb.ConstraintBuilder{}).SetSetting(setting).SetValue(value)
	}
	newEnvironmentWithoutConstraintValues := func() *MockConfiguredRuleEnvironmentForTesting {
		// Rule that has a default exec group and one named
		// "test", both requiring Linux.
		e := NewMockConfiguredRuleEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true)
		execGroup := (&model_starlark_pb.ExecGroupBuilder{}).
			SetExecCompatibleWith(protorecord.BuildRepeatedString("@@platforms//os:linux")).
			Build()
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier(ruleIdentifier)),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
			SetGlobal((&model_starlark_pb.ValueBuilder{}).
				SetRule((&model_starlark_pb.RuleBuilder{}).
					SetDefinition((&model_starlark_pb.Rule_DefinitionBuilder{}).
						SetExecGroups(protorecord.BuildRepeatedMessage(
							(&model_starlark_pb.NamedExecGroupBuilder{}).SetExecGroup(execGroup).Build(),
							(&model_starlark_pb.NamedExecGroupBuilder{}).SetName("test").SetExecGroup(execGroup).Build(),
						)).Build()).Build()).Build()))))
		return e
	}
	newEnvironment := func() *MockConfiguredRuleEnvironmentForTesting {
		e := newEnvironmentWithoutConstraintValues()
		targetPlatformRecorder{
			getVisibleTargetValue:  func(key any) *gomock.Call { return e.EXPECT().GetVisibleTargetValue(key).MinTimes(1) },
			getTargetProviderValue: func(key any) *gomock.Call { return e.EXPECT().GetTargetProviderValue(key).MinTimes(1) },
		}.expectConstraintValue("@@rules+", "@@platforms//os:os", "@@platforms//os:linux")
		return e
	}
	expectResolvedToolchains := func(e *MockConfiguredRuleEnvironmentForTesting, platformLabel string, execCompatibleWith ...*model_analysis_pb.ConstraintBuilder) {
		e.EXPECT().GetResolvedToolchainsValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ResolvedToolchains_KeyBuilder {
				return setTestMessages(&model_analysis_pb.ResolvedToolchains_KeyBuilder{}, execCompatibleWith, (*model_analysis_pb.ResolvedToolchains_KeyBuilder).SetExecCompatibleWith)
			}),
		).Return(testMessageBuilderView[model_analysis_pb.ResolvedToolchains_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.ResolvedToolchains_ValueBuilder{}).
			SetPlatformLabel(platformLabel))))
	}
	newExecGroupConstraints := func(constraints ...*model_analysis_pb.ConstraintBuilder) *model_analysis_pb.ExecGroupConstraintsBuilder {
		return (&model_analysis_pb.ExecGroupConstraintsBuilder{}).
			SetConstraints(protorecord.BuildAll(constraints))
	}
	compute := func(e *MockConfiguredRuleEnvironmentForTesting, execGroupCompatibleWith ...*model_analysis_pb.ExecGroupConstraintsBuilder) (*model_analysis_pb.ConfiguredRule_ValueBuilder, error) {
		value, err := bct.computer.ComputeConfiguredRuleValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.ConfiguredRule_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
				setTestMessages(
					(&model_analysis_pb.ConfiguredRule_KeyBuilder{}).SetIdentifier(ruleIdentifier),
					execGroupCompatibleWith,
					(*model_analysis_pb.ConfiguredRule_KeyBuilder).SetExecGroupCompatibleWith,
				),
			)),
			e,
		)
		return value.Message, err
	}

	requireExecGroupPlatforms := func(t *testing.T, value *model_analysis_pb.ConfiguredRule_ValueBuilder, platformLabels ...string) {
		execGroups := make([]*model_analysis_pb.ConfiguredExecGroupBuilder, 0, len(platformLabels))
		for _, platformLabel := range platformLabels {
			execGroups = append(execGroups, (&model_analysis_pb.ConfiguredExecGroupBuilder{}).SetPlatformLabel(platformLabel))
		}
		requireEqualBuilders(
			t,
			(&model_analysis_pb.ConfiguredRule_ValueBuilder{}).SetExecGroups(protorecord.BuildAll(execGroups)),
			value,
		)
	}

	t.Run("DefaultExecGroup", func(t *testing.T) {
		// Constraints of the target should be added to those of
		// the rule. Constraints on the default exec group should
		// not affect other exec groups, such as "test".
		e := newEnvironment()
		expectResolvedToolchains(
			e,
			"@@platforms//:linux_x86_64",
			newConstraint("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64"),
			newConstraint("@@platforms//os:os", "@@platforms//os:linux"),
			newConstraint("@@pool//:pool", "@@pool//:large"),
		)
		expectResolvedToolchains(
			e,
			"@@platforms//:linux_aarch64",
			newConstraint("@@platforms//os:os", "@@platforms//os:linux"),
		)

		value, err := compute(
			e,
			newExecGroupConstraints(
				newConstraint("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64"),
				newConstraint("@@platforms//os:os", "@@platforms//os:linux"),
				newConstraint("@@pool//:pool", "@@pool//:large"),
			),
			newExecGroupConstraints(),
		)
		require.NoError(t, err)
		requireExecGroupPlatforms(t, value, "@@platforms//:linux_x86_64", "@@platforms//:linux_aarch64")
	})

	t.Run("NamedExecGroup", func(t *testing.T) {
		// Constraints on other exec groups should in turn not
		// affect the default exec group.
		e := newEnvironment()
		expectResolvedToolchains(
			e,
			"@@platforms//:linux_aarch64",
			newConstraint("@@platforms//os:os", "@@platforms//os:linux"),
		)
		expectResolvedToolchains(
			e,
			"@@platforms//:linux_x86_64",
			newConstraint("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64"),
			newConstraint("@@platforms//os:os", "@@platforms//os:linux"),
		)

		value, err := compute(
			e,
			newExecGroupConstraints(),
			newExecGroupConstraints(newConstraint("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64")),
		)
		require.NoError(t, err)
		requireExecGroupPlatforms(t, value, "@@platforms//:linux_aarch64", "@@platforms//:linux_x86_64")
	})

	t.Run("MultipleExecGroups", func(t *testing.T) {
		e := newEnvironment()
		expectResolvedToolchains(
			e,
			"@@platforms//:linux_x86_64",
			newConstraint("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64"),
			newConstraint("@@platforms//os:os", "@@platforms//os:linux"),
		)
		expectResolvedToolchains(
			e,
			"@@platforms//:linux_aarch64",
			newConstraint("@@platforms//cpu:cpu", "@@platforms//cpu:aarch64"),
			newConstraint("@@platforms//os:os", "@@platforms//os:linux"),
		)

		value, err := compute(
			e,
			newExecGroupConstraints(newConstraint("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64")),
			newExecGroupConstraints(newConstraint("@@platforms//cpu:cpu", "@@platforms//cpu:aarch64")),
		)
		require.NoError(t, err)
		requireExecGroupPlatforms(t, value, "@@platforms//:linux_x86_64", "@@platforms//:linux_aarch64")
	})

	t.Run("Conflict", func(t *testing.T) {
		// There can't be any execution platforms that satisfy
		// both the constraints of the rule and the target. An
		// empty value denotes the setting's default value.
		for _, value := range []string{"", "@@platforms//os:windows"} {
			_, err := compute(
				newEnvironment(),
				newExecGroupConstraints(newConstraint("@@platforms//os:os", value)),
				newExecGroupConstraints(),
			)
			require.EqualError(t, err, "target and rule require different values for constraint setting \"@@platforms//os:os\" of exec group \"\"")
		}
	})

	t.Run("LengthMismatch", func(t *testing.T) {
		_, err := compute(
			newEnvironmentWithoutConstraintValues(),
			newExecGroupConstraints(newConstraint("@@platforms//os:os", "@@platforms//os:linux")),
		)
		require.EqualError(t, err, "target places constraints on 1 exec groups, while the rule has 2")
	})
}
