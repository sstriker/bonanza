package starlark_test

import (
	"fmt"
	"math/big"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRuleExecGroups(t *testing.T) {
	thread := newTestThread(t)
	filename := util.Must(label.NewCanonicalLabel("@@rules+//:defs.bzl"))
	globals, err := execBzlFile(thread, filename, `
def _impl(ctx):
    pass

plain = rule(implementation = _impl)
implicit_test = rule(implementation = _impl, test = True)
explicit_test = rule(implementation = _impl, test = True, exec_groups = {"test": exec_group()})
analysis_test = rule(implementation = _impl, test = True, analysis_test = True)
`, nil)
	require.NoError(t, err)

	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	options := &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
		Context:                  t.Context(),
		ObjectCreators:           model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
		ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, referenceFormat)),
	}
	definition := func(name string) model_core.Message[model_starlark_pb.Rule_DefinitionView, object.LocalReference] {
		identifier := util.Must(label.NewCanonicalStarlarkIdentifier(filename.String() + "%" + name))
		rule := globals[name].(model_starlark.EncodableValue[object.LocalReference, model_core.CreatedObjectTree])
		encoded, err := encodeValueView(rule.EncodeValue(thread, &identifier, model_starlark.NewValueEncodingContext(options)))
		require.NoError(t, err)
		return model_core.Nested(encoded.Decay(), encoded.Message.GetRule().GetDefinition())
	}
	execGroups := func(name string) protorecord.RepeatedMessage[model_starlark_pb.NamedExecGroupView] {
		return definition(name).Message.GetExecGroups()
	}

	require.Equal(t, 1, execGroups("plain").Len())

	implicit := execGroups("implicit_test")
	require.Equal(t, 2, implicit.Len())
	require.Equal(t, "test", implicit.At(1).GetName())
	toolchains := implicit.At(1).GetExecGroup().GetToolchains()
	require.Equal(t, 1, toolchains.Len())
	require.Equal(t, "@@bazel_tools+//tools/test:default_test_toolchain_type", toolchains.At(0).GetToolchainType())
	require.False(t, toolchains.At(0).GetMandatory())

	explicit := execGroups("explicit_test")
	require.Equal(t, 2, explicit.Len())
	require.Equal(t, "test", explicit.At(1).GetName())
	require.True(t, explicit.At(1).GetExecGroup().GetToolchains().IsEmpty())

	// analysis_test = True, as set by skylib's analysistest.make(),
	// is accepted. It does not affect the rule.
	require.False(t, model_core.ViewsEqual(definition("plain"), definition("implicit_test")))
	require.True(t, model_core.ViewsEqual(definition("implicit_test"), definition("analysis_test")))
}

func TestEncodeRuleIncomingEdgeTransition(t *testing.T) {
	thread := newTestThread(t)
	filename := util.Must(label.NewCanonicalLabel("@@rules+//:defs.bzl"))
	globals, err := execBzlFile(thread, filename, `
def _impl(ctx):
    pass

my_rule = rule(implementation = _impl, cfg = config.none())
default_rule = rule(implementation = _impl)
`, nil)
	require.NoError(t, err)

	options := &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
		Context:                  t.Context(),
		ObjectCreators:           model_starlark.NewValueCreators[model_core.CreatedObjectTree](object.SHA256V1ReferenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
		ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, object.SHA256V1ReferenceFormat)),
	}
	encodeTransition := func(name string) model_starlark_pb.TransitionView {
		identifier := util.Must(label.NewCanonicalStarlarkIdentifier(filename.String() + "%" + name))
		rule := globals[name].(model_starlark.EncodableValue[object.LocalReference, model_core.CreatedObjectTree])
		encoded, err := encodeValueView(rule.EncodeValue(thread, &identifier, model_starlark.NewValueEncodingContext(options)))
		require.NoError(t, err)
		return encoded.Message.GetRule().GetDefinition().GetCfgTransition()
	}
	require.Equal(t, model_starlark_pb.Transition_None_case, encodeTransition("my_rule").WhichKind())
	require.Equal(t, model_starlark_pb.Transition_Target_case, encodeTransition("default_rule").WhichKind())
}

func TestRuleAnalysisTestTransition(t *testing.T) {
	// Analysis tests declared by skylib's analysistest.make() may
	// apply a transition created by analysis_test_transition() to
	// the target under test.
	ctrl := gomock.NewController(t)
	labelResolver := NewMockLabelResolver(ctrl)
	labelResolver.EXPECT().GetCanonicalRepo(util.Must(label.NewCanonicalRepo("rules+")), util.Must(label.NewApparentRepo("other"))).
		Return(new(util.Must(label.NewCanonicalRepo("other+"))), nil)
	labelResolver.EXPECT().GetCanonicalRepo(util.Must(label.NewCanonicalRepo("rules+")), util.Must(label.NewApparentRepo("bazel_tools"))).
		Return(new(util.Must(label.NewCanonicalRepo("bazel_tools+"))), nil).
		AnyTimes()
	thread := newTestThread(t)
	thread.SetLocal(model_starlark.LabelResolverKey, labelResolver)
	filename := util.Must(label.NewCanonicalLabel("@@rules+//pkg:defs.bzl"))
	globals, err := execBzlFile(thread, filename, `
def _impl(ctx):
    pass

_named_transition = analysis_test_transition(
    settings = {"//pkg:flag": False},
)

my_test = rule(
    implementation = _impl,
    analysis_test = True,
    attrs = {
        "target_under_test": attr.label(
            cfg = analysis_test_transition(
                settings = {
                    "@other//:setting": 3,
                    "//command_line_option:compilation_mode": "opt",
                    ":flag": True,
                },
            ),
        ),
        "other_target_under_test": attr.label(cfg = _named_transition),
        "label_target_under_test": attr.label(
            cfg = analysis_test_transition(
                settings = {
                    Label("//command_line_option:compilation_mode"): "dbg",
                    Label("@bazel_tools//command_line_option:compilation_mode"): "opt",
                    Label(":flag"): True,
                },
            ),
        ),
        "split_target_under_test": attr.label(
            cfg = analysis_test_transition(
                settings = {
                    "y": {":flag": False},
                    "x": {":flag": True},
                },
            ),
        ),
    },
    test = True,
)
`, nil)
	require.NoError(t, err)

	options := &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
		Context:                  t.Context(),
		ObjectCreators:           model_starlark.NewValueCreators[model_core.CreatedObjectTree](object.SHA256V1ReferenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
		ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, object.SHA256V1ReferenceFormat)),
	}
	identifier := util.Must(label.NewCanonicalStarlarkIdentifier(filename.String() + "%my_test"))
	rule := globals["my_test"].(model_starlark.EncodableValue[object.LocalReference, model_core.CreatedObjectTree])
	encoded, err := encodeValueView(rule.EncodeValue(thread, &identifier, model_starlark.NewValueEncodingContext(options)))
	require.NoError(t, err)
	cfgs := map[string]model_starlark_pb.TransitionView{}
	for namedAttr := range encoded.Message.GetRule().GetDefinition().GetAttrs().Values() {
		cfgs[namedAttr.GetName()] = namedAttr.GetAttr().GetLabel().GetValueOptions().GetCfg()
	}

	t.Run("Inline", func(t *testing.T) {
		// The transition sets build settings to fixed values,
		// keyed by resolved label. It yields a single
		// configuration.
		cfg := cfgs["target_under_test"]
		require.Equal(t, model_starlark_pb.Transition_UserDefined_case, cfg.WhichKind())
		definition := cfg.GetUserDefined().GetDefinition()
		require.Equal(t, model_starlark_pb.Transition_UserDefined_Definition_Static_case, definition.WhichType())
		static := definition.GetStatic()
		require.Equal(t, "@@rules+//pkg", definition.GetCanonicalPackage())
		require.Equal(t, 1, static.GetOutputConfigurations().Len())
		outputConfiguration := static.GetOutputConfigurations().At(0)
		require.Equal(t, "", outputConfiguration.GetKey())
		outputs := outputConfiguration.GetOutputs()
		require.Equal(t, 3, outputs.Len())
		require.Equal(t, "@@bazel_tools+//command_line_option:compilation_mode", outputs.At(0).GetBuildSettingLabel())
		require.Equal(t, "opt", string(outputs.At(0).GetValue().GetStr().GetContentsInline()))
		require.Equal(t, "@@other+//:setting", outputs.At(1).GetBuildSettingLabel())
		require.Equal(t, model_starlark_pb.Value_Int_case, outputs.At(1).GetValue().WhichKind())
		require.Equal(t, int64(3), model_starlark.DecodeInt(outputs.At(1).GetValue().GetInt()).Int64())
		require.Equal(t, "@@rules+//pkg:flag", outputs.At(2).GetBuildSettingLabel())
		require.True(t, outputs.At(2).GetValue().GetBool())
	})

	t.Run("Named", func(t *testing.T) {
		// Transitions assigned to globals are referenced by
		// identifier, instead of being inlined.
		cfg := cfgs["other_target_under_test"]
		require.Equal(t, model_starlark_pb.Transition_UserDefined_case, cfg.WhichKind())
		require.Equal(t, "@@rules+//pkg:defs.bzl%_named_transition", cfg.GetUserDefined().GetIdentifier())
	})

	t.Run("LabelKeys", func(t *testing.T) {
		// Only strings starting with "//command_line_option:"
		// refer to native command line options. Label objects
		// always refer to a target in a specific repo.
		cfg := cfgs["label_target_under_test"]
		require.Equal(t, model_starlark_pb.Transition_UserDefined_case, cfg.WhichKind())
		outputConfigurations := cfg.GetUserDefined().GetDefinition().GetStatic().GetOutputConfigurations()
		require.Equal(t, 1, outputConfigurations.Len())
		outputs := outputConfigurations.At(0).GetOutputs()
		require.Equal(t, 3, outputs.Len())
		require.Equal(t, "@@bazel_tools+//command_line_option:compilation_mode", outputs.At(0).GetBuildSettingLabel())
		require.Equal(t, "opt", string(outputs.At(0).GetValue().GetStr().GetContentsInline()))
		require.Equal(t, "@@rules+//command_line_option:compilation_mode", outputs.At(1).GetBuildSettingLabel())
		require.Equal(t, "dbg", string(outputs.At(1).GetValue().GetStr().GetContentsInline()))
		require.Equal(t, "@@rules+//pkg:flag", outputs.At(2).GetBuildSettingLabel())
		require.True(t, outputs.At(2).GetValue().GetBool())
	})

	t.Run("DictOfDicts", func(t *testing.T) {
		// Unlike Bazel, settings may describe multiple
		// configurations, in the same way as the return value
		// of a transition's implementation function.
		cfg := cfgs["split_target_under_test"]
		require.Equal(t, model_starlark_pb.Transition_UserDefined_case, cfg.WhichKind())
		outputConfigurations := cfg.GetUserDefined().GetDefinition().GetStatic().GetOutputConfigurations()
		require.Equal(t, 2, outputConfigurations.Len())
		for i, expected := range []struct {
			key   string
			value bool
		}{{"x", true}, {"y", false}} {
			outputConfiguration := outputConfigurations.At(i)
			require.Equal(t, expected.key, outputConfiguration.GetKey())
			require.Equal(t, 1, outputConfiguration.GetOutputs().Len())
			require.Equal(t, "@@rules+//pkg:flag", outputConfiguration.GetOutputs().At(0).GetBuildSettingLabel())
			require.Equal(t, expected.value, outputConfiguration.GetOutputs().At(0).GetValue().GetBool())
		}
	})

	t.Run("DuplicateLabel", func(t *testing.T) {
		_, err := execBzlFile(thread, filename, `
analysis_test_transition(
    settings = {":flag": True, "//pkg:flag": False},
)
`, nil)
		require.ErrorContains(t, err, "dict contains duplicate keys")

		_, err = execBzlFile(thread, filename, `
analysis_test_transition(
    settings = {
        "//command_line_option:compilation_mode": "opt",
        Label("@bazel_tools//command_line_option:compilation_mode"): "dbg",
    },
)
`, nil)
		require.ErrorContains(t, err, "dict contains duplicate keys")
	})

	t.Run("InvalidLabel", func(t *testing.T) {
		_, err := execBzlFile(thread, filename, `
analysis_test_transition(
    settings = {"//pkg:": True},
)
`, nil)
		require.ErrorContains(t, err, "build setting label \"//pkg:\"")

		_, err = execBzlFile(thread, filename, `
analysis_test_transition(
    settings = {"//command_line_option:": True},
)
`, nil)
		require.ErrorContains(t, err, "invalid build setting label \"//command_line_option:\"")
	})
}

// callRuleDefinition invokes a rule from within a BUILD file, returning
// the rule target that is registered.
func callRuleDefinition(t *testing.T, definition model_starlark.RuleDefinition[object.LocalReference, model_core.CreatedObjectTree], kwargs ...eval.NamedArg) (model_starlark_pb.RuleTargetView, error) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	objectManager := NewMockObjectManagerForTesting(ctrl)
	targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, model_core.CreatedObjectTree](
		ctx,
		model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, encoder),
		util.Must(chunking.NewParameters(16*1024, 8*(16*1024), referenceFormat)),
		objectManager,
		&model_starlark.ValueReaders[object.LocalReference]{},
		model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}),
	)
	defer targetRegistrar.Discard()

	thread := newTestThread(t)
	thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
	thread.SetLocal(model_starlark.CanonicalPackageKey, util.Must(label.NewCanonicalPackage("@@main+//foo")))
	thread.SetLocal(model_starlark.ValueEncodingOptionsKey, &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
		Context:                  ctx,
		ObjectCreators:           model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, encoder),
		ObjectManager:            objectManager,
		ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, referenceFormat)),
	})

	identifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%my_rule"))
	rule := model_starlark.NewRule(&identifier, definition)
	if _, err := eval.Call(thread, rule, eval.Args{Named: append([]eval.NamedArg{{Name: "name", Value: eval.String("t")}}, kwargs...)}); err != nil {
		return model_starlark_pb.RuleTargetView{}, err
	}
	return getTargetDefinition(t, targetRegistrar, "t").GetRuleTarget(), nil
}

// callRule is identical to callRuleDefinition(), except that it invokes
// a rule of a given type that has no attrs, and only a default exec
// group.
func callRule(t *testing.T, ruleType model_starlark_pb.Rule_Definition_Type, kwargs ...eval.NamedArg) (model_starlark_pb.RuleTargetView, error) {
	return callRuleDefinition(t, newRuleDefinition(nil, newExecGroups(""), ruleType), kwargs...)
}

// newRuleDefinition returns the definition of a rule that only has the
// provided properties.
func newRuleDefinition(
	attrs map[label.StarlarkIdentifier]*model_starlark.Attr[object.LocalReference, model_core.CreatedObjectTree],
	execGroups map[string]*model_starlark.ExecGroup[object.LocalReference, model_core.CreatedObjectTree],
	ruleType model_starlark_pb.Rule_Definition_Type,
) model_starlark.RuleDefinition[object.LocalReference, model_core.CreatedObjectTree] {
	return model_starlark.NewStarlarkRuleDefinition[object.LocalReference, model_core.CreatedObjectTree](
		attrs,
		/* buildSetting = */ nil,
		/* cfg = */ nil,
		execGroups,
		/* implementation = */ nil,
		/* initializer = */ nil,
		/* provides = */ nil,
		ruleType,
		/* subrules = */ nil,
	)
}

// newExecGroups creates exec groups that don't have any properties
// other than their names.
func newExecGroups(names ...string) map[string]*model_starlark.ExecGroup[object.LocalReference, model_core.CreatedObjectTree] {
	execGroups := map[string]*model_starlark.ExecGroup[object.LocalReference, model_core.CreatedObjectTree]{}
	for _, name := range names {
		execGroups[name] = model_starlark.NewExecGroup[object.LocalReference, model_core.CreatedObjectTree](nil, nil)
	}
	return execGroups
}

func TestRuleCallExecCompatibleWith(t *testing.T) {
	linux := eval.NewList([]eval.Value{
		model_starlark.NewLabel[object.LocalReference, model_core.CreatedObjectTree](util.Must(label.NewResolvedLabel("@@platforms+//os:linux"))),
	})
	execCompatibleWith := eval.NamedArg{Name: "exec_compatible_with", Value: linux}
	execCompatibleWithAttrs := map[label.StarlarkIdentifier]*model_starlark.Attr[object.LocalReference, model_core.CreatedObjectTree]{
		util.Must(label.NewStarlarkIdentifier("exec_compatible_with")): model_starlark.NewAttr[object.LocalReference, model_core.CreatedObjectTree](
			model_starlark.NewLabelListAttrType(
				/* allowEmpty = */ true,
				model_starlark.LabelOptions[object.LocalReference, model_core.CreatedObjectTree]{
					Cfg: model_starlark.NewUnconfiguredTransitionDefinition[object.LocalReference, model_core.CreatedObjectTree](),
				},
			),
			/* defaultValue = */ nil,
			/* configurable = */ false,
		),
	}

	t.Run("NoExecGroups", func(t *testing.T) {
		// There is nothing to place constraints on.
		_, err := callRuleDefinition(
			t,
			newRuleDefinition(nil, nil, model_starlark_pb.Rule_Definition_NON_EXECUTABLE),
			execCompatibleWith,
		)
		require.ErrorContains(t, err, "unexpected keyword argument 'exec_compatible_with'")
	})

	t.Run("NoExecGroupsExplicitAttr", func(t *testing.T) {
		// Rules like toolchain() declare the attribute
		// themselves. It should be treated like any other.
		ruleTarget, err := callRuleDefinition(
			t,
			newRuleDefinition(execCompatibleWithAttrs, nil, model_starlark_pb.Rule_Definition_NON_EXECUTABLE),
			execCompatibleWith,
		)
		require.NoError(t, err)
		require.Equal(t, 1, ruleTarget.GetAttrValues().Len())

		_, err = callRuleDefinition(
			t,
			newRuleDefinition(execCompatibleWithAttrs, nil, model_starlark_pb.Rule_Definition_NON_EXECUTABLE),
			eval.NamedArg{
				Name: "exec_compatible_with",
				Value: model_starlark.NewSelect[object.LocalReference, model_core.CreatedObjectTree](
					[]model_starlark.SelectGroup{model_starlark.NewSelectGroup(nil, linux, "")},
					0,
				),
			},
		)
		require.EqualError(t, err, "invalid argument \"exec_compatible_with\": attribute is not configurable, meaning select() cannot be used")
	})

	t.Run("ExecGroupsExplicitAttr", func(t *testing.T) {
		_, err := callRuleDefinition(
			t,
			newRuleDefinition(
				execCompatibleWithAttrs,
				newExecGroups(""),
				model_starlark_pb.Rule_Definition_NON_EXECUTABLE,
			),
			execCompatibleWith,
		)
		require.EqualError(t, err, "rule uses attribute with name \"exec_compatible_with\", which is reserved for rules having exec groups")
	})
}

func TestRuleCallExecGroupCompatibleWith(t *testing.T) {
	labels := func(labels ...string) eval.Value {
		values := make([]eval.Value, 0, len(labels))
		for _, l := range labels {
			values = append(values, model_starlark.NewLabel[object.LocalReference, model_core.CreatedObjectTree](util.Must(label.NewResolvedLabel(l))))
		}
		return eval.NewList(values)
	}
	execGroupCompatibleWith := func(entries ...[2]eval.Value) eval.NamedArg {
		return eval.NamedArg{
			Name:  "exec_group_compatible_with",
			Value: util.Must(eval.NewImmutableDict(newTestThread(t), entries)),
		}
	}
	getConstraintValues := func(ruleTarget model_starlark_pb.RuleTargetView) (out [][]string) {
		for entry := range ruleTarget.GetExecGroupCompatibleWith().Values() {
			out = append(out, entry.GetConstraintValues().ToSlice())
		}
		return out
	}

	newNamedExecGroup := func(name string) protorecord.Built[model_starlark_pb.NamedExecGroupView] {
		return (&model_starlark_pb.NamedExecGroupBuilder{}).
			SetName(name).
			SetExecGroup((&model_starlark_pb.ExecGroupBuilder{}).Build()).
			Build()
	}
	// The exec groups of a rule can be backed by either Starlark
	// values or a Protobuf message.
	for name, definition := range map[string]model_starlark.RuleDefinition[object.LocalReference, model_core.CreatedObjectTree]{
		"Starlark": newRuleDefinition(nil, newExecGroups("", "empty", "link", "test"), model_starlark_pb.Rule_Definition_NON_EXECUTABLE),
		"Proto": model_starlark.NewProtoRuleDefinition[object.LocalReference, model_core.CreatedObjectTree](
			model_core.NewSimpleMessage[object.LocalReference](model_core.MustBuildView[model_starlark_pb.Rule_DefinitionView]((&model_starlark_pb.Rule_DefinitionBuilder{}).
				SetExecGroups(protorecord.BuildRepeatedMessage(
					newNamedExecGroup(""),
					newNamedExecGroup("empty"),
					newNamedExecGroup("link"),
					newNamedExecGroup("test"),
				)))),
		),
	} {
		t.Run(name, func(t *testing.T) {
			t.Run("Unset", func(t *testing.T) {
				ruleTarget, err := callRuleDefinition(
					t,
					definition,
					eval.NamedArg{Name: "exec_compatible_with", Value: eval.None},
					eval.NamedArg{Name: "exec_group_compatible_with", Value: eval.None},
				)
				require.NoError(t, err)
				// There should be one entry per exec group,
				// even if there are no constraints.
				require.Equal(t, [][]string{nil, nil, nil, nil}, getConstraintValues(ruleTarget))
			})

			t.Run("Set", func(t *testing.T) {
				// exec_compatible_with should be stored as the
				// constraints of the default exec group.
				// Constraints should be stored in the order of the
				// exec groups of the rule, without duplicates.
				ruleTarget, err := callRuleDefinition(
					t,
					definition,
					eval.NamedArg{Name: "exec_compatible_with", Value: labels("@@platforms+//os:linux")},
					execGroupCompatibleWith(
						[2]eval.Value{eval.String("test"), labels("@@platforms+//os:linux", "@@platforms+//cpu:x86_64", "@@platforms+//os:linux")},
						[2]eval.Value{eval.String("empty"), labels()},
						[2]eval.Value{eval.String("link"), labels("@@platforms+//os:macos")},
					),
				)
				require.NoError(t, err)
				require.Equal(t, [][]string{
					{"@@platforms+//os:linux"},
					nil,
					{"@@platforms+//os:macos"},
					{"@@platforms+//cpu:x86_64", "@@platforms+//os:linux"},
				}, getConstraintValues(ruleTarget))
			})

			t.Run("DefaultExecGroup", func(t *testing.T) {
				// Just like rule(exec_groups = ...), the default exec
				// group cannot be referred to explicitly.
				_, err := callRuleDefinition(
					t,
					definition,
					execGroupCompatibleWith([2]eval.Value{eval.String(""), labels("@@platforms+//os:linux")}),
				)
				require.EqualError(t, err, "\"exec_group_compatible_with\" cannot contain an exec_group with name \"\"")
			})

			t.Run("UnknownExecGroup", func(t *testing.T) {
				// Exec groups need to exist, even if no constraints are
				// placed on them.
				for _, constraintValues := range []eval.Value{labels(), labels("@@platforms+//os:linux")} {
					_, err := callRuleDefinition(
						t,
						definition,
						execGroupCompatibleWith(
							[2]eval.Value{eval.String("link"), labels("@@platforms+//os:linux")},
							[2]eval.Value{eval.String("strip"), constraintValues},
						),
					)
					require.EqualError(t, err, "target \"t\" places constraints on exec group \"strip\", which does not exist")
				}
			})
		})
	}

	t.Run("NoDefaultExecGroup", func(t *testing.T) {
		_, err := callRuleDefinition(
			t,
			newRuleDefinition(nil, newExecGroups("link"), model_starlark_pb.Rule_Definition_NON_EXECUTABLE),
			eval.NamedArg{Name: "exec_compatible_with", Value: labels("@@platforms+//os:linux")},
		)
		require.EqualError(t, err, "target \"t\" places constraints on exec group \"\", which does not exist")
	})
}

func TestRuleCallTest(t *testing.T) {
	intValue := func(i int64) *model_starlark_pb.ValueBuilder {
		return (&model_starlark_pb.ValueBuilder{}).
			SetInt(model_starlark.EncodeInt(big.NewInt(i)))
	}
	noMatchGroup := func(v *model_starlark_pb.ValueBuilder) *model_starlark_pb.Select_GroupBuilder {
		return (&model_starlark_pb.Select_GroupBuilder{}).
			SetNoMatchValue(v.Build())
	}

	t.Run("NotATest", func(t *testing.T) {
		// Attributes specific to tests should not be accepted
		// by other rules.
		ruleTarget, err := callRule(t, model_starlark_pb.Rule_Definition_NON_EXECUTABLE)
		require.NoError(t, err)
		require.False(t, ruleTarget.GetTest().IsSet())

		_, err = callRule(t, model_starlark_pb.Rule_Definition_NON_EXECUTABLE, eval.NamedArg{Name: "size", Value: eval.String("small")})
		require.ErrorContains(t, err, "unexpected keyword argument 'size'")
	})

	t.Run("Defaults", func(t *testing.T) {
		ruleTarget, err := callRule(t, model_starlark_pb.Rule_Definition_TEST)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, (&model_starlark_pb.RuleTarget_TestBuilder{}).
			SetSize(model_starlark_pb.TestSize_MEDIUM).
			SetTimeout(model_starlark_pb.TestTimeout_MODERATE).
			SetShardCount(protorecord.BuildRepeatedMessage(noMatchGroup(intValue(1)).Build())).
			SetArgs(protorecord.BuildRepeatedMessage(noMatchGroup((&model_starlark_pb.ValueBuilder{}).
				SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).Build())).Build())), ruleTarget.GetTest())
	})

	t.Run("TimeoutDerivedFromSize", func(t *testing.T) {
		ruleTarget, err := callRule(t, model_starlark_pb.Rule_Definition_TEST, eval.NamedArg{Name: "size", Value: eval.String("enormous")})
		require.NoError(t, err)
		require.Equal(t, model_starlark_pb.TestSize_ENORMOUS, ruleTarget.GetTest().GetSize())
		require.Equal(t, model_starlark_pb.TestTimeout_ETERNAL, ruleTarget.GetTest().GetTimeout())
	})

	t.Run("Explicit", func(t *testing.T) {
		// shard_count and args are configurable.
		condition := util.Must(label.NewResolvedLabel("@@main+//:cond"))
		ruleTarget, err := callRule(
			t,
			model_starlark_pb.Rule_Definition_TEST,
			eval.NamedArg{Name: "size", Value: eval.String("small")},
			eval.NamedArg{Name: "timeout", Value: eval.String("long")},
			eval.NamedArg{Name: "flaky", Value: eval.True},
			eval.NamedArg{Name: "local", Value: eval.True},
			eval.NamedArg{Name: "shard_count", Value: model_starlark.NewSelect[object.LocalReference, model_core.CreatedObjectTree](
				[]model_starlark.SelectGroup{
					model_starlark.NewSelectGroup(
						map[label.ResolvedLabel]eval.Value{condition: eval.MakeInt(4)},
						eval.MakeInt(2),
						"",
					),
				},
				/* concatenationOperator = */ 0,
			)},
			eval.NamedArg{Name: "args", Value: eval.NewList([]eval.Value{eval.String("--foo")})},
		)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, (&model_starlark_pb.RuleTarget_TestBuilder{}).
			SetSize(model_starlark_pb.TestSize_SMALL).
			SetTimeout(model_starlark_pb.TestTimeout_LONG).
			SetFlaky(true).
			SetLocal(true).
			SetShardCount(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_GroupBuilder{}).
				SetConditions(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_ConditionBuilder{}).
					SetConditionIdentifier("@@main+//:cond").
					SetValue(intValue(4).Build()).Build())).
				SetNoMatchValue(intValue(2).Build()).Build())).
			SetArgs(protorecord.BuildRepeatedMessage(noMatchGroup((&model_starlark_pb.ValueBuilder{}).
				SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).
					SetElements(protorecord.BuildRepeatedMessage((&model_starlark_pb.ValueListBuilder{}).
						SetLeaf(newStringValue("--foo").Build()).Build())).Build())).Build())), ruleTarget.GetTest())
	})

	t.Run("InvalidValues", func(t *testing.T) {
		for name, testCase := range map[string]struct {
			kwarg         eval.NamedArg
			expectedError string
		}{
			"Size":     {eval.NamedArg{Name: "size", Value: eval.String("huge")}, "attribute \"size\": invalid test size \"huge\""},
			"SizeCase": {eval.NamedArg{Name: "size", Value: eval.String("SMALL")}, "attribute \"size\": invalid test size \"SMALL\""},
			"Timeout":  {eval.NamedArg{Name: "timeout", Value: eval.String("forever")}, "attribute \"timeout\": invalid test timeout \"forever\""},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := callRule(t, model_starlark_pb.Rule_Definition_TEST, testCase.kwarg)
				require.ErrorContains(t, err, testCase.expectedError)
			})
		}
	})
}

func TestRuleCallOutputAttr(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	valueEncodingOptions := &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
		Context:                  ctx,
		ObjectCreators:           model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, encoder),
		ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, referenceFormat)),
	}
	attr := model_starlark.NewAttr[object.LocalReference, model_core.CreatedObjectTree](
		model_starlark.NewOutputAttrType[object.LocalReference, model_core.CreatedObjectTree](""),
		/* defaultValue = */ nil,
		/* configurable = */ false,
	)

	// Outputs are never configurable, meaning they cannot be
	// provided using select().
	callRule := func(out eval.Value) error {
		objectManager := NewMockObjectManagerForTesting(ctrl)
		targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, model_core.CreatedObjectTree](
			ctx,
			model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, encoder),
			util.Must(chunking.NewParameters(16*1024, 8*(16*1024), referenceFormat)),
			objectManager,
			&model_starlark.ValueReaders[object.LocalReference]{},
			model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}),
		)
		defer targetRegistrar.Discard()

		thread := newTestThread(t)
		thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
		thread.SetLocal(model_starlark.CanonicalPackageKey, util.Must(label.NewCanonicalPackage("@@main+//foo")))
		thread.SetLocal(model_starlark.ValueEncodingOptionsKey, valueEncodingOptions)

		identifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%my_rule"))
		rule := model_starlark.NewRule(
			&identifier,
			model_starlark.NewStarlarkRuleDefinition[object.LocalReference, model_core.CreatedObjectTree](
				/* attrs = */ map[label.StarlarkIdentifier]*model_starlark.Attr[object.LocalReference, model_core.CreatedObjectTree]{
					util.Must(label.NewStarlarkIdentifier("out")): attr,
				},
				/* buildSetting = */ nil,
				/* cfg = */ nil,
				/* execGroups = */ nil,
				/* implementation = */ nil,
				/* initializer = */ nil,
				/* provides = */ nil,
				model_starlark_pb.Rule_Definition_NON_EXECUTABLE,
				/* subrules = */ nil,
			),
		)
		_, err := eval.Call(thread, rule, eval.Args{Named: []eval.NamedArg{
			{Name: "name", Value: eval.String("t")},
			{Name: "out", Value: out},
		}})
		return err
	}

	outLabel := model_starlark.NewLabel[object.LocalReference, model_core.CreatedObjectTree](util.Must(label.NewResolvedLabel("@@main+//foo:a.txt")))
	require.NoError(t, callRule(outLabel))
	require.EqualError(t, callRule(model_starlark.NewSelect[object.LocalReference, model_core.CreatedObjectTree](
		[]model_starlark.SelectGroup{model_starlark.NewSelectGroup(nil, outLabel, "")},
		0,
	)), "invalid argument \"out\": attribute is not configurable, meaning select() cannot be used")
}

func TestRuleCallBuildSetting(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)

	// callRule invokes a bool build setting rule having the
	// provided attrs from within a BUILD file, returning the build
	// setting properties of the rule target that is registered.
	callRule := func(t *testing.T, attrs map[label.StarlarkIdentifier]*model_starlark.Attr[object.LocalReference, model_core.CreatedObjectTree], kwargs ...eval.NamedArg) (model_starlark_pb.RuleTarget_BuildSettingView, error) {
		objectManager := NewMockObjectManagerForTesting(ctrl)
		targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, model_core.CreatedObjectTree](
			ctx,
			model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, encoder),
			util.Must(chunking.NewParameters(16*1024, 8*(16*1024), referenceFormat)),
			objectManager,
			&model_starlark.ValueReaders[object.LocalReference]{},
			model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}),
		)
		defer targetRegistrar.Discard()

		thread := newTestThread(t)
		thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
		thread.SetLocal(model_starlark.CanonicalPackageKey, util.Must(label.NewCanonicalPackage("@@main+//foo")))
		thread.SetLocal(model_starlark.LabelResolverKey, NewMockLabelResolver(ctrl))
		thread.SetLocal(model_starlark.ValueEncodingOptionsKey, &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
			Context:                  ctx,
			ObjectCreators:           model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, encoder),
			ObjectManager:            objectManager,
			ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, referenceFormat)),
		})

		identifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%my_flag"))
		rule := model_starlark.NewRule(
			&identifier,
			model_starlark.NewStarlarkRuleDefinition[object.LocalReference, model_core.CreatedObjectTree](
				attrs,
				model_starlark.NewBuildSetting(model_starlark.NewBoolBuildSettingType[object.LocalReference, model_core.CreatedObjectTree](), true),
				/* cfg = */ nil,
				/* execGroups = */ nil,
				/* implementation = */ nil,
				/* initializer = */ nil,
				/* provides = */ nil,
				model_starlark_pb.Rule_Definition_NON_EXECUTABLE,
				/* subrules = */ nil,
			),
		)
		if _, err := eval.Call(thread, rule, eval.Args{Named: append(
			[]eval.NamedArg{
				{Name: "name", Value: eval.String("t")},
				{Name: "build_setting_default", Value: eval.True},
			},
			kwargs...,
		)}); err != nil {
			return model_starlark_pb.RuleTarget_BuildSettingView{}, err
		}
		return getTargetDefinition(t, targetRegistrar, "t").GetRuleTarget().GetBuildSetting(), nil
	}
	targetScope := (&model_starlark_pb.BuildSettingScopeBuilder{}).
		SetTarget((&wellknown.EmptyBuilder{}).Build())

	t.Run("Defaults", func(t *testing.T) {
		buildSetting, err := callRule(t, nil)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, targetScope, buildSetting.GetScope())
		require.False(t, buildSetting.GetOnLeaveScope().IsSet())
	})

	t.Run("Explicit", func(t *testing.T) {
		buildSetting, err := callRule(
			t,
			nil,
			eval.NamedArg{Name: "scope", Value: eval.String("exec:--:host_flag")},
			eval.NamedArg{Name: "on_leave_scope", Value: eval.False},
		)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, (&model_starlark_pb.BuildSettingScopeBuilder{}).
			SetExec("@@main+//foo:host_flag"), buildSetting.GetScope())
		protorecordtest.RequireEqual(t, (&model_starlark_pb.ValueBuilder{}).
			SetBool(false), buildSetting.GetOnLeaveScope())
	})

	t.Run("InvalidScope", func(t *testing.T) {
		_, err := callRule(t, nil, eval.NamedArg{Name: "scope", Value: eval.String("everywhere")})
		require.ErrorContains(t, err, "invalid build setting scope \"everywhere\"")
	})

	t.Run("InvalidOnLeaveScope", func(t *testing.T) {
		// on_leave_scope must match the type of the build
		// setting.
		_, err := callRule(t, nil, eval.NamedArg{Name: "on_leave_scope", Value: eval.String("false")})
		require.Error(t, err)
	})

	t.Run("SelectScope", func(t *testing.T) {
		// The scope needs to be known prior to configuration,
		// so it cannot be configurable.
		_, err := callRule(t, nil, eval.NamedArg{Name: "scope", Value: model_starlark.NewSelect[object.LocalReference, model_core.CreatedObjectTree](
			[]model_starlark.SelectGroup{
				model_starlark.NewSelectGroup(nil, eval.String("universal"), ""),
			},
			/* concatenationOperator = */ 0,
		)})
		require.Error(t, err)
	})
}

func TestRuleCallInitializerNoneAttrs(t *testing.T) {
	// Attrs whose value is None should not be provided to the
	// initializer, so that it treats them as being absent.
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, model_core.CreatedObjectTree](
		ctx,
		model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, encoder),
		util.Must(chunking.NewParameters(16*1024, 8*(16*1024), referenceFormat)),
		NewMockObjectManagerForTesting(ctrl),
		&model_starlark.ValueReaders[object.LocalReference]{},
		model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}),
	)
	defer targetRegistrar.Discard()

	thread := newTestThread(t)
	thread.SetLocal(model_starlark.LabelResolverKey, NewMockLabelResolver(ctrl))
	globals, err := execBzlFile(
		thread,
		util.Must(label.NewCanonicalLabel("@@rules+//:defs.bzl")),
		`
def _impl(ctx):
    pass

def _initializer(**kwargs):
    if sorted(kwargs) != ["b", "name"]:
        fail("got ", kwargs)
    return kwargs

my_rule = rule(
    implementation = _impl,
    initializer = _initializer,
    attrs = {
        "a": attr.string(),
        "b": attr.string(),
        "c": attr.string(),
    },
)
`,
		nil,
	)
	require.NoError(t, err)

	thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
	thread.SetLocal(model_starlark.CanonicalPackageKey, util.Must(label.NewCanonicalPackage("@@main+//foo")))
	thread.SetLocal(model_starlark.ValueEncodingOptionsKey, &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{})
	_, err = eval.Call(thread, globals["my_rule"], eval.Args{Named: []eval.NamedArg{
		{Name: "name", Value: eval.String("t")},
		{Name: "a", Value: eval.None},
		{Name: "b", Value: eval.String("hello")},
	}})
	require.NoError(t, err)
}

func TestRuleCallInitializerPrivateAttrs(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)

	// callRule declares a rule in a given repo that has an
	// initializer returning an expression, and invokes it from
	// within a BUILD file.
	callRule := func(t *testing.T, repo, initializerResult string) (model_starlark_pb.RuleTargetView, error) {
		objectManager := NewMockObjectManagerForTesting(ctrl)
		targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, model_core.CreatedObjectTree](
			ctx,
			model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, encoder),
			util.Must(chunking.NewParameters(16*1024, 8*(16*1024), referenceFormat)),
			objectManager,
			&model_starlark.ValueReaders[object.LocalReference]{},
			model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}),
		)
		defer targetRegistrar.Discard()

		thread := newTestThread(t)
		thread.SetLocal(model_starlark.LabelResolverKey, NewMockLabelResolver(ctrl))
		globals, err := execBzlFile(
			thread,
			util.Must(label.NewCanonicalLabel("@@"+repo+"//:defs.bzl")),
			`
def _impl(ctx):
    pass

def _initializer(**kwargs):
    return `+initializerResult+`

my_rule = rule(
    implementation = _impl,
    initializer = _initializer,
    attrs = {
        "deps": attr.label_list(),
        "_a": attr.bool(default = False),
        "_b": attr.label_list(),
        "_c": attr.bool(default = False),
    },
)
`,
			nil,
		)
		require.NoError(t, err)

		thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
		thread.SetLocal(model_starlark.CanonicalPackageKey, util.Must(label.NewCanonicalPackage("@@main+//foo")))
		thread.SetLocal(model_starlark.ValueEncodingOptionsKey, &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
			Context:                  ctx,
			ObjectCreators:           model_starlark.NewValueCreators[model_core.CreatedObjectTree](referenceFormat, encoder),
			ObjectManager:            objectManager,
			ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, referenceFormat)),
		})
		if _, err := eval.Call(thread, globals["my_rule"], eval.Args{Named: []eval.NamedArg{
			{Name: "name", Value: eval.String("t")},
			{Name: "deps", Value: eval.NewList([]eval.Value{eval.String(":dep")})},
		}}); err != nil {
			return model_starlark_pb.RuleTargetView{}, err
		}
		return getTargetDefinition(t, targetRegistrar, "t").GetRuleTarget(), nil
	}
	noMatchGroup := func(v *model_starlark_pb.ValueBuilder) *model_starlark_pb.Select_GroupBuilder {
		return (&model_starlark_pb.Select_GroupBuilder{}).
			SetNoMatchValue(v.Build())
	}

	t.Run("Allowed", func(t *testing.T) {
		// Values should be stored in the same order as the
		// attrs of the rule. Attrs that are left at their
		// default value, such as "_a" and the ones that are
		// added to rules implicitly, should be set to None.
		for _, repo := range []string{"builtins_bzl+", "builtins_core+", "rules_cc+", "rules_cc+0.2.22"} {
			ruleTarget, err := callRule(t, repo, `kwargs | {"_c": True, "_b": kwargs["deps"], "_a": None}`)
			require.NoError(t, err, repo)
			noneValue := (&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
				SetValueParts(protorecord.BuildRepeatedMessage(noMatchGroup((&model_starlark_pb.ValueBuilder{}).
					SetNone((&wellknown.EmptyBuilder{}).Build())).Build()))
			depsValue := (&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
				SetValueParts(protorecord.BuildRepeatedMessage(noMatchGroup((&model_starlark_pb.ValueBuilder{}).
					SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).
						SetElements(protorecord.BuildRepeatedMessage((&model_starlark_pb.ValueListBuilder{}).
							SetLeaf((&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//foo:dep").Build()).Build())).Build())).Build()))
			trueValue := (&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
				SetValueParts(protorecord.BuildRepeatedMessage(noMatchGroup((&model_starlark_pb.ValueBuilder{}).
					SetBool(true)).Build()))

			// "__configuration", "__default_toolchains",
			// "__target_platform", "__workspace_status", "_a",
			// "_b", "_c", "deps", "features" and "toolchains".
			expected := []*model_starlark_pb.RuleTarget_AttrValueBuilder{
				noneValue, noneValue, noneValue, noneValue, noneValue,
				depsValue, trueValue, depsValue, noneValue, noneValue,
			}
			attrValues := ruleTarget.GetAttrValues()
			require.Equal(t, len(expected), attrValues.Len())
			for i, attrValue := range attrValues.All() {
				protorecordtest.RequireEqual(t, expected[i], attrValue, i)
			}
		}
	})

	t.Run("NotAllowed", func(t *testing.T) {
		// The check should also be performed if the attr does
		// not exist, or if its value is None.
		for _, repo := range []string{"rules+", "my_rules_cc+"} {
			for _, attr := range []string{`"_a": True`, `"_a": None`, `"_nonexistent": True`} {
				_, err := callRule(t, repo, "kwargs | {"+attr+"}")
				require.ErrorContains(t, err, "file \"@@"+repo+"//:defs.bzl\" cannot use private API")
			}
		}
	})

	t.Run("NonexistentAttr", func(t *testing.T) {
		_, err := callRule(t, "rules_cc+", `kwargs | {"_nonexistent": True}`)
		require.EqualError(t, err, "initializer returned value for attr \"_nonexistent\", which does not exist")
	})

	t.Run("InvalidValue", func(t *testing.T) {
		_, err := callRule(t, "rules_cc+", `kwargs | {"_b": 123}`)
		require.ErrorContains(t, err, "invalid argument \"_b\"")
	})
}

func TestRuleCallDiscardsEncodedAttrsOnError(t *testing.T) {
	// If an attribute of a rule target cannot be encoded (e.g.,
	// because resolving a label requires a value that has not been
	// computed yet, causing evaluation to be restarted), the
	// values of the attributes encoded before it must be released.
	// Otherwise the leak checker turns the restart into a failure.
	type metadata = *model_core.LeakCheckingReferenceMetadata[model_core.NoopReferenceMetadata]
	ctx := t.Context()
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	chunkingParameters := util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat))
	objectManager := model_core.NewLeakCheckingObjectManager[object.LocalReference, model_core.NoopReferenceMetadata](discardingObjectManager{}, true)
	targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, metadata](
		ctx,
		model_starlark.NewValueCreators[metadata](chunkingParameters.GetReferenceFormat(), encoder),
		chunkingParameters,
		objectManager,
		&model_starlark.ValueReaders[object.LocalReference]{},
		model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}),
	)
	defer targetRegistrar.Discard()

	thread := newTestThread(t)
	thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
	thread.SetLocal(model_starlark.CanonicalPackageKey, util.Must(label.NewCanonicalPackage("@@main+//foo")))
	thread.SetLocal(model_starlark.ValueEncodingOptionsKey, &model_starlark.ValueEncodingOptions[object.LocalReference, metadata]{
		Context:                  ctx,
		ObjectCreators:           model_starlark.NewValueCreators[metadata](chunkingParameters.GetReferenceFormat(), encoder),
		ObjectManager:            objectManager,
		ObjectChunkingParameters: chunkingParameters,
	})

	identifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%my_rule"))
	rule := model_starlark.NewRule(
		&identifier,
		model_starlark.NewStarlarkRuleDefinition[object.LocalReference, metadata](
			/* attrs = */ map[label.StarlarkIdentifier]*model_starlark.Attr[object.LocalReference, metadata]{
				util.Must(label.NewStarlarkIdentifier("a")): model_starlark.NewAttr[object.LocalReference, metadata](
					model_starlark.NewStringListAttrType[object.LocalReference, metadata](true),
					/* defaultValue = */ nil,
					/* configurable = */ true,
				),
				util.Must(label.NewStarlarkIdentifier("b")): model_starlark.NewAttr[object.LocalReference, metadata](
					model_starlark.NewIntAttrType[object.LocalReference, metadata](nil),
					/* defaultValue = */ nil,
					/* configurable = */ true,
				),
			},
			/* buildSetting = */ nil,
			/* cfg = */ nil,
			/* execGroups = */ nil,
			/* implementation = */ nil,
			/* initializer = */ nil,
			/* provides = */ nil,
			model_starlark_pb.Rule_Definition_NON_EXECUTABLE,
			/* subrules = */ nil,
		),
	)

	// Attributes are encoded in alphabetical order. Make "a" large
	// enough that encoding it creates objects, and let "b" fail.
	strs := make([]eval.Value, 0, 1000)
	for i := range cap(strs) {
		strs = append(strs, eval.String(fmt.Sprintf("element %d", i)))
	}
	_, err := eval.Call(thread, rule, eval.Args{Named: []eval.NamedArg{
		{Name: "name", Value: eval.String("t")},
		{Name: "a", Value: eval.NewList(strs)},
		{Name: "b", Value: eval.String("not an int")},
	}})
	require.ErrorContains(t, err, "invalid argument \"b\"")
	require.Equal(t, 0, objectManager.GetCurrentValidMetadataCount())
}

func TestRuleNeedsWorkspaceStatus(t *testing.T) {
	// Rules should only depend on the workspace status if they have
	// no explicit "needs", or if it contains "workspace_status".
	valueEncodingOptions := &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
		Context:                  t.Context(),
		ObjectCreators:           model_starlark.NewValueCreators[model_core.CreatedObjectTree](object.SHA256V1ReferenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
		ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, object.SHA256V1ReferenceFormat)),
	}
	for args, expected := range map[string]bool{
		"":                                 true,
		"needs = [], ":                     false,
		"needs = [\"workspace_status\"], ": true,
	} {
		thread := newTestThread(t)
		thread.SetLocal(model_starlark.LabelResolverKey, NewMockLabelResolver(gomock.NewController(t)))
		globals, err := execBzlFile(
			thread,
			util.Must(label.NewCanonicalLabel("@@rules+//:defs.bzl")),
			"def _impl(ctx):\n    pass\nRULE = rule("+args+"implementation = _impl)\n",
			nil,
		)
		require.NoError(t, err)
		identifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%RULE"))
		encodedRule, err := encodeValueView(globals["RULE"].(model_starlark.EncodableValue[object.LocalReference, model_core.CreatedObjectTree]).EncodeValue(newTestThread(t), &identifier, model_starlark.NewValueEncodingContext(valueEncodingOptions)))
		require.NoError(t, err)

		found := false
		for namedAttr := range encodedRule.Message.GetRule().GetDefinition().GetAttrs().Values() {
			if namedAttr.GetName() == "__workspace_status" {
				found = true
			}
		}
		require.Equal(t, expected, found, args)
	}
}
