package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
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

func TestRuleTargetAnalysisConfigureLabelAttrsPrivateAttrSet(t *testing.T) {
	// ConfiguredRule resolves the labels in the default values of
	// private attrs. These should be ignored if the rule's
	// initializer set the attr to another value.
	newListValue := func(elements ...protorecord.Built[model_starlark_pb.ValueListView]) *model_starlark_pb.ValueBuilder {
		return (&model_starlark_pb.ValueBuilder{}).
			SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).
				SetElements(protorecord.BuildRepeatedMessage(elements...)).Build())
	}
	defaultValue := newListValue((&model_starlark_pb.ValueListBuilder{}).
		SetLeaf((&model_starlark_pb.ValueBuilder{}).
			SetLabel("@@rules_cc+//:default").Build()).Build())
	thread := eval.NewThread(t.Context(), nil)
	starlarkValueEncoders := &StarlarkValueEncoders[object.LocalReference, model_core.CreatedObjectTree]{}
	a := &ruleTargetAnalysis[object.LocalReference, model_core.CreatedObjectTree]{
		context:               t.Context(),
		thread:                thread,
		starlarkValueEncoders: starlarkValueEncoders,
		targetLabel:           util.Must(label.NewCanonicalLabel("@@main+//:target")),
		ruleIdentifier:        util.Must(label.NewCanonicalStarlarkIdentifier("@@rules_cc+//:defs.bzl%my_rule")),
		ruleDefinition: testMessageBuilderView[model_starlark_pb.Rule_DefinitionView](model_core.NewSimpleMessage[object.LocalReference]((&model_starlark_pb.Rule_DefinitionBuilder{}).
			SetAttrs(protorecord.BuildRepeatedMessage((&model_starlark_pb.NamedAttrBuilder{}).
				SetName("_private").
				SetAttr((&model_starlark_pb.AttrBuilder{}).
					SetLabelList((&model_starlark_pb.Attr_LabelListTypeBuilder{}).
						SetListOptions((&model_starlark_pb.Attr_CompositeOptionsBuilder{}).
							SetAllowEmpty(true).Build()).
						SetListValueOptions((&model_starlark_pb.Attr_LabelOptionsBuilder{}).
							SetCfg((&model_starlark_pb.TransitionBuilder{}).
								SetTarget((&wellknown.EmptyBuilder{}).Build()).Build()).Build()).Build()).
					SetDefault(defaultValue.Build()).Build()).Build())))),
		ruleTarget: testMessageBuilderView[model_starlark_pb.RuleTargetView](model_core.NewSimpleMessage[object.LocalReference]((&model_starlark_pb.RuleTargetBuilder{}).
			SetAttrValues(protorecord.BuildRepeatedMessage((&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
				SetValueParts(protorecord.BuildRepeatedMessage(newValueSelectGroup(newListValue()).Build())).Build())))),
		attrValues:               map[string]any{},
		edgeTransitionAttrValues: map[string]any{},
		files:                    newLabelAttrFiles[object.LocalReference, model_core.CreatedObjectTree](t.Context(), thread, &starlarkValueEncoders.Readers),
		splitAttrValues:          map[string]any{},
	}
	ruleLabelAttrs := testMessageBuilderView[model_analysis_pb.ConfiguredRule_ValueView](model_core.NewSimpleMessage[object.LocalReference]((&model_analysis_pb.ConfiguredRule_ValueBuilder{}).
		SetLabelAttrs(protorecord.BuildRepeatedMessage((&model_analysis_pb.IndexedConfiguredLabelAttrBuilder{}).
			SetConfigured((&model_analysis_pb.ConfiguredLabelAttrBuilder{}).
				SetEntries(protorecord.BuildRepeatedMessage((&model_analysis_pb.ConfiguredLabelAttr_EntryBuilder{}).
					SetResolvedLabels(protorecord.BuildRepeatedString("@@rules_cc+//:default")).Build())).
				SetDefaultValueLabelsResolved(true).Build()).Build()))))

	require.NoError(t, a.configureLabelAttrs(
		model_core.Nested(ruleLabelAttrs, ruleLabelAttrs.Message.GetLabelAttrs()),
		model_core.NewSimpleMessage[object.LocalReference](protorecord.RepeatedMessage[model_analysis_pb.IndexedConfiguredLabelAttrView]{}),
		/* execGroupPlatformLabels = */ nil,
	))
	require.False(t, a.missingDependencies)
	value, ok := a.attrValues["_private"].(eval.List)
	require.True(t, ok)
	length, err := value.Len(thread)
	require.NoError(t, err)
	require.Zero(t, length)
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
			[]string{"--foo", "bar"},
			model_core.NewReferencePatcher[model_core.CreatedObjectTree](),
		)
		require.NoError(t, err)
		testView := protorecord.ToView(encodedTest)
		require.False(t, testView.GetExecutable().IsSet())
		require.Equal(t, model_starlark_pb.TestSize_LARGE, testView.GetSize())
		require.Equal(t, model_starlark_pb.TestTimeout_ETERNAL, testView.GetTimeout())
		require.Equal(t, []byte("platform for test"), testView.GetPlatformPkixPublicKey())

		// Environment variables should be sorted by name.
		var environment []string
		for variable := range testView.GetEnvironment().Values() {
			environment = append(environment, variable.GetName()+"="+variable.GetValue().GetPrefix())
		}
		require.Equal(t, []string{"A=1", "B=2"}, environment)

		require.Equal(t, []string{"--foo", "bar"}, testView.GetArgs().ToSlice())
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
			/* args = */ nil,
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
			/* args = */ nil,
			model_core.NewReferencePatcher[model_core.CreatedObjectTree](),
		)
		require.EqualError(t, err, "test rule does not have a \"test\" execution group")
	})
}

// selectValueEnvironment is an environment that is only capable of
// evaluating select() expressions, always yielding the same value.
type selectValueEnvironment struct {
	ConfiguredTargetEnvironment[object.LocalReference, model_core.CreatedObjectTree]

	value model_core.Message[model_analysis_pb.Select_ValueView, object.LocalReference]
}

func (e *selectValueEnvironment) GetSelectValue(model_core.PatchedMessage[*model_analysis_pb.Select_KeyBuilder, model_core.CreatedObjectTree]) model_core.Message[model_analysis_pb.Select_ValueView, object.LocalReference] {
	return e.value
}

func TestRuleTargetAnalysisTestArgs(t *testing.T) {
	stringListValue := func(values ...string) protorecord.Built[model_starlark_pb.ValueView] {
		elements := make([]protorecord.Built[model_starlark_pb.ValueListView], 0, len(values))
		for _, value := range values {
			elements = append(elements, (&model_starlark_pb.ValueListBuilder{}).
				SetLeaf(newStringValue(value).Build()).Build())
		}
		return (&model_starlark_pb.ValueBuilder{}).
			SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).
				SetElements(protorecord.BuildRepeatedMessage(elements...)).Build()).Build()
	}
	newAnalysis := func(ruleTarget *model_starlark_pb.RuleTargetBuilder, selectValue model_core.Message[model_analysis_pb.Select_ValueView, object.LocalReference]) *ruleTargetAnalysis[object.LocalReference, model_core.CreatedObjectTree] {
		return &ruleTargetAnalysis[object.LocalReference, model_core.CreatedObjectTree]{
			environment:           &selectValueEnvironment{value: selectValue},
			thread:                eval.NewThread(t.Context(), nil),
			starlarkValueEncoders: &StarlarkValueEncoders[object.LocalReference, model_core.CreatedObjectTree]{},
			targetLabel:           util.Must(label.NewCanonicalLabel("@@main+//foo:test")),
			ruleTarget:            testMessageBuilderView[model_starlark_pb.RuleTargetView](model_core.NewSimpleMessage[object.LocalReference](ruleTarget)),
		}
	}
	noWrappers := testMessageBuilderView[model_analysis_pb.RuleImplementationWrappers_ValueView](model_core.NewSimpleMessage[object.LocalReference](
		&model_analysis_pb.RuleImplementationWrappers_ValueBuilder{},
	))

	t.Run("NotATest", func(t *testing.T) {
		a := newAnalysis(&model_starlark_pb.RuleTargetBuilder{}, model_core.Message[model_analysis_pb.Select_ValueView, object.LocalReference]{})
		unexpandedArgs, err := a.getUnexpandedTestArgs()
		require.NoError(t, err)
		require.Nil(t, unexpandedArgs)
		args, err := a.expandTestArgs(nil, noWrappers, unexpandedArgs)
		require.NoError(t, err)
		require.Empty(t, args)
	})

	// args = ["a b"] + select({"//foo:bar": ["$(BAZ)"]}).
	testWithSelect := (&model_starlark_pb.RuleTargetBuilder{}).
		SetTest((&model_starlark_pb.RuleTarget_TestBuilder{}).
			SetArgs(protorecord.BuildRepeatedMessage(
				(&model_starlark_pb.Select_GroupBuilder{}).
					SetNoMatchValue(stringListValue("a b")).
					Build(),
				(&model_starlark_pb.Select_GroupBuilder{}).
					SetConditions(protorecord.BuildRepeatedMessage(
						(&model_starlark_pb.Select_ConditionBuilder{}).
							SetConditionIdentifier("@@main+//foo:bar").
							SetValue(stringListValue("$(BAZ)")).
							Build(),
					)).
					Build(),
			)).
			Build())

	t.Run("MissingSelect", func(t *testing.T) {
		a := newAnalysis(testWithSelect, model_core.Message[model_analysis_pb.Select_ValueView, object.LocalReference]{})
		_, err := a.getUnexpandedTestArgs()
		require.NoError(t, err)
		require.True(t, a.missingDependencies)
	})

	selectFirst := testMessageBuilderView[model_analysis_pb.Select_ValueView](model_core.NewSimpleMessage[object.LocalReference](
		(&model_analysis_pb.Select_ValueBuilder{}).
			SetConditionIndices(protorecord.BuildRepeatedInt[uint32](0)),
	))

	t.Run("WithoutExpander", func(t *testing.T) {
		// Without a test args expander, the value of the
		// attribute should be used as is.
		a := newAnalysis(testWithSelect, selectFirst)
		unexpandedArgs, err := a.getUnexpandedTestArgs()
		require.NoError(t, err)
		require.False(t, a.missingDependencies)
		args, err := a.expandTestArgs(nil, noWrappers, unexpandedArgs)
		require.NoError(t, err)
		require.Equal(t, []string{"a b", "$(BAZ)"}, args)
	})

	t.Run("WithExpander", func(t *testing.T) {
		// If a test args expander is configured, it should be
		// invoked. Missing dependencies should be propagated.
		a := newAnalysis(testWithSelect, selectFirst)
		var filenames []string
		a.thread.SetLocal(model_starlark.ValueDecodingOptionsKey, a.starlarkValueEncoders.newValueDecodingOptions(nil))
		a.thread.SetLocal(model_starlark.CompiledProgramResolverKey, model_starlark.CompiledProgramResolver[object.LocalReference](func(filename label.CanonicalLabel) (model_core.Message[model_starlark_pb.CompiledProgramView, object.LocalReference], error) {
			filenames = append(filenames, filename.String())
			return model_core.Message[model_starlark_pb.CompiledProgramView, object.LocalReference]{}, evaluation.ErrMissingDependency
		}))
		unexpandedArgs, err := a.getUnexpandedTestArgs()
		require.NoError(t, err)
		_, err = a.expandTestArgs(
			nil,
			testMessageBuilderView[model_analysis_pb.RuleImplementationWrappers_ValueView](model_core.NewSimpleMessage[object.LocalReference](
				(&model_analysis_pb.RuleImplementationWrappers_ValueBuilder{}).
					SetTestArgsExpander((&model_starlark_pb.FunctionBuilder{}).
						SetFilename("@@rules+//:wrappers.bzl").
						SetNamePath(protorecord.BuildRepeatedMessage((&model_starlark_pb.Function_NameBuilder{}).
							SetName("test_args_expander").Build())).
						Build()),
			)),
			unexpandedArgs,
		)
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
		require.Equal(t, []string{"@@rules+//:wrappers.bzl"}, filenames)
	})
}
