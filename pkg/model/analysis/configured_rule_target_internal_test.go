package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestCheckProvides(t *testing.T) {
	const (
		ccInfo   = "@@rules_cc+//cc:defs.bzl%CcInfo"
		javaInfo = "@@rules_java+//java:defs.bzl%JavaInfo"
		pyInfo   = "@@rules_python+//python:defs.bzl%PyInfo"
	)
	providersSeen := map[string]struct{}{
		ccInfo:   {},
		javaInfo: {},
	}

	t.Run("NoneAdvertised", func(t *testing.T) {
		require.NoError(t, checkProvides(providersSeen, nil))
	})

	t.Run("AllReturned", func(t *testing.T) {
		// Returning providers that are not advertised is
		// permitted.
		require.NoError(t, checkProvides(providersSeen, []string{ccInfo}))
		require.NoError(t, checkProvides(providersSeen, []string{ccInfo, javaInfo}))
	})

	t.Run("Missing", func(t *testing.T) {
		require.EqualError(
			t,
			checkProvides(providersSeen, []string{ccInfo, pyInfo}),
			"implementation function did not return providers @@rules_python+//python:defs.bzl%PyInfo, even though they are listed in provides",
		)
	})
}

func TestRuleTargetAnalysisCheckAttrsNonEmpty(t *testing.T) {
	stringListAttr := func(name string, allowEmpty bool) *model_starlark_pb.NamedAttrBuilder {
		return (&model_starlark_pb.NamedAttrBuilder{}).
			SetName(name).
			SetAttr((&model_starlark_pb.AttrBuilder{}).
				SetStringList((&model_starlark_pb.Attr_StringListTypeBuilder{}).
					SetListOptions((&model_starlark_pb.Attr_CompositeOptionsBuilder{}).
						SetAllowEmpty(allowEmpty).Build()).Build()).Build())
	}
	newAnalysis := func(attrValues map[string]any) *ruleTargetAnalysis[object.LocalReference, model_core.CreatedObjectTree] {
		return &ruleTargetAnalysis[object.LocalReference, model_core.CreatedObjectTree]{
			thread: eval.NewThread(t.Context(), nil),
			ruleDefinition: testMessageBuilderView[model_starlark_pb.Rule_DefinitionView](model_core.NewSimpleMessage[object.LocalReference]((&model_starlark_pb.Rule_DefinitionBuilder{}).
				SetAttrs(protorecord.BuildRepeatedMessage(stringListAttr("allowed", true).Build(), stringListAttr("disallowed", false).Build(), (&model_starlark_pb.NamedAttrBuilder{}).
					SetName("string_dict").
					SetAttr((&model_starlark_pb.AttrBuilder{}).
						SetStringDict((&model_starlark_pb.Attr_StringDictTypeBuilder{}).Build()).Build()).Build(), (&model_starlark_pb.NamedAttrBuilder{}).
					SetName("string").
					SetAttr((&model_starlark_pb.AttrBuilder{}).
						SetString_((&model_starlark_pb.Attr_StringTypeBuilder{}).Build()).Build()).Build())))),
			attrValues: attrValues,
		}
	}
	nonEmptyList := eval.NewList([]eval.Value{eval.String("x")})
	nonEmptyDict := eval.NewDict()
	require.NoError(t, nonEmptyDict.SetKey(eval.NewThread(t.Context(), nil), eval.String("k"), eval.String("v")))

	t.Run("NonEmpty", func(t *testing.T) {
		// Attrs that allow empty values may be empty, and
		// non-composite attrs are not checked.
		require.NoError(t, newAnalysis(map[string]any{
			"allowed":     eval.NewList(nil),
			"disallowed":  nonEmptyList,
			"string_dict": nonEmptyDict,
			"string":      eval.String(""),
		}).checkAttrsNonEmpty())
	})

	t.Run("EmptyList", func(t *testing.T) {
		require.EqualError(t, newAnalysis(map[string]any{
			"allowed":     eval.NewList(nil),
			"disallowed":  eval.NewList(nil),
			"string_dict": nonEmptyDict,
			"string":      eval.String(""),
		}).checkAttrsNonEmpty(), "attr \"disallowed\" must be non empty")
	})

	t.Run("EmptyDict", func(t *testing.T) {
		require.EqualError(t, newAnalysis(map[string]any{
			"allowed":     eval.NewList(nil),
			"disallowed":  nonEmptyList,
			"string_dict": eval.NewDict(),
			"string":      eval.String(""),
		}).checkAttrsNonEmpty(), "attr \"string_dict\" must be non empty")
	})

	t.Run("NotComputed", func(t *testing.T) {
		// Values of attrs that have not been computed due to
		// missing dependencies should be ignored.
		require.NoError(t, newAnalysis(map[string]any{}).checkAttrsNonEmpty())
	})
}

func TestTargetContextEncodeTest(t *testing.T) {
	thread := eval.NewThread(t.Context(), nil)
	newTargetContext := func(execGroupNames ...string) *targetContext[object.LocalReference, model_core.CreatedObjectTree] {
		namedExecGroups := make([]protorecord.Built[model_starlark_pb.NamedExecGroupView], 0, len(execGroupNames))
		execGroups := make([]targetContextExecGroupState, 0, len(execGroupNames))
		for _, name := range execGroupNames {
			namedExecGroups = append(namedExecGroups, (&model_starlark_pb.NamedExecGroupBuilder{}).SetName(name).Build())
			execGroups = append(execGroups, targetContextExecGroupState{
				platformPkixPublicKey: []byte("platform for " + name),
			})
		}
		ruleDefinition := testMessageBuilderView[model_starlark_pb.Rule_DefinitionView](model_core.NewSimpleMessage[object.LocalReference](
			(&model_starlark_pb.Rule_DefinitionBuilder{}).SetExecGroups(protorecord.BuildRepeatedMessage(namedExecGroups...)),
		))
		return &targetContext[object.LocalReference, model_core.CreatedObjectTree]{
			namedExecGroups: model_core.Nested(ruleDefinition, ruleDefinition.Message.GetExecGroups()),
			execGroups:      execGroups,
		}
	}
	newProviderInstance := func(identifier label.CanonicalStarlarkIdentifier, entries map[string]any) *model_starlark.Struct[object.LocalReference, model_core.CreatedObjectTree] {
		return model_starlark.NewStructFromDict(
			model_starlark.NewProviderInstanceProperties[object.LocalReference, model_core.CreatedObjectTree](&identifier, false, nil, ""),
			entries,
		)
	}
	// DefaultInfo of a test rule that does not provide an
	// executable.
	defaultInfoWithoutExecutable := newProviderInstance(defaultInfoProviderIdentifier, map[string]any{
		"files_to_run": model_starlark.NewStructFromDict[object.LocalReference, model_core.CreatedObjectTree](nil, map[string]any{
			"executable": eval.None,
		}),
	})
	newRunEnvironmentInfo := func(environment map[eval.Value]eval.Value) *model_starlark.Struct[object.LocalReference, model_core.CreatedObjectTree] {
		dict := eval.NewDict()
		for name, value := range environment {
			require.NoError(t, dict.SetKey(thread, name, value))
		}
		return newProviderInstance(runEnvironmentInfoProviderIdentifier, map[string]any{
			"environment": dict,
		})
	}
	test := protorecord.ToView((&model_starlark_pb.RuleTarget_TestBuilder{}).
		SetSize(model_starlark_pb.TestSize_LARGE).
		SetTimeout(model_starlark_pb.TestTimeout_ETERNAL).
		Build())

	t.Run("WithoutExecutable", func(t *testing.T) {
		// Test rules that don't provide an executable can still
		// be built, meaning that encoding should succeed. The
		// execution platform of the "test" exec group should be
		// used, as opposed to the one of the default exec group.
		encodedTest, err := newTargetContext("", "test").encodeTest(
			thread,
			[]*model_starlark.Struct[object.LocalReference, model_core.CreatedObjectTree]{
				defaultInfoWithoutExecutable,
				newRunEnvironmentInfo(map[eval.Value]eval.Value{
					eval.String("B"): eval.String("2"),
					eval.String("A"): eval.String("1"),
				}),
			},
			test,
			model_core.NewReferencePatcher[model_core.CreatedObjectTree](),
		)
		require.NoError(t, err)
		testView := protorecord.ToView(encodedTest)
		require.False(t, testView.GetFilesToRun().IsSet())
		require.Equal(t, model_starlark_pb.TestSize_LARGE, testView.GetSize())
		require.Equal(t, model_starlark_pb.TestTimeout_ETERNAL, testView.GetTimeout())
		require.Equal(t, []byte("platform for test"), testView.GetPlatformPkixPublicKey())

		// Environment variables should be sorted by name.
		var environment []string
		for variable := range testView.GetEnvironment().Values() {
			environment = append(environment, variable.GetName()+"="+variable.GetValue().GetPrefix())
		}
		require.Equal(t, []string{"A=1", "B=2"}, environment)
	})

	t.Run("NonStringEnvironment", func(t *testing.T) {
		_, err := newTargetContext("test").encodeTest(
			thread,
			[]*model_starlark.Struct[object.LocalReference, model_core.CreatedObjectTree]{
				newRunEnvironmentInfo(map[eval.Value]eval.Value{
					eval.String("A"): eval.MakeInt(1),
				}),
			},
			test,
			model_core.NewReferencePatcher[model_core.CreatedObjectTree](),
		)
		require.EqualError(t, err, "environment of RunEnvironmentInfo must map strings to strings")
	})

	t.Run("NoTestExecGroup", func(t *testing.T) {
		_, err := newTargetContext("").encodeTest(
			thread,
			[]*model_starlark.Struct[object.LocalReference, model_core.CreatedObjectTree]{
				defaultInfoWithoutExecutable,
			},
			test,
			model_core.NewReferencePatcher[model_core.CreatedObjectTree](),
		)
		require.EqualError(t, err, "test rule does not have a \"test\" execution group")
	})
}
