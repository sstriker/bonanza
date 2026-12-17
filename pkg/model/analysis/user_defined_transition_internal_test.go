package analysis

import (
	"testing"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// unusedLabelResolver is a label resolver for tests that only use
// labels without an apparent repo, which can be resolved without
// calling into the label resolver.
type unusedLabelResolver struct{}

func (unusedLabelResolver) GetCanonicalRepo(fromCanonicalRepo label.CanonicalRepo, toApparentRepo label.ApparentRepo) (*label.CanonicalRepo, error) {
	panic("unexpected call")
}

func (unusedLabelResolver) GetRootModule() (label.Module, error) {
	panic("unexpected call")
}

func TestMatchTransitionOutputs(t *testing.T) {
	transitionPackage := util.Must(label.NewCanonicalPackage("@@rules+//pkg"))
	cpu := util.Must(label.NewResolvedLabel("@@bazel_tools+//command_line_option:cpu"))
	flag := util.Must(label.NewResolvedLabel("@@rules+//pkg:flag"))
	declaredOutputs := []declaredTransitionOutput{
		{name: "//command_line_option:cpu", label: cpu},
		{name: "//pkg:flag", label: flag},
	}
	// match resolves the keys of a dict returned by an
	// implementation function, and matches them against the
	// declared outputs.
	match := func(outputs map[string]eval.Value) ([]model_starlark.TransitionOutput, error) {
		resolvedOutputs, err := model_starlark.ResolveTransitionOutputs(unusedLabelResolver{}, transitionPackage, outputs)
		if err != nil {
			return nil, err
		}
		return resolvedOutputs, matchTransitionOutputs(declaredOutputs, resolvedOutputs)
	}

	t.Run("Success", func(t *testing.T) {
		outputs, err := match(map[string]eval.Value{
			"//command_line_option:cpu": eval.String("k8"),
			"//pkg:flag":                eval.True,
		})
		require.NoError(t, err)
		require.Equal(t, []model_starlark.TransitionOutput{
			{BuildSettingLabel: cpu, Value: eval.String("k8")},
			{BuildSettingLabel: flag, Value: eval.True},
		}, outputs)
	})

	t.Run("RelativeKey", func(t *testing.T) {
		// Like in Bazel, keys are matched against the declared
		// outputs by the build setting they refer to, so a
		// relative label may be used for an output that is
		// declared with an absolute one.
		outputs, err := match(map[string]eval.Value{
			"//command_line_option:cpu": eval.String("k8"),
			":flag":                     eval.True,
		})
		require.NoError(t, err)
		require.Equal(t, []model_starlark.TransitionOutput{
			{BuildSettingLabel: cpu, Value: eval.String("k8")},
			{BuildSettingLabel: flag, Value: eval.True},
		}, outputs)
	})

	t.Run("MissingOutput", func(t *testing.T) {
		_, err := match(map[string]eval.Value{
			"//command_line_option:cpu": eval.String("k8"),
		})
		require.EqualError(t, err, "no value for output \"//pkg:flag\" has been provided")

		_, err = match(map[string]eval.Value{
			"//pkg:flag": eval.True,
		})
		require.EqualError(t, err, "no value for output \"//command_line_option:cpu\" has been provided")
	})

	t.Run("UndeclaredOutput", func(t *testing.T) {
		_, err := match(map[string]eval.Value{
			"//command_line_option:cpu": eval.String("k8"),
			"//pkg:flag":                eval.True,
			"//pkg:other":               eval.True,
		})
		require.EqualError(t, err, "build setting \"@@rules+//pkg:other\" is not declared as an output of the transition")
	})

	t.Run("DuplicateKey", func(t *testing.T) {
		// Keys that are spelled differently, but refer to the
		// same build setting, are rejected.
		_, err := match(map[string]eval.Value{
			"//command_line_option:cpu": eval.String("k8"),
			"//pkg:flag":                eval.True,
			":flag":                     eval.False,
		})
		require.EqualError(t, err, "keys \"//pkg:flag\" and \":flag\" both refer to build setting \"@@rules+//pkg:flag\"")
	})
}

func TestGetExecTransitionBuildSettingValues(t *testing.T) {
	configuration := transitionOutputConfiguration[object.LocalReference]{
		key: "0",
		buildSettingValuesToApply: []buildSettingValueToApply[object.LocalReference]{
			{label: "@@rules+//pkg:flag", canonicalizedValue: eval.True},
		},
	}

	t.Run("Success", func(t *testing.T) {
		values, err := getExecTransitionBuildSettingValues([]transitionOutputConfiguration[object.LocalReference]{configuration})
		require.NoError(t, err)
		require.Equal(t, configuration.buildSettingValuesToApply, values)
	})

	t.Run("NoConfigurations", func(t *testing.T) {
		_, err := getExecTransitionBuildSettingValues[object.LocalReference](nil)
		require.EqualError(t, err, "exec transition yielded 0 configurations, while exactly 1 was expected")
	})

	t.Run("MultipleConfigurations", func(t *testing.T) {
		_, err := getExecTransitionBuildSettingValues([]transitionOutputConfiguration[object.LocalReference]{configuration, configuration})
		require.EqualError(t, err, "exec transition yielded 2 configurations, while exactly 1 was expected")
	})
}

func TestCanonicalizeTransitionOutputs(t *testing.T) {
	thread := eval.NewThread(t.Context(), eval.Universe())
	transitionPackage := util.Must(label.NewCanonicalPackage("@@rules+//pkg"))
	boolCanonicalizer := model_starlark.NewBoolBuildSettingType[object.LocalReference, model_core.CreatedObjectTree]().GetCanonicalizer(transitionPackage)
	defaultValue := model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.ValueView{})

	a := util.Must(label.NewResolvedLabel("@@rules+//pkg:a"))
	b := util.Must(label.NewResolvedLabel("@@rules+//pkg:b"))
	alias := util.Must(label.NewResolvedLabel("@@rules+//pkg:alias"))
	expectedOutputs := map[label.ResolvedLabel]expectedTransitionOutput[object.LocalReference]{
		a:     {label: "@@rules+//pkg:z", canonicalizer: boolCanonicalizer, defaultValue: defaultValue},
		b:     {label: "@@rules+//pkg:b", canonicalizer: boolCanonicalizer, defaultValue: defaultValue},
		alias: {label: "@@rules+//pkg:b", canonicalizer: boolCanonicalizer, defaultValue: defaultValue},
	}

	t.Run("SortedByBuildSetting", func(t *testing.T) {
		// Values are sorted by the label of the build setting
		// that the output refers to, which may differ from the
		// output's own label if it is an alias.
		values, err := canonicalizeTransitionOutputs(thread, []model_starlark.TransitionOutput{
			{BuildSettingLabel: a, Value: eval.True},
			{BuildSettingLabel: b, Value: eval.False},
		}, expectedOutputs)
		require.NoError(t, err)
		require.Len(t, values, 2)
		require.Equal(t, "@@rules+//pkg:b", values[0].label)
		require.Equal(t, eval.False, values[0].canonicalizedValue)
		require.Equal(t, "@@rules+//pkg:z", values[1].label)
		require.Equal(t, eval.True, values[1].canonicalizedValue)
	})

	t.Run("AliasesToSameBuildSetting", func(t *testing.T) {
		_, err := canonicalizeTransitionOutputs(thread, []model_starlark.TransitionOutput{
			{BuildSettingLabel: alias, Value: eval.True},
			{BuildSettingLabel: b, Value: eval.False},
		}, expectedOutputs)
		require.EqualError(t, err, "multiple outputs refer to build setting \"@@rules+//pkg:b\"")
	})

	t.Run("WrongType", func(t *testing.T) {
		_, err := canonicalizeTransitionOutputs(thread, []model_starlark.TransitionOutput{
			{BuildSettingLabel: b, Value: eval.String("True")},
		}, expectedOutputs)
		require.ErrorContains(t, err, "failed to canonicalize output \"@@rules+//pkg:b\"")
	})
}
