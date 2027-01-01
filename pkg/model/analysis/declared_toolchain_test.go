package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestDeclaredToolchain(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const toolchainRule = "@@builtins_core+//:exports.bzl%toolchain"
	newEnvironment := func(visibleLabel string) *MockDeclaredToolchainEnvironmentForTesting {
		e := NewMockDeclaredToolchainEnvironmentForTesting(ctrl)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage("@@rules+//toolchains").
					SetToLabel("@@rules+//toolchains:linux").
					SetPermitAliasNoMatch(true)
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
			SetLabel(visibleLabel))))
		return e
	}
	expectTarget := func(e *MockDeclaredToolchainEnvironmentForTesting, ruleIdentifier string) {
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel("@@rules+//impl:linux")),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier(ruleIdentifier).Build()).Build()))))
	}
	expectTargetProvider := func(e *MockDeclaredToolchainEnvironmentForTesting, value model_core.Message[model_analysis_pb.TargetProvider_ValueView, model_core.CreatedObjectTree]) {
		e.EXPECT().GetTargetProviderValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
				return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
					SetTarget((&model_analysis_pb.TargetIdBuilder{}).
						SetLabel("@@rules+//impl:linux").Build()).
					SetProviderIdentifier("@@builtins_core+//:exports.bzl%DeclaredToolchainInfo")
			}),
		).Return(value)
	}
	newLabel := func(l string) protorecord.Built[model_starlark_pb.ValueView] {
		return (&model_starlark_pb.ValueBuilder{}).SetLabel(l).Build()
	}
	newListElement := func(value protorecord.Built[model_starlark_pb.ValueView]) protorecord.Built[model_starlark_pb.ValueListView] {
		return (&model_starlark_pb.ValueListBuilder{}).SetLeaf(value).Build()
	}
	compute := func(e *MockDeclaredToolchainEnvironmentForTesting) (model_core.PatchedMessage[*model_analysis_pb.DeclaredToolchain_ValueBuilder, model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeDeclaredToolchainValue(
			ctx,
			testBuilderView[model_analysis_pb.DeclaredToolchain_KeyView]((&model_analysis_pb.DeclaredToolchain_KeyBuilder{}).
				SetLabel("@@rules+//toolchains:linux")),
			e,
		)
	}

	t.Run("AliasNoMatch", func(t *testing.T) {
		// Aliases for which none of the conditions match should
		// yield an empty value, so that they are ignored.
		value, err := compute(newEnvironment(""))
		require.NoError(t, err)
		requireEqualBuilders(t, &model_analysis_pb.DeclaredToolchain_ValueBuilder{}, value.Message)
	})

	t.Run("NotAToolchain", func(t *testing.T) {
		e := newEnvironment("@@rules+//impl:linux")
		expectTarget(e, "@@rules+//:defs.bzl%my_rule")

		_, err := compute(e)
		require.EqualError(t, err, "toolchain \"@@rules+//impl:linux\" is not a toolchain() target")
	})

	t.Run("MissingProvider", func(t *testing.T) {
		e := newEnvironment("@@rules+//impl:linux")
		expectTarget(e, toolchainRule)
		expectTargetProvider(e, model_core.Message[model_analysis_pb.TargetProvider_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e)
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
	})

	t.Run("MalformedConstraintSetting", func(t *testing.T) {
		// Failures to read the properties of constraint settings
		// should be propagated. Ignoring them would cause the
		// toolchain to be treated as if it has no constraints.
		e := newEnvironment("@@rules+//impl:linux")
		expectTarget(e, toolchainRule)
		expectTargetProvider(e, testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
			SetFields((&model_starlark_pb.Struct_FieldsBuilder{}).
				SetKeys(protorecord.BuildRepeatedString("exec_compatible_with", "toolchain", "toolchain_type")).
				SetValues(protorecord.BuildRepeatedMessage(
					newListElement((&model_starlark_pb.ValueBuilder{}).
						SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).
							SetElements(protorecord.BuildRepeatedMessage(
								newListElement(newLabel("@@platforms//os:linux")),
							)).Build()).Build()),
					newListElement(newLabel("@@sdk+//:toolchain")),
					newListElement(newLabel("@@rules+//:type")),
				)).Build()))))
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage("@@rules+//impl").
					SetToLabel("@@platforms//os:linux")
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
			SetLabel("@@platforms//os:linux"))))
		e.EXPECT().GetTargetProviderValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
				return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
					SetTarget((&model_analysis_pb.TargetIdBuilder{}).
						SetLabel("@@platforms//os:linux").Build()).
					SetProviderIdentifier("@@builtins_core+//:exports.bzl%ConstraintValueInfo")
			}),
		).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
			SetFields((&model_starlark_pb.Struct_FieldsBuilder{}).
				SetKeys(protorecord.BuildRepeatedString("constraint")).
				SetValues(protorecord.BuildRepeatedMessage(
					newListElement((&model_starlark_pb.ValueBuilder{}).
						SetStruct((&model_starlark_pb.StructBuilder{}).
							SetFields((&model_starlark_pb.Struct_FieldsBuilder{}).
								SetValues(protorecord.BuildRepeatedMessage(
									newListElement(newLabel("@@platforms//os:os")),
								)).Build()).Build()).Build()),
				)).Build()))))

		_, err := compute(e)
		require.EqualError(t, err, "struct has fewer keys than values")
	})

	t.Run("Success", func(t *testing.T) {
		// Aliases should be expanded, and target settings should
		// be sorted and deduplicated. The same constraint value
		// may be provided both directly and through an alias.
		e := newEnvironment("@@rules+//impl:linux")
		expectTarget(e, toolchainRule)
		expectTargetProvider(e, testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
			SetFields((&model_starlark_pb.Struct_FieldsBuilder{}).
				SetKeys(protorecord.BuildRepeatedString("exec_compatible_with", "target_settings", "toolchain", "toolchain_type", "use_target_platform_constraints")).
				SetValues(protorecord.BuildRepeatedMessage(
					newListElement((&model_starlark_pb.ValueBuilder{}).
						SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).
							SetElements(protorecord.BuildRepeatedMessage(
								newListElement(newLabel("@@rules+//:linux")),
								newListElement(newLabel("@@platforms//os:linux")),
							)).Build()).Build()),
					newListElement((&model_starlark_pb.ValueBuilder{}).
						SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).
							SetElements(protorecord.BuildRepeatedMessage(
								newListElement(newLabel("@@rules+//:b")),
								newListElement(newLabel("@@rules+//:a")),
								newListElement(newLabel("@@rules+//:b")),
							)).Build()).Build()),
					newListElement(newLabel("@@sdk+//:toolchain")),
					newListElement(newLabel("@@rules+//:type")),
					newListElement((&model_starlark_pb.ValueBuilder{}).SetBool(false).Build()),
				)).Build()))))
		r := targetPlatformRecorder{
			getVisibleTargetValue:  func(key any) *gomock.Call { return e.EXPECT().GetVisibleTargetValue(key) },
			getTargetProviderValue: func(key any) *gomock.Call { return e.EXPECT().GetTargetProviderValue(key) },
		}
		r.expectConstraintValueAlias("@@rules+//impl", "@@platforms//os:os", "@@platforms//os:linux", "@@rules+//:linux")
		r.expectConstraintValue("@@rules+//impl", "@@platforms//os:os", "@@platforms//os:linux")

		value, err := compute(e)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.DeclaredToolchain_ValueBuilder{}).
			SetToolchainType("@@rules+//:type").
			SetToolchain((&model_analysis_pb.RegisteredToolchainBuilder{}).
				SetCompatibleWith((&model_analysis_pb.RegisteredToolchain_CompatibleWithBuilder{}).
					SetExec(protorecord.BuildRepeatedMessage((&model_analysis_pb.ConstraintBuilder{}).
						SetSetting("@@platforms//os:os").
						SetValue("@@platforms//os:linux").Build())).Build()).
				SetTargetSettings(protorecord.BuildRepeatedString("@@rules+//:a", "@@rules+//:b")).
				SetToolchain("@@sdk+//:toolchain").Build()), value.Message)
	})
}
