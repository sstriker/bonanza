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

func TestBuildSettingValue(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const (
		fromPackage = "@@main+//foo"
		aliasLabel  = "@@main+//bar:alias"
		actualLabel = "@@main+//bar:actual"
	)

	// newConfigurationReference returns a reference to a
	// configuration in which the provided build setting is set to
	// "overridden".
	newConfigurationReference := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], overrideLabel string) protorecord.Built[model_core_pb.DecodableReferenceView] {
		return attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]] {
			return (&list_pb.ListBuilder[model_starlark_pb.BuildSettingOverrideListView]{}).SetElements(protorecord.BuildAll([]*model_starlark_pb.BuildSettingOverrideListBuilder{
				(&model_starlark_pb.BuildSettingOverrideListBuilder{}).
					SetLeaf((&model_starlark_pb.BuildSettingOverrideBuilder{}).
						SetLabel(overrideLabel).
						SetValue(stringValue("overridden").Build()).Build()),
			})).Build()
		})).Build()
	}
	// newEnvironment returns an environment in which
	// @@main+//bar:alias is an alias of @@main+//bar:actual.
	newEnvironment := func(overrideLabel string) *MockBuildSettingValueEnvironmentForTesting {
		e := NewMockBuildSettingValueEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).AnyTimes()
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage(fromPackage).
					SetToLabel(aliasLabel).
					SetStopAtLabelSetting(true).
					SetConfigurationReference(newConfigurationReference(patcher, overrideLabel))
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
			SetLabel(actualLabel))))
		return e
	}
	expectTarget := func(e *MockBuildSettingValueEnvironmentForTesting, definition *model_starlark_pb.Target_DefinitionBuilder) {
		e.EXPECT().GetTargetValue(
			eqKey((&model_analysis_pb.Target_KeyBuilder{}).SetLabel(actualLabel)),
		).Return(testMessageBuilderView[model_analysis_pb.Target_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition(definition.Build()))))
	}
	expectFeatureFlagInfo := func(e *MockBuildSettingValueEnvironmentForTesting, overrideLabel string, value *model_analysis_pb.TargetProvider_ValueBuilder) {
		e.EXPECT().GetTargetProviderValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
				return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
					SetLabel(actualLabel).
					SetProviderIdentifier("@@builtins_core+//:exports.bzl%FeatureFlagInfo").
					SetVariant((&model_starlark_pb.TargetVariantBuilder{}).
						SetConfigurationReference(newConfigurationReference(patcher, overrideLabel)).Build())
			}),
		).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](value)))
	}
	compute := func(e *MockBuildSettingValueEnvironmentForTesting, overrideLabel string) (model_core.PatchedMessage[*model_analysis_pb.BuildSettingValue_ValueBuilder, model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeBuildSettingValueValue(
			ctx,
			newBuilderView[model_analysis_pb.BuildSettingValue_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSettingValue_KeyBuilder {
				return (&model_analysis_pb.BuildSettingValue_KeyBuilder{}).
					SetFromPackage(fromPackage).
					SetLabel(aliasLabel).
					SetConfigurationReference(newConfigurationReference(patcher, overrideLabel))
			}),
			e,
		)
	}

	const unrelatedLabel = "@@main+//bar:unrelated"

	t.Run("Override", func(t *testing.T) {
		// Overrides should be looked up using the label that is
		// obtained after expanding aliases. There is no need to
		// load the definition of the build setting.
		e := newEnvironment(actualLabel)

		value, err := compute(e, actualLabel)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.BuildSettingValue_ValueBuilder{}).SetValue(stringValue("overridden").Build()), value.Message)
	})

	t.Run("StarlarkDefault", func(t *testing.T) {
		e := newEnvironment(unrelatedLabel)
		expectTarget(e, (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetBuildSetting((&model_starlark_pb.RuleTarget_BuildSettingBuilder{}).
					SetDefault(stringValue("default").Build()).Build()).Build()))

		value, err := compute(e, unrelatedLabel)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.BuildSettingValue_ValueBuilder{}).SetValue(stringValue("default").Build()), value.Message)
	})

	t.Run("LabelSettingDefault", func(t *testing.T) {
		e := newEnvironment(unrelatedLabel)
		expectTarget(e, (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetLabelSetting((&model_starlark_pb.LabelSettingBuilder{}).
				SetBuildSettingDefault("@@main+//bar:default").Build()))

		value, err := compute(e, unrelatedLabel)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.BuildSettingValue_ValueBuilder{}).SetValue(labelValue("@@main+//bar:default").Build()), value.Message)
	})

	t.Run("LabelSettingSingletonListDefault", func(t *testing.T) {
		e := newEnvironment(unrelatedLabel)
		expectTarget(e, (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetLabelSetting((&model_starlark_pb.LabelSettingBuilder{}).
				SetBuildSettingDefault("@@main+//bar:default").
				SetSingletonList(true).Build()))

		value, err := compute(e, unrelatedLabel)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.BuildSettingValue_ValueBuilder{}).SetValue(labelListValue("@@main+//bar:default").Build()), value.Message)
	})

	t.Run("FeatureFlagInfo", func(t *testing.T) {
		// Rule targets that are not build settings may provide
		// a value through FeatureFlagInfo.
		e := newEnvironment(unrelatedLabel)
		expectTarget(e, (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).Build()))
		expectFeatureFlagInfo(e, unrelatedLabel, (&model_analysis_pb.TargetProvider_ValueBuilder{}).
			SetFields(newStructFields([]string{"value"}, stringValue("flag")).Build()))

		value, err := compute(e, unrelatedLabel)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.BuildSettingValue_ValueBuilder{}).SetValue(stringValue("flag").Build()), value.Message)
	})

	t.Run("NotABuildSetting", func(t *testing.T) {
		e := newEnvironment(unrelatedLabel)
		expectTarget(e, (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@main+//bar:rules.bzl%my_rule").Build()))
		expectFeatureFlagInfo(e, unrelatedLabel, &model_analysis_pb.TargetProvider_ValueBuilder{})

		_, err := compute(e, unrelatedLabel)
		require.EqualError(t, err, "rule \"@@main+//bar:rules.bzl%my_rule\" used by build setting \"@@main+//bar:actual\" does not have \"build_setting\" set, nor does it yield provider FeatureFlagInfo")
	})
}
