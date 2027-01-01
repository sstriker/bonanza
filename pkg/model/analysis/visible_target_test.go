package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// newStructFields creates the fields of a provider instance. Keys need
// to be provided in alphabetical order.
func newStructFields(keys []string, values ...*model_starlark_pb.ValueBuilder) *model_starlark_pb.Struct_FieldsBuilder {
	elements := make([]*model_starlark_pb.ValueListBuilder, 0, len(values))
	for _, value := range values {
		elements = append(elements, (&model_starlark_pb.ValueListBuilder{}).SetLeaf(value.Build()))
	}
	return (&model_starlark_pb.Struct_FieldsBuilder{}).
		SetKeys(protorecord.BuildRepeatedString(keys...)).
		SetValues(protorecord.BuildAll(elements))
}

// newTestConfigurationReference returns a reference to a configuration
// in which the target platform is @@platforms+//host.
func newTestConfigurationReference(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_core_pb.DecodableReferenceView] {
	return attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]] {
		return (&list_pb.ListBuilder[model_starlark_pb.BuildSettingOverrideListView]{}).SetElements(protorecord.BuildAll([]*model_starlark_pb.BuildSettingOverrideListBuilder{
			(&model_starlark_pb.BuildSettingOverrideListBuilder{}).
				SetLeaf((&model_starlark_pb.BuildSettingOverrideBuilder{}).
					SetLabel("@@bazel_tools+//command_line_option:platforms").
					SetValue(labelListValue("@@platforms+//host").Build()).Build()),
		})).Build()
	})).Build()
}

// targetPlatformRecorder contains the methods of a mock's recorder
// that are needed to obtain the constraints of the target platform
// and constraint values.
type targetPlatformRecorder struct {
	getVisibleTargetValue  func(key any) *gomock.Call
	getTargetProviderValue func(key any) *gomock.Call
}

// expectConstraintValue adds expectations for obtaining the
// ConstraintValueInfo provider of a constraint_value() target, which
// is configured without a configuration.
func (r targetPlatformRecorder) expectConstraintValue(fromPackage, constraintSetting, constraintValue string) {
	r.expectConstraintValueAlias(fromPackage, constraintSetting, constraintValue, constraintValue)
}

// expectConstraintValueAlias is identical to expectConstraintValue(),
// except that the constraint_value() target is referenced through an
// alias() target.
func (r targetPlatformRecorder) expectConstraintValueAlias(fromPackage, constraintSetting, constraintValue, alias string) {
	r.getVisibleTargetValue(
		eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
			return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
				SetFromPackage(fromPackage).
				SetToLabel(alias)
		}),
	).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
		SetLabel(constraintValue))))
	r.getTargetProviderValue(
		eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
			return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
				SetTarget((&model_analysis_pb.TargetIdBuilder{}).
					SetLabel(constraintValue).Build()).
				SetProviderIdentifier("@@builtins_core+//:exports.bzl%ConstraintValueInfo")
		}),
	).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
		SetFields(newStructFields(
			[]string{"constraint", "label"},
			(&model_starlark_pb.ValueBuilder{}).SetStruct((&model_starlark_pb.StructBuilder{}).
				SetFields(newStructFields([]string{"label"}, labelValue(constraintSetting)).Build()).Build()),
			labelValue(constraintValue),
		).Build()))))
}

// expectTargetPlatform adds expectations for obtaining the
// PlatformInfo provider of the target platform, @@platforms+//host,
// which only has a constraint for the operating system.
func (r targetPlatformRecorder) expectTargetPlatform(targetOS string) {
	r.getVisibleTargetValue(
		eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
			return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
				SetFromPackage("@@bazel_tools+//command_line_option").
				SetToLabel("@@bazel_tools+//command_line_option:platforms").
				SetConfigurationReference(newTestConfigurationReference(patcher))
		}),
	).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
		SetLabel("@@platforms+//host"))))
	r.getTargetProviderValue(
		eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
			return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
				SetTarget((&model_analysis_pb.TargetIdBuilder{}).
					SetLabel("@@platforms+//host").
					SetVariant((&model_starlark_pb.TargetVariantBuilder{}).
						SetConfigurationReference(newTestConfigurationReference(patcher)).Build()).Build()).
				SetProviderIdentifier("@@builtins_core+//:exports.bzl%PlatformInfo")
		}),
	).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
		SetFields(newStructFields(
			[]string{"constraints"},
			(&model_starlark_pb.ValueBuilder{}).SetDict((&model_starlark_pb.DictBuilder{}).
				SetEntries(protorecord.BuildRepeatedMessage((&model_starlark_pb.Dict_EntryNodeBuilder{}).
					SetLeaf((&model_starlark_pb.Dict_EntryBuilder{}).
						SetKey(labelValue("@@platforms+//os:os").Build()).
						SetValue(labelValue(targetOS).Build()).Build()).Build())).Build()),
		).Build()))))
}

// expectEmptyTargetPlatform adds expectations for obtaining the
// PlatformInfo provider of the target platform of the empty
// configuration, which has no constraints.
func (r targetPlatformRecorder) expectEmptyTargetPlatform() {
	r.getVisibleTargetValue(
		eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
			return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
				SetFromPackage("@@bazel_tools+//command_line_option").
				SetToLabel("@@bazel_tools+//command_line_option:platforms")
		}),
	).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
		SetLabel("@@bazel_tools+//command_line_option:empty_platform"))))
	r.getTargetProviderValue(
		eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
			return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
				SetTarget((&model_analysis_pb.TargetIdBuilder{}).
					SetLabel("@@bazel_tools+//command_line_option:empty_platform").Build()).
				SetProviderIdentifier("@@builtins_core+//:exports.bzl%PlatformInfo")
		}),
	).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
		SetFields(newStructFields(
			[]string{"constraints"},
			(&model_starlark_pb.ValueBuilder{}).SetDict((&model_starlark_pb.DictBuilder{}).Build()),
		).Build()))))
}

func TestVisibleTarget(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const (
		aliasLabel  = "@@main+//foo:alias"
		actualLabel = "@@main+//foo:actual"
		linux       = "@@platforms+//os:linux"
		windows     = "@@platforms+//os:windows"
		osSetting   = "@@platforms+//os:os"
	)

	newEnvironment := func() (*MockVisibleTargetEnvironmentForTesting, targetPlatformRecorder) {
		e := NewMockVisibleTargetEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		// The configuration is forwarded to other functions.
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).AnyTimes()
		return e, targetPlatformRecorder{
			getVisibleTargetValue:  e.EXPECT().GetVisibleTargetValue,
			getTargetProviderValue: e.EXPECT().GetTargetProviderValue,
		}
	}
	// expectAlias adds an expectation for obtaining the definition
	// of the alias, which is placed in the same package as the
	// target to which it refers.
	expectAlias := func(e *MockVisibleTargetEnvironmentForTesting, targetCompatibleWith ...*model_starlark_pb.Select_GroupBuilder) {
		alias := (&model_starlark_pb.AliasBuilder{}).
			SetActual(valueSelectGroup(labelValue(actualLabel)).Build())
		if len(targetCompatibleWith) > 0 {
			alias.SetTargetCompatibleWith(protorecord.BuildAll(targetCompatibleWith))
		}
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel(aliasLabel)),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetAlias(alias.Build()).Build()))))
	}
	// expectActual adds an expectation for expanding the actual
	// target of the alias.
	expectActual := func(e *MockVisibleTargetEnvironmentForTesting, withConfiguration, permitAliasNoMatch bool, value *model_analysis_pb.VisibleTarget_ValueBuilder) {
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				key := (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage("@@main+//foo").
					SetToLabel(actualLabel).
					SetPermitAliasNoMatch(permitAliasNoMatch)
				if withConfiguration {
					key.SetConfigurationReference(newTestConfigurationReference(patcher))
				}
				return key
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](value)))
	}
	compute := func(e *MockVisibleTargetEnvironmentForTesting, withConfiguration, permitAliasNoMatch bool) (model_core.PatchedMessage[*model_analysis_pb.VisibleTarget_ValueBuilder, model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeVisibleTargetValue(
			ctx,
			newBuilderView[model_analysis_pb.VisibleTarget_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				key := (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage("@@main+//foo").
					SetToLabel(aliasLabel).
					SetPermitAliasNoMatch(permitAliasNoMatch)
				if withConfiguration {
					key.SetConfigurationReference(newTestConfigurationReference(patcher))
				}
				return key
			}),
			e,
		)
	}

	t.Run("AliasWithoutTargetCompatibleWith", func(t *testing.T) {
		// Aliases without target_compatible_with should not
		// cause the target platform or any constraint values
		// to be requested.
		e, _ := newEnvironment()
		expectAlias(e)
		expectActual(e, true, false, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(actualLabel))

		value, err := compute(e, true, false)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(actualLabel), value.Message)
	})

	t.Run("CompatibleAlias", func(t *testing.T) {
		e, r := newEnvironment()
		expectAlias(e, valueSelectGroup(labelListValue(linux)))
		r.expectConstraintValue("@@main+//foo", osSetting, linux)
		r.expectTargetPlatform(linux)
		expectActual(e, true, false, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(actualLabel))

		value, err := compute(e, true, false)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(actualLabel), value.Message)
	})

	t.Run("IncompatibleAlias", func(t *testing.T) {
		// Like Bazel, the actual target should not be
		// expanded if the alias is incompatible.
		e, r := newEnvironment()
		expectAlias(e, valueSelectGroup(labelListValue(windows)))
		r.expectConstraintValue("@@main+//foo", osSetting, windows)
		r.expectTargetPlatform(linux)

		_, err := compute(e, true, false)
		require.EqualError(t, err, "alias \"@@main+//foo:alias\" is incompatible with the target platform, as the target platform does not satisfy its target_compatible_with")
	})

	t.Run("IncompatibleAliasPermitNoMatch", func(t *testing.T) {
		// Callers that ignore aliases without a matching
		// select() condition should ignore incompatible
		// aliases as well.
		e, r := newEnvironment()
		expectAlias(e, valueSelectGroup(labelListValue(windows)))
		r.expectConstraintValue("@@main+//foo", osSetting, windows)
		r.expectTargetPlatform(linux)

		value, err := compute(e, true, true)
		require.NoError(t, err)
		requireEqualBuilders(t, &model_analysis_pb.VisibleTarget_ValueBuilder{}, value.Message)
	})

	t.Run("AliasChain", func(t *testing.T) {
		// If the actual target is an alias as well, it should
		// be expanded in the same configuration, so that its
		// own target_compatible_with is checked as well.
		e, r := newEnvironment()
		expectAlias(e, valueSelectGroup(labelListValue(linux)))
		r.expectConstraintValue("@@main+//foo", osSetting, linux)
		r.expectTargetPlatform(linux)
		expectActual(e, true, false, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel("@@main+//foo:final"))

		value, err := compute(e, true, false)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel("@@main+//foo:final"), value.Message)
	})

	t.Run("SelectInTargetCompatibleWith", func(t *testing.T) {
		// target_compatible_with is configurable. A common
		// pattern is to only make a target compatible with
		// platforms matching a config_setting().
		targetCompatibleWith := (&model_starlark_pb.Select_GroupBuilder{}).
			SetConditions(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_ConditionBuilder{}).
				SetConditionIdentifier("@@main+//foo:is_linux").
				SetValue(labelListValue().Build()).Build())).
			SetNoMatchValue(labelListValue("@@platforms+//:incompatible").Build())
		expectSelect := func(e *MockVisibleTargetEnvironmentForTesting, conditionIndices ...uint32) {
			e.EXPECT().GetSelectValue(
				eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.Select_KeyBuilder {
					return (&model_analysis_pb.Select_KeyBuilder{}).
						SetConditionIdentifiers(protorecord.BuildRepeatedString("@@main+//foo:is_linux")).
						SetConfigurationReference(newTestConfigurationReference(patcher)).
						SetFromPackage("@@main+//foo")
				}),
			).Return(testMessageBuilderView[model_analysis_pb.Select_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Select_ValueBuilder{}).
				SetConditionIndices(protorecord.BuildRepeatedInt(conditionIndices...)))))
		}

		t.Run("Matching", func(t *testing.T) {
			// The resulting list is empty, meaning there
			// is nothing to check.
			e, _ := newEnvironment()
			expectAlias(e, targetCompatibleWith)
			expectSelect(e, 0)
			expectActual(e, true, false, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(actualLabel))

			value, err := compute(e, true, false)
			require.NoError(t, err)
			requireEqualBuilders(t, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(actualLabel), value.Message)
		})

		t.Run("NotMatching", func(t *testing.T) {
			e, r := newEnvironment()
			expectAlias(e, targetCompatibleWith)
			expectSelect(e)
			r.expectConstraintValue("@@main+//foo", "@@platforms+//:incompatible_setting", "@@platforms+//:incompatible")
			r.expectTargetPlatform(linux)

			_, err := compute(e, true, false)
			require.EqualError(t, err, "alias \"@@main+//foo:alias\" is incompatible with the target platform, as the target platform does not satisfy its target_compatible_with")
		})
	})

	t.Run("EmptyConfiguration", func(t *testing.T) {
		// If no configuration is provided, the empty
		// configuration is used. Its target platform has no
		// constraints, so aliases requiring a constraint
		// should be incompatible.
		t.Run("Incompatible", func(t *testing.T) {
			e, r := newEnvironment()
			expectAlias(e, valueSelectGroup(labelListValue(linux)))
			r.expectConstraintValue("@@main+//foo", osSetting, linux)
			r.expectEmptyTargetPlatform()

			_, err := compute(e, false, false)
			require.EqualError(t, err, "alias \"@@main+//foo:alias\" is incompatible with the target platform, as the target platform does not satisfy its target_compatible_with")
		})

		t.Run("IncompatiblePermitNoMatch", func(t *testing.T) {
			e, r := newEnvironment()
			expectAlias(e, valueSelectGroup(labelListValue(linux)))
			r.expectConstraintValue("@@main+//foo", osSetting, linux)
			r.expectEmptyTargetPlatform()

			value, err := compute(e, false, true)
			require.NoError(t, err)
			requireEqualBuilders(t, &model_analysis_pb.VisibleTarget_ValueBuilder{}, value.Message)
		})

		t.Run("Compatible", func(t *testing.T) {
			// target_compatible_with may evaluate to an
			// empty list in the empty configuration.
			e, _ := newEnvironment()
			expectAlias(e, valueSelectGroup(labelListValue()))
			expectActual(e, false, false, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(actualLabel))

			value, err := compute(e, false, false)
			require.NoError(t, err)
			requireEqualBuilders(t, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(actualLabel), value.Message)
		})
	})
}

func TestVisibleTargetCheckVisibility(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const (
		privateLabel       = "@@main+//bar:private"
		checkVisibilityStr = "@@bazel_tools+//command_line_option:check_visibility"
	)

	// newConfigurationReference returns a reference to a
	// configuration in which --check_visibility is set to the
	// provided value.
	newConfigurationReference := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], checkVisibility bool) protorecord.Built[model_core_pb.DecodableReferenceView] {
		return attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]] {
			return (&list_pb.ListBuilder[model_starlark_pb.BuildSettingOverrideListView]{}).SetElements(protorecord.BuildAll([]*model_starlark_pb.BuildSettingOverrideListBuilder{
				(&model_starlark_pb.BuildSettingOverrideListBuilder{}).
					SetLeaf((&model_starlark_pb.BuildSettingOverrideBuilder{}).
						SetLabel(checkVisibilityStr).
						SetValue((&model_starlark_pb.ValueBuilder{}).SetBool(checkVisibility).Build()).Build()),
			})).Build()
		})).Build()
	}
	// newEnvironment returns an environment in which
	// @@main+//bar:private is a rule target that is only visible
	// from within its own package.
	newEnvironment := func() *MockVisibleTargetEnvironmentForTesting {
		e := NewMockVisibleTargetEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).AnyTimes()
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel(privateLabel)),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetInheritableAttrs((&model_starlark_pb.InheritableAttrsBuilder{}).
						SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).
							SetTree((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).Build()).Build()).Build()).Build()).Build()))))
		return e
	}
	compute := func(e *MockVisibleTargetEnvironmentForTesting, fromPackage string, configurationReference func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_core_pb.DecodableReferenceView]) (model_core.PatchedMessage[*model_analysis_pb.VisibleTarget_ValueBuilder, model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeVisibleTargetValue(
			ctx,
			newBuilderView[model_analysis_pb.VisibleTarget_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				key := (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage(fromPackage).
					SetToLabel(privateLabel)
				if configurationReference != nil {
					key.SetConfigurationReference(configurationReference(patcher))
				}
				return key
			}),
			e,
		)
	}

	t.Run("SamePackage", func(t *testing.T) {
		// Access from within the same package is always
		// permitted, meaning --check_visibility is not
		// consulted.
		e := newEnvironment()

		value, err := compute(e, "@@main+//bar", nil)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(privateLabel), value.Message)
	})

	t.Run("DefaultValue", func(t *testing.T) {
		// If --check_visibility is not set, its default value
		// should be obtained through BuildSettingValue.
		e := newEnvironment()
		e.EXPECT().GetBuildSettingValueValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSettingValue_KeyBuilder {
				return (&model_analysis_pb.BuildSettingValue_KeyBuilder{}).
					SetFromPackage("@@bazel_tools+//command_line_option").
					SetLabel(checkVisibilityStr)
			}),
		).Return(testMessageBuilderView[model_analysis_pb.BuildSettingValue_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.BuildSettingValue_ValueBuilder{}).
			SetValue((&model_starlark_pb.ValueBuilder{}).SetBool(true).Build()))))

		_, err := compute(e, "@@main+//foo", nil)
		require.EqualError(t, err, "target \"@@main+//bar:private\" is not visible from package \"@@main+//foo\"")
	})

	t.Run("Enabled", func(t *testing.T) {
		e := newEnvironment()
		configurationReference := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_core_pb.DecodableReferenceView] {
			return newConfigurationReference(patcher, true)
		}

		_, err := compute(e, "@@main+//foo", configurationReference)
		require.EqualError(t, err, "target \"@@main+//bar:private\" is not visible from package \"@@main+//foo\"")
	})

	t.Run("Disabled", func(t *testing.T) {
		// --nocheck_visibility should permit access to targets
		// that are not visible.
		e := newEnvironment()
		configurationReference := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_core_pb.DecodableReferenceView] {
			return newConfigurationReference(patcher, false)
		}

		value, err := compute(e, "@@main+//foo", configurationReference)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(privateLabel), value.Message)
	})
}
