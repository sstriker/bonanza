package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"
)

func TestHasDefaultExecGroup(t *testing.T) {
	newRuleDefinition := func(execGroups ...string) model_starlark_pb.Rule_DefinitionView {
		var namedExecGroups []*model_starlark_pb.NamedExecGroupBuilder
		for _, name := range execGroups {
			namedExecGroups = append(namedExecGroups, (&model_starlark_pb.NamedExecGroupBuilder{}).SetName(name))
		}
		return protoToView[model_starlark_pb.Rule_DefinitionView](
			(&model_starlark_pb.Rule_DefinitionBuilder{}).
				SetExecGroups(protorecord.BuildAll(namedExecGroups)),
		)
	}

	require.False(t, hasDefaultExecGroup(newRuleDefinition()))
	require.False(t, hasDefaultExecGroup(newRuleDefinition("link")))
	require.True(t, hasDefaultExecGroup(newRuleDefinition("", "link")))
}

func TestMergeConstraints(t *testing.T) {
	newConstraint := func(setting, value string) *model_analysis_pb.ConstraintBuilder {
		return (&model_analysis_pb.ConstraintBuilder{}).SetSetting(setting).SetValue(value)
	}
	merge := func(base, additional []*model_analysis_pb.ConstraintBuilder) (map[string]string, []string, error) {
		merged, err := mergeConstraints(
			base,
			protoToView[model_analysis_pb.CompatibleExecutionPlatforms_KeyView](
				(&model_analysis_pb.CompatibleExecutionPlatforms_KeyBuilder{}).
					SetConstraints(protorecord.BuildAll(additional)),
			).GetConstraints(),
		)
		values := map[string]string{}
		var settings []string
		for _, constraint := range merged {
			values[constraint.GetSetting()] = constraint.GetValue()
			settings = append(settings, constraint.GetSetting())
		}
		return values, settings, err
	}
	base := []*model_analysis_pb.ConstraintBuilder{
		newConstraint("@@platforms+//cpu:cpu", "@@platforms+//cpu:x86_64"),
		newConstraint("@@platforms+//os:os", "@@platforms+//os:linux"),
	}

	t.Run("NoAdditional", func(t *testing.T) {
		_, settings, err := merge(base, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"@@platforms+//cpu:cpu", "@@platforms+//os:os"}, settings)
	})

	t.Run("Success", func(t *testing.T) {
		// The result needs to be sorted, as
		// constraintsAreCompatible() depends on it.
		values, settings, err := merge(base, []*model_analysis_pb.ConstraintBuilder{
			newConstraint("@@main+//:compiler", "@@main+//:gcc"),
			newConstraint("@@platforms+//os:os", "@@platforms+//os:linux"),
		})
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:compiler", "@@platforms+//cpu:cpu", "@@platforms+//os:os"}, settings)
		require.Equal(t, map[string]string{
			"@@main+//:compiler":    "@@main+//:gcc",
			"@@platforms+//cpu:cpu": "@@platforms+//cpu:x86_64",
			"@@platforms+//os:os":   "@@platforms+//os:linux",
		}, values)
	})

	t.Run("Conflict", func(t *testing.T) {
		_, _, err := merge(base, []*model_analysis_pb.ConstraintBuilder{
			newConstraint("@@platforms+//os:os", "@@platforms+//os:macos"),
		})
		require.EqualError(t, err, `constraint setting "@@platforms+//os:os" has value "@@platforms+//os:macos", while the rule requires "@@platforms+//os:linux"`)
	})
}
