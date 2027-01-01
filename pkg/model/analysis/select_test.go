package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestSelect(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const (
		fromPackage        = "@@main+//foo"
		configSettingLabel = "@@main+//settings:is_enabled"
		flagLabel          = "@@main+//settings:flag"
	)

	// newConfigurationReference returns a reference to a
	// configuration in which the flag is set to "auto".
	newConfigurationReference := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_core_pb.DecodableReferenceView] {
		return attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]] {
			return (&list_pb.ListBuilder[model_starlark_pb.BuildSettingOverrideListView]{}).SetElements(protorecord.BuildAll([]*model_starlark_pb.BuildSettingOverrideListBuilder{
				(&model_starlark_pb.BuildSettingOverrideListBuilder{}).
					SetLeaf((&model_starlark_pb.BuildSettingOverrideBuilder{}).
						SetLabel(flagLabel).
						SetValue(stringValue("auto").Build()).Build()),
			})).Build()
		})).Build()
	}

	// evaluate a select() having a single condition that requires
	// the flag to have a given value. The flag is a build setting
	// written in Starlark whose value is "auto", either because it
	// is the default or because the configuration overrides it.
	evaluate := func(t *testing.T, withOverride bool, expectedValue string, featureFlagInfo *model_analysis_pb.TargetProvider_ValueBuilder) model_core.PatchedMessage[*model_analysis_pb.Select_ValueBuilder, model_core.CreatedObjectTree] {
		e := NewMockSelectEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(bct.newFileReader(), true).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).AnyTimes()

		// Expand the labels of the condition and the flag.
		expectVisibleTarget := func(fromPackage, toLabel string, stopAtLabelSetting bool) {
			e.EXPECT().GetVisibleTargetValue(
				eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
					key := (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
						SetFromPackage(fromPackage).
						SetToLabel(toLabel).
						SetStopAtLabelSetting(stopAtLabelSetting)
					if withOverride {
						key.SetConfigurationReference(newConfigurationReference(patcher))
					}
					return key
				}),
			).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
				SetLabel(toLabel))))
		}
		expectVisibleTarget("@@main+//settings", configSettingLabel, false)
		expectVisibleTarget(fromPackage, configSettingLabel, false)
		expectVisibleTarget("@@main+//settings", flagLabel, true)

		// Obtain ConfigSettingInfo of the condition, and
		// FeatureFlagInfo of the flag.
		expectTargetProvider := func(label, providerIdentifier string, value *model_analysis_pb.TargetProvider_ValueBuilder) {
			e.EXPECT().GetTargetProviderValue(
				eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
					target := (&model_analysis_pb.TargetIdBuilder{}).SetLabel(label)
					if withOverride {
						target.SetVariant((&model_starlark_pb.TargetVariantBuilder{}).
							SetConfigurationReference(newConfigurationReference(patcher)).Build())
					}
					return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
						SetTarget(target.Build()).
						SetProviderIdentifier(providerIdentifier)
				}),
			).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](value)))
		}
		expectTargetProvider(
			configSettingLabel,
			"@@builtins_core+//:exports.bzl%ConfigSettingInfo",
			(&model_analysis_pb.TargetProvider_ValueBuilder{}).
				SetFields(newStructFields(
					[]string{"constraints", "flag_values"},
					(&model_starlark_pb.ValueBuilder{}).SetDict((&model_starlark_pb.DictBuilder{}).Build()),
					(&model_starlark_pb.ValueBuilder{}).SetDict((&model_starlark_pb.DictBuilder{}).
						SetEntries(protorecord.BuildRepeatedMessage((&model_starlark_pb.Dict_EntryNodeBuilder{}).
							SetLeaf((&model_starlark_pb.Dict_EntryBuilder{}).
								SetKey(labelValue(flagLabel).Build()).
								SetValue(stringValue(expectedValue).Build()).Build()).Build())).Build()),
				).Build()),
		)
		expectTargetProvider(flagLabel, "@@builtins_core+//:exports.bzl%FeatureFlagInfo", featureFlagInfo)

		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel(flagLabel)),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetBuildSetting((&model_starlark_pb.RuleTarget_BuildSettingBuilder{}).
						SetDefault(stringValue("auto").Build()).Build()).Build()).Build()))))

		// If the configuration doesn't override the flag, its
		// raw value is obtained through BuildSettingValue.
		if !withOverride {
			e.EXPECT().GetBuildSettingValueValue(
				eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSettingValue_KeyBuilder {
					return (&model_analysis_pb.BuildSettingValue_KeyBuilder{}).
						SetFromPackage("@@main+//settings").
						SetLabel(flagLabel)
				}),
			).Return(testMessageBuilderView[model_analysis_pb.BuildSettingValue_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.BuildSettingValue_ValueBuilder{}).
				SetValue(stringValue("auto").Build())))).AnyTimes()
		}

		value, err := bct.computer.ComputeSelectValue(
			ctx,
			newBuilderView[model_analysis_pb.Select_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.Select_KeyBuilder {
				key := (&model_analysis_pb.Select_KeyBuilder{}).
					SetConditionIdentifiers(protorecord.BuildRepeatedString(configSettingLabel)).
					SetFromPackage(fromPackage)
				if withOverride {
					key.SetConfigurationReference(newConfigurationReference(patcher))
				}
				return key
			}),
			e,
		)
		require.NoError(t, err)
		return value
	}
	matching := (&model_analysis_pb.Select_ValueBuilder{}).
		SetConditionIndices(protorecord.BuildRepeatedInt[uint32](0))
	notMatching := &model_analysis_pb.Select_ValueBuilder{}

	for name, withOverride := range map[string]bool{
		"Default":  false,
		"Override": true,
	} {
		t.Run(name, func(t *testing.T) {
			t.Run("FeatureFlagInfo", func(t *testing.T) {
				// If the rule of the build setting
				// returns FeatureFlagInfo, its value
				// should be used instead of the one
				// stored in the configuration.
				newFeatureFlagInfo := func() *model_analysis_pb.TargetProvider_ValueBuilder {
					return (&model_analysis_pb.TargetProvider_ValueBuilder{}).
						SetFields(newStructFields([]string{"value"}, stringValue("enabled")).Build())
				}
				requireEqualBuilders(t, matching, evaluate(t, withOverride, "enabled", newFeatureFlagInfo()).Message)
				requireEqualBuilders(t, notMatching, evaluate(t, withOverride, "auto", newFeatureFlagInfo()).Message)
			})

			t.Run("NoFeatureFlagInfo", func(t *testing.T) {
				// Most build settings don't return
				// FeatureFlagInfo. The value should be
				// used as is.
				requireEqualBuilders(t, matching, evaluate(t, withOverride, "auto", &model_analysis_pb.TargetProvider_ValueBuilder{}).Message)
				requireEqualBuilders(t, notMatching, evaluate(t, withOverride, "enabled", &model_analysis_pb.TargetProvider_ValueBuilder{}).Message)
			})
		})
	}
}

func TestSelectConditionVisibility(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const (
		fromPackage        = "@@main+//foo"
		aliasLabel         = "@@main+//settings:alias"
		configSettingLabel = "@@other+//:config_setting"
	)

	newEnvironment := func() *MockSelectEnvironmentForTesting {
		e := NewMockSelectEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(bct.newFileReader(), true).AnyTimes()
		return e
	}
	// Aliases should be expanded from within the package containing
	// the condition, so that the visibility of the condition itself
	// is ignored.
	expectAlias := func(e *MockSelectEnvironmentForTesting, value *model_analysis_pb.VisibleTarget_ValueBuilder) {
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage("@@main+//settings").
					SetToLabel(aliasLabel)
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](value)))
	}
	// The target to which the condition refers should be visible
	// from the package containing the select().
	configSettingKey := eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
		return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
			SetFromPackage(fromPackage).
			SetToLabel(configSettingLabel)
	})
	compute := func(e *MockSelectEnvironmentForTesting, conditionIdentifier string) (model_core.PatchedMessage[*model_analysis_pb.Select_ValueBuilder, model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeSelectValue(
			ctx,
			newBuilderView[model_analysis_pb.Select_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.Select_KeyBuilder {
				return (&model_analysis_pb.Select_KeyBuilder{}).
					SetConditionIdentifiers(protorecord.BuildRepeatedString(conditionIdentifier)).
					SetFromPackage(fromPackage)
			}),
			e,
		)
	}

	t.Run("Visible", func(t *testing.T) {
		e := newEnvironment()
		expectAlias(e, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(configSettingLabel))
		e.EXPECT().GetVisibleTargetValue(configSettingKey).
			Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
				SetLabel(configSettingLabel))))
		e.EXPECT().GetTargetProviderValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
				return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
					SetTarget((&model_analysis_pb.TargetIdBuilder{}).SetLabel(configSettingLabel).Build()).
					SetProviderIdentifier("@@builtins_core+//:exports.bzl%ConfigSettingInfo")
			}),
		).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
			SetFields(newStructFields(
				[]string{"constraints", "flag_values"},
				(&model_starlark_pb.ValueBuilder{}).SetDict((&model_starlark_pb.DictBuilder{}).Build()),
				(&model_starlark_pb.ValueBuilder{}).SetDict((&model_starlark_pb.DictBuilder{}).Build()),
			).Build()))))

		value, err := compute(e, aliasLabel)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.Select_ValueBuilder{}).
			SetConditionIndices(protorecord.BuildRepeatedInt[uint32](0)), value.Message)
	})

	t.Run("MissingConfigSetting", func(t *testing.T) {
		// If the config_setting() is not visible, VisibleTarget
		// fails to evaluate. Its providers should not be
		// accessed, even if the alias is allowed to do so.
		e := newEnvironment()
		expectAlias(e, (&model_analysis_pb.VisibleTarget_ValueBuilder{}).SetLabel(configSettingLabel))
		e.EXPECT().GetVisibleTargetValue(configSettingKey).
			Return(model_core.Message[model_analysis_pb.VisibleTarget_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e, aliasLabel)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("None", func(t *testing.T) {
		// Aliases and label settings may be set to None.
		e := newEnvironment()
		expectAlias(e, &model_analysis_pb.VisibleTarget_ValueBuilder{})

		_, err := compute(e, aliasLabel)
		require.EqualError(t, err, "failed to obtain ConfigSettingInfo provider of target \"@@main+//settings:alias\": condition does not refer to a target")
	})

	t.Run("UnknownRepo", func(t *testing.T) {
		_, err := compute(newEnvironment(), "@@[unknown repo 'x' requested from main+]//:y")
		require.EqualError(t, err, "failed to obtain ConfigSettingInfo provider of target \"@@[unknown repo 'x' requested from main+]//:y\": unknown repo 'x' requested from main+")
	})
}
