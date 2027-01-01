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

func TestConfiguredRuleUsageExecGroupCompatibleWith(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// Attrs using "exec" transitions should be configured for the
	// platform on which the actions of the target run. This means
	// that the constraints of the target should be passed on.
	const ruleIdentifier = "@@rules+//:defs.bzl%my_rule"
	execGroupCompatibleWith := protorecord.BuildRepeatedMessage((&model_analysis_pb.ExecGroupConstraintsBuilder{}).
		SetConstraints(protorecord.BuildRepeatedMessage((&model_analysis_pb.ConstraintBuilder{}).
			SetSetting("@@platforms//os:os").
			SetValue("@@platforms//os:linux").
			Build())).
		Build())
	e := NewMockConfiguredRuleUsageEnvironmentForTesting(ctrl)
	e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true)
	e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true)
	e.EXPECT().GetCompiledBzlFileGlobalValue(
		eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier(ruleIdentifier)),
	).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
		SetGlobal((&model_starlark_pb.ValueBuilder{}).
			SetRule((&model_starlark_pb.RuleBuilder{}).
				SetDefinition((&model_starlark_pb.Rule_DefinitionBuilder{}).
					SetExecGroups(protorecord.BuildRepeatedMessage((&model_starlark_pb.NamedExecGroupBuilder{}).
						SetName("link").
						SetExecGroup((&model_starlark_pb.ExecGroupBuilder{}).Build()).Build())).Build()).Build()).Build()))))
	e.EXPECT().GetConfiguredRuleValue(
		eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredRule_KeyBuilder {
			return (&model_analysis_pb.ConfiguredRule_KeyBuilder{}).
				SetIdentifier(ruleIdentifier).
				SetExecGroupCompatibleWith(execGroupCompatibleWith)
		}),
	).Return(model_core.Message[model_analysis_pb.ConfiguredRule_ValueView, model_core.CreatedObjectTree]{})

	_, err := bct.computer.ComputeConfiguredRuleUsageValue(
		ctx,
		testMessageBuilderView[model_analysis_pb.ConfiguredRuleUsage_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.ConfiguredRuleUsage_KeyBuilder{}).
			SetIdentifier(ruleIdentifier).
			SetExecGroupCompatibleWith(execGroupCompatibleWith))),
		e,
	)
	require.Equal(t, evaluation.ErrMissingDependency, err)
}
