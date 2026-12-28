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

func TestConfiguredRuleExecCompatibleWith(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const ruleIdentifier = "@@rules+//:defs.bzl%my_rule"
	newConstraint := func(setting, value string) *model_analysis_pb.ConstraintBuilder {
		return (&model_analysis_pb.ConstraintBuilder{}).SetSetting(setting).SetValue(value)
	}
	newEnvironment := func() *MockConfiguredRuleEnvironmentForTesting {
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
	compute := func(e *MockConfiguredRuleEnvironmentForTesting, execCompatibleWith ...*model_analysis_pb.ConstraintBuilder) (*model_analysis_pb.ConfiguredRule_ValueBuilder, error) {
		value, err := bct.computer.ComputeConfiguredRuleValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.ConfiguredRule_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
				setTestMessages(
					(&model_analysis_pb.ConfiguredRule_KeyBuilder{}).SetIdentifier(ruleIdentifier),
					execCompatibleWith,
					(*model_analysis_pb.ConfiguredRule_KeyBuilder).SetExecCompatibleWith,
				),
			)),
			e,
		)
		return value.Message, err
	}

	t.Run("Success", func(t *testing.T) {
		// Constraints of the target should be added to those of
		// the rule, but only for the default exec group.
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
			newConstraint("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64"),
			newConstraint("@@platforms//os:os", "@@platforms//os:linux"),
			newConstraint("@@pool//:pool", "@@pool//:large"),
		)
		require.NoError(t, err)
		requireEqualBuilders(
			t,
			(&model_analysis_pb.ConfiguredRule_ValueBuilder{}).
				SetExecGroups(protorecord.BuildRepeatedMessage(
					(&model_analysis_pb.ConfiguredExecGroupBuilder{}).SetPlatformLabel("@@platforms//:linux_x86_64").Build(),
					(&model_analysis_pb.ConfiguredExecGroupBuilder{}).SetPlatformLabel("@@platforms//:linux_aarch64").Build(),
				)),
			value,
		)
	})

	t.Run("Conflict", func(t *testing.T) {
		// There can't be any execution platforms that satisfy
		// both the constraints of the rule and the target.
		_, err := compute(
			newEnvironment(),
			newConstraint("@@platforms//os:os", "@@platforms//os:windows"),
		)
		require.EqualError(t, err, "target and rule require different values for constraint setting \"@@platforms//os:os\"")
	})
}
