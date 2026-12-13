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

func TestVisibleTargetWithAliasConstraints(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const (
		aliasLabel  = "@@main+//foo:alias"
		actualLabel = "@@main+//foo:actual"
		finalLabel  = "@@main+//bar:final"
		linux       = "@@platforms+//os:linux"
		windows     = "@@platforms+//os:windows"
		osSetting   = "@@platforms+//os:os"
		x86_64      = "@@platforms+//cpu:x86_64"
		cpuSetting  = "@@platforms+//cpu:cpu"
	)

	newEnvironment := func() (*MockVisibleTargetWithAliasConstraintsEnvironmentForTesting, targetPlatformRecorder) {
		e := NewMockVisibleTargetWithAliasConstraintsEnvironmentForTesting(ctrl)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		return e, targetPlatformRecorder{
			getVisibleTargetValue:  e.EXPECT().GetVisibleTargetValue,
			getTargetProviderValue: e.EXPECT().GetTargetProviderValue,
		}
	}
	// expectVisibleTarget adds an expectation for resolving a
	// label through VisibleTarget, stopping at the first alias that
	// has target_compatible_with set.
	expectVisibleTarget := func(e *MockVisibleTargetWithAliasConstraintsEnvironmentForTesting, toLabel string, permitAliasNoMatch bool, resultLabel string) {
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage("@@main+//foo").
					SetToLabel(toLabel).
					SetPermitAliasNoMatch(permitAliasNoMatch).
					SetStopAtAliasWithTargetCompatibleWith(true)
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
			SetLabel(resultLabel))))
	}
	expectTarget := func(e *MockVisibleTargetWithAliasConstraintsEnvironmentForTesting, targetLabel string, definition *model_starlark_pb.Target_DefinitionBuilder) {
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel(targetLabel)),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition(definition.Build()))))
	}
	// expectAlias adds an expectation for obtaining the definition
	// of an alias that has target_compatible_with set.
	expectAlias := func(e *MockVisibleTargetWithAliasConstraintsEnvironmentForTesting, actual string, targetCompatibleWith ...string) {
		expectTarget(e, aliasLabel, (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetAlias((&model_starlark_pb.AliasBuilder{}).
				SetActual(valueSelectGroup(labelValue(actual)).Build()).
				SetTargetCompatibleWith(protorecord.BuildRepeatedMessage(valueSelectGroup(labelListValue(targetCompatibleWith...)).Build())).Build()))
	}
	// expectActual adds an expectation for resolving the actual
	// target of the alias, by calling into the function
	// recursively.
	expectActual := func(e *MockVisibleTargetWithAliasConstraintsEnvironmentForTesting, actual string, permitAliasNoMatch bool, value model_core.Message[*model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder, model_core.CreatedObjectTree]) {
		e.EXPECT().GetVisibleTargetWithAliasConstraintsValue(
			eqKey((&model_analysis_pb.VisibleTargetWithAliasConstraints_KeyBuilder{}).
				SetFromPackage("@@main+//foo").
				SetToLabel(actual).
				SetPermitAliasNoMatch(permitAliasNoMatch)),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTargetWithAliasConstraints_ValueView](value))
	}
	newValue := func(label string, settingsAndValues ...string) model_core.Message[*model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder, model_core.CreatedObjectTree] {
		value := (&model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}).SetLabel(label)
		if len(settingsAndValues) > 0 {
			constraints := make([]*model_analysis_pb.ConstraintBuilder, 0, len(settingsAndValues)/2)
			for i := 0; i < len(settingsAndValues); i += 2 {
				constraints = append(constraints, (&model_analysis_pb.ConstraintBuilder{}).
					SetSetting(settingsAndValues[i]).
					SetValue(settingsAndValues[i+1]))
			}
			value.SetTargetCompatibleWith(protorecord.BuildAll(constraints))
		}
		return model_core.NewSimpleMessage[model_core.CreatedObjectTree](value)
	}
	compute := func(e *MockVisibleTargetWithAliasConstraintsEnvironmentForTesting, permitAliasNoMatch bool) (*model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder, error) {
		value, err := bct.computer.ComputeVisibleTargetWithAliasConstraintsValue(
			ctx,
			testBuilderView[model_analysis_pb.VisibleTargetWithAliasConstraints_KeyView]((&model_analysis_pb.VisibleTargetWithAliasConstraints_KeyBuilder{}).
				SetFromPackage("@@main+//foo").
				SetToLabel(aliasLabel).
				SetPermitAliasNoMatch(permitAliasNoMatch)),
			e,
		)
		return value.Message, err
	}

	t.Run("NotAnAlias", func(t *testing.T) {
		// If resolution does not stop at an alias, the
		// resulting label should be returned without any
		// constraints.
		e, _ := newEnvironment()
		expectVisibleTarget(e, aliasLabel, false, finalLabel)
		expectTarget(e, finalLabel, (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@main+//foo:defs.bzl%my_rule").Build()))

		value, err := compute(e, false)
		require.NoError(t, err)
		requireEqualBuilders(t, newValue(finalLabel).Message, value)
	})

	t.Run("NoMatch", func(t *testing.T) {
		// If VisibleTarget yields an empty label, so should
		// this function.
		e, _ := newEnvironment()
		expectVisibleTarget(e, aliasLabel, true, "")

		value, err := compute(e, true)
		require.NoError(t, err)
		requireEqualBuilders(t, &model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}, value)
	})

	t.Run("AliasChain", func(t *testing.T) {
		// The constraints of the alias should be merged with
		// those of the aliases through which its actual target
		// is referenced, sorted by setting.
		e, r := newEnvironment()
		expectVisibleTarget(e, aliasLabel, false, aliasLabel)
		expectAlias(e, actualLabel, linux)
		r.expectConstraintValue("@@main+//foo", osSetting, linux)
		expectActual(e, actualLabel, false, newValue(finalLabel, cpuSetting, x86_64))

		value, err := compute(e, false)
		require.NoError(t, err)
		requireEqualBuilders(t, newValue(finalLabel, cpuSetting, x86_64, osSetting, linux).Message, value)
	})

	t.Run("ActualNoMatch", func(t *testing.T) {
		// If the actual target yields an empty label, the
		// constraints of the alias should be discarded.
		e, r := newEnvironment()
		expectVisibleTarget(e, aliasLabel, true, aliasLabel)
		expectAlias(e, actualLabel, linux)
		r.expectConstraintValue("@@main+//foo", osSetting, linux)
		expectActual(e, actualLabel, true, newValue(""))

		value, err := compute(e, true)
		require.NoError(t, err)
		requireEqualBuilders(t, &model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}, value)
	})

	t.Run("Conflicting", func(t *testing.T) {
		// If the aliases in the chain require different values
		// for the same setting, no platform can satisfy them.
		t.Run("Error", func(t *testing.T) {
			e, r := newEnvironment()
			expectVisibleTarget(e, aliasLabel, false, aliasLabel)
			expectAlias(e, actualLabel, linux)
			r.expectConstraintValue("@@main+//foo", osSetting, linux)
			expectActual(e, actualLabel, false, newValue(finalLabel, osSetting, windows))

			_, err := compute(e, false)
			require.EqualError(t, err, "alias \"@@main+//foo:alias\" is incompatible with all platforms, as the target_compatible_with of the aliases through which it is referenced conflict")
		})

		t.Run("PermitAliasNoMatch", func(t *testing.T) {
			e, r := newEnvironment()
			expectVisibleTarget(e, aliasLabel, true, aliasLabel)
			expectAlias(e, actualLabel, linux)
			r.expectConstraintValue("@@main+//foo", osSetting, linux)
			expectActual(e, actualLabel, true, newValue(finalLabel, osSetting, windows))

			value, err := compute(e, true)
			require.NoError(t, err)
			requireEqualBuilders(t, &model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}, value)
		})
	})

	t.Run("AliasCycle", func(t *testing.T) {
		// An alias that has target_compatible_with set and
		// refers to itself should not cause the function to
		// loop. Its actual target should be resolved by
		// requesting the same key from the evaluation
		// framework, which is responsible for detecting the
		// cycle.
		e, r := newEnvironment()
		expectVisibleTarget(e, aliasLabel, false, aliasLabel)
		expectAlias(e, aliasLabel, linux)
		r.expectConstraintValue("@@main+//foo", osSetting, linux)
		expectActual(e, aliasLabel, false, model_core.Message[*model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder, model_core.CreatedObjectTree]{})

		_, err := compute(e, false)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}
