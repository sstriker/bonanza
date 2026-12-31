package analysis

import (
	"context"
	"fmt"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/compile"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/resolve"
	"bonanza.build/pkg/starlark/syntax"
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

func TestGetExecutionTimeout(t *testing.T) {
	for name, executionRequirements := range map[string]map[string]string{
		"NoExecutionRequirements": nil,
		"NoTimeout":               {"no-cache": "1"},
	} {
		t.Run(name, func(t *testing.T) {
			timeout, err := getExecutionTimeout(executionRequirements)
			require.NoError(t, err)
			require.Equal(t, int64(3600), timeout.GetSeconds())
		})
	}

	t.Run("Explicit", func(t *testing.T) {
		// Integer.parseInt() permits a leading plus sign.
		for _, value := range []string{"7200", "+7200"} {
			timeout, err := getExecutionTimeout(map[string]string{"timeout": value})
			require.NoError(t, err)
			require.Equal(t, int64(7200), timeout.GetSeconds())
		}
	})

	t.Run("Malformed", func(t *testing.T) {
		for _, value := range []string{"", "300s", "1.5", " 1", "1_000", "2147483648"} {
			_, err := getExecutionTimeout(map[string]string{"timeout": value})
			require.ErrorContains(t, err, fmt.Sprintf("invalid execution requirement \"timeout\": strconv.ParseInt: parsing %#v: ", value))
		}
	})

	t.Run("NotPositive", func(t *testing.T) {
		for _, value := range []string{"0", "-1"} {
			_, err := getExecutionTimeout(map[string]string{"timeout": value})
			require.EqualError(t, err, fmt.Sprintf("invalid execution requirement \"timeout\": %#v is not positive", value))
		}
	})
}

// actionRunTestEnvironment is an environment in which ctx.actions.run()
// can be called. It merely allows objects to be created.
type actionRunTestEnvironment struct {
	ConfiguredTargetEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
}

func (actionRunTestEnvironment) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
	return model_core.CreatedObjectTree(createdObject), nil
}

func TestTargetContextActionsRunExecutionTimeout(t *testing.T) {
	c := &baseComputer[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
		parsedObjectPoolIngester: model_parser.NewParsedObjectPoolIngester[model_core.CreatedObjectTree](nil, nil),
		referenceFormat:          object.SHA256V1ReferenceFormat,
		chunkingParameters:       util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
		binaryEncoderFactory:     model_encoding.NewBinaryEncoderFactory(true),
	}
	analysisEncoders := util.Must(c.ComputeAnalysisEncodersObject(model_core.NewSimpleMessage[model_core.CreatedObjectTree](model_analysis_pb.AnalysisEncoders_ValueView{})))
	actionEncoders := util.Must(c.ComputeActionEncodersObject(model_core.NewSimpleMessage[model_core.CreatedObjectTree](model_analysis_pb.ActionEncoders_ValueView{})))
	starlarkValueEncoders := util.Must(c.ComputeStarlarkValueEncodersObject(model_core.NewSimpleMessage[model_core.CreatedObjectTree](
		builderToView[model_analysis_pb.StarlarkValueEncoders_ValueView](
			(&model_analysis_pb.StarlarkValueEncoders_ValueBuilder{}).
				SetFileAccessParameters((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()),
		),
	)))
	chunkingParameters := (&model_chunking_pb.ParametersBuilder{}).
		SetMinimumSizeBytes(1 << 15).
		SetHorizonSizeBytes(1 << 18).
		Build()
	directoryCreationParameters := util.Must(model_filesystem.NewDirectoryCreationParameters(
		protorecord.ToView((&model_filesystem_pb.DirectoryCreationParametersBuilder{}).
			SetAccess((&model_filesystem_pb.DirectoryAccessParametersBuilder{}).Build()).
			SetDirectoriesParameters(chunkingParameters).
			Build()),
		object.SHA256V1ReferenceFormat,
		c.binaryEncoderFactory,
	))

	targetLabel := util.Must(label.NewCanonicalLabel("@@main+//:target"))
	e := actionRunTestEnvironment{}
	tc := &targetContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
		computer:    c,
		context:     t.Context(),
		environment: e,
		targetLabel: targetLabel,
		valueEncodingOptionsFactory: &valueEncodingOptionsFactory[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			computer:       c,
			objectManager:  e,
			objectCreators: &starlarkValueEncoders.Creators,
		},
		analysisEncoders: analysisEncoders,
		namedExecGroups: model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			model_core.MustBuildRepeatedMessage[model_starlark_pb.NamedExecGroupView](&model_starlark_pb.NamedExecGroupBuilder{}),
		),
		execGroups: make([]targetContextExecGroupState, 1),
		outputRegistrar: &targetOutputRegistrar[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			targetLabel:                  targetLabel,
			outputsByPackageRelativePath: map[string]*targetOutput[model_core.CreatedObjectTree]{},
			outputsByFile:                map[*model_starlark.File[model_core.CreatedObjectTree, model_core.CreatedObjectTree]]*targetOutput[model_core.CreatedObjectTree]{},
		},
		actionCreators:              &actionEncoders.Creators,
		directoryCreationParameters: directoryCreationParameters,
	}

	predeclared := map[string]eval.Value{
		"actions": &targetContextActions[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{targetContext: tc},
	}
	runAction := func(t *testing.T, timeout string) error {
		const filename = "@@rules+//:defs.bzl"
		f, err := syntax.Parse(filename, []byte(fmt.Sprintf(`
actions.run(
    executable = "make",
    execution_requirements = {"timeout": %#v},
    mnemonic = "Make",
    outputs = [actions.declare_file("out")],
)
`, timeout)), syntax.Options{})
		require.NoError(t, err)
		m, err := resolve.File(
			f,
			&resolve.BzlDialect,
			func(name string) bool { _, ok := predeclared[name]; return ok },
			func(name string) bool { return false },
		)
		require.NoError(t, err)
		return eval.ExecFile(
			eval.NewThread(t.Context(), nil),
			compile.File(f, m),
			eval.NewInMemoryModule(filename, predeclared, nil),
		)
	}

	t.Run("Invalid", func(t *testing.T) {
		require.ErrorContains(
			t,
			runAction(t, "300s"),
			"action \"Make\" of target \"@@main+//:target\": invalid execution requirement \"timeout\": strconv.ParseInt: parsing \"300s\": invalid syntax",
		)
		require.Empty(t, tc.actions)
	})

	t.Run("Valid", func(t *testing.T) {
		require.NoError(t, runAction(t, "7200"))
		require.Len(t, tc.actions, 1)
		action := builderToView[model_analysis_pb.ConfiguredTarget_Value_ActionView](tc.actions[0].Message)
		require.Equal(t, int64(7200), action.GetDefinition().GetExecutionTimeout().GetSeconds())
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
