package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

var configSettingInfoProviderIdentifier = util.Must(label.NewCanonicalStarlarkIdentifier("@@builtins_core+//:exports.bzl%ConfigSettingInfo"))

func (c *baseComputer[TReference, TMetadata]) ComputeSelectValue(ctx context.Context, key model_core.Message[model_analysis_pb.Select_KeyView, TReference], e SelectEnvironment[TReference, TMetadata]) (PatchedSelectValue[TMetadata], error) {
	analysisReaders, gotAnalysisReaders := getAnalysisReaders(e)
	valueReaders, gotValueReaders := getStarlarkValueReaders(e)

	fromPackage, err := label.NewCanonicalPackage(key.Message.GetFromPackage())
	if err != nil {
		return PatchedSelectValue[TMetadata]{}, fmt.Errorf("invalid package: %w", err)
	}
	labelResolver := newLabelResolver(e)
	fileReader, gotFileReader := getFileReader(e)
	configurationReference := model_core.Nested(key, key.Message.GetConfigurationReference())
	missingDependencies := false
	var platformConstraints []*model_analysis_pb.ConstraintBuilder
	var matchingIndices []uint32
	if !gotAnalysisReaders || !gotValueReaders || !gotFileReader {
		return PatchedSelectValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
CheckConditions:
	for i, conditionIdentifier := range key.Message.GetConditionIdentifiers().All() {
		configSettingInfo, configSettingLabelStr, err := getSelectConditionConfigSettingInfo(
			e,
			fromPackage,
			conditionIdentifier,
			configurationReference,
		)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return PatchedSelectValue[TMetadata]{}, fmt.Errorf("failed to obtain ConfigSettingInfo provider of target %#v: %w", conditionIdentifier, err)
		}

		// Check target platform constraints.
		configSettingConstraintsField, err := model_starlark.GetStructFieldValue(ctx, valueReaders.ListView, configSettingInfo, "constraints")
		if err != nil {
			return PatchedSelectValue[TMetadata]{}, fmt.Errorf("failed to obtain \"constraints\" field of ConfigSettingInfo provider of config setting %#v: %w", conditionIdentifier, err)
		}
		configSettingConstraints, err := extractFromPlatformInfoConstraints(ctx, valueReaders, configSettingConstraintsField)
		if err != nil {
			return PatchedSelectValue[TMetadata]{}, fmt.Errorf("failed to extract constraints from ConfigSettingInfo provider of config setting %#v: %w", conditionIdentifier, err)
		}
		if len(configSettingConstraints) > 0 {
			if platformConstraints == nil {
				platformConstraints, err = getTargetPlatformConstraints(ctx, e, valueReaders, configurationReference)
				if err != nil {
					if errors.Is(err, evaluation.ErrMissingDependency) {
						missingDependencies = true
						continue
					}
					return PatchedSelectValue[TMetadata]{}, err
				}
			}
			if !constraintsAreCompatible(slices.Values(platformConstraints), slices.Values(configSettingConstraints)) {
				// Condition contains constraints that
				// are incompatible with the target
				// platform. Skip this condition.
				continue CheckConditions
			}
		}

		// Check flag values.
		flagValuesField, err := model_starlark.GetStructFieldValue(ctx, valueReaders.ListView, configSettingInfo, "flag_values")
		if err != nil {
			return PatchedSelectValue[TMetadata]{}, fmt.Errorf("failed to obtain \"flag_values\" field of ConfigSettingInfo provider of config setting %#v: %w", conditionIdentifier, err)
		}
		flagValuesDict := flagValuesField.Message.GetDict()
		if !flagValuesDict.IsSet() {
			return PatchedSelectValue[TMetadata]{}, fmt.Errorf("\"flag_values\" field of ConfigSettingInfo provider of config setting %#v is not a dict", conditionIdentifier)
		}
		configSettingLabel, err := label.NewCanonicalLabel(configSettingLabelStr)
		if err != nil {
			return PatchedSelectValue[TMetadata]{}, fmt.Errorf("invalid condition identifier %#v: %w", configSettingLabelStr, err)
		}
		var errIter error
		for key, expectedValues := range model_starlark.AllDictLeafEntries(
			ctx,
			valueReaders.DictView,
			model_core.Nested(flagValuesField, flagValuesField.Message.GetDict()),
			&errIter,
		) {
			if key.Message.WhichKind() != model_starlark_pb.Value_Label_case {
				return PatchedSelectValue[TMetadata]{}, fmt.Errorf("\"flag_values\" field of ConfigSettingInfo provider of config setting %#v contains a key that is not a label", conditionIdentifier)
			}
			buildSettingLabelStr := key.Message.GetLabel()
			expectedValuesList := expectedValues.Message.GetList()
			if !expectedValuesList.IsSet() {
				return PatchedSelectValue[TMetadata]{}, fmt.Errorf("key %#v of \"flag_values\" field of ConfigSettingInfo provider of config setting %#v is not a list", buildSettingLabelStr, conditionIdentifier)
			}

			buildSettingLabel, err := label.NewCanonicalLabel(buildSettingLabelStr)
			if err != nil {
				return PatchedSelectValue[TMetadata]{}, fmt.Errorf("invalid build setting label %#v in \"flag_values\" field of ConfigSettingInfo provider of config setting %#v: %w", buildSettingLabelStr, conditionIdentifier, err)
			}
			actualValue, err := c.getConfigSettingFlagValue(
				ctx,
				e,
				analysisReaders,
				valueReaders,
				configSettingLabel.GetCanonicalPackage(),
				buildSettingLabel,
				configurationReference,
			)
			if err != nil {
				if errors.Is(err, evaluation.ErrMissingDependency) {
					missingDependencies = true
					continue
				}
				return PatchedSelectValue[TMetadata]{}, err
			}

			// All of the expected values need to match.
			for element := range model_starlark.AllListLeafElements(
				ctx,
				valueReaders.ListView,
				model_core.Nested(expectedValues, expectedValuesList.GetElements()),
				&errIter,
			) {
				expectedValue, ok, err := getStringValue(ctx, fileReader, element)
				if err != nil {
					return PatchedSelectValue[TMetadata]{}, fmt.Errorf("key %#v of \"flag_values\" field of ConfigSettingInfo provider of config setting %#v: %w", buildSettingLabelStr, conditionIdentifier, err)
				}
				if !ok {
					return PatchedSelectValue[TMetadata]{}, fmt.Errorf("key %#v of \"flag_values\" field of ConfigSettingInfo provider of config setting %#v is a list containing an element that is not a string", buildSettingLabelStr, conditionIdentifier)
				}

				comparer := buildSettingValueComparer[TReference]{
					context:       ctx,
					valueReaders:  valueReaders,
					fileReader:    fileReader,
					labelResolver: labelResolver,
					expectedValue: expectedValue,
					fromPackage:   fromPackage,
				}
				equal, err := comparer.compareBuildSettingValue(actualValue)
				if err != nil {
					return PatchedSelectValue[TMetadata]{}, fmt.Errorf("failed to compare key %#v of \"flag_values\" field of ConfigSettingInfo provider of config setting %#v: %w", buildSettingLabelStr, conditionIdentifier, err)
				}
				if !equal {
					continue CheckConditions
				}
			}
			if errIter != nil {
				return PatchedSelectValue[TMetadata]{}, fmt.Errorf("failed to iterate key %#v of \"flag_values\" field of ConfigSettingInfo provider of config setting %#v: %w", buildSettingLabelStr, conditionIdentifier, errIter)
			}
		}
		if errIter != nil {
			return PatchedSelectValue[TMetadata]{}, fmt.Errorf("failed to iterate \"flag_values\" field of ConfigSettingInfo provider of config setting %#v: %w", conditionIdentifier, errIter)
		}

		// TODO: Check specializations!
		matchingIndices = append(matchingIndices, uint32(i))
	}
	if missingDependencies {
		return PatchedSelectValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.Select_ValueBuilder{}).
			SetConditionIndices(protorecord.BuildRepeatedInt[uint32](matchingIndices...)),
	), nil
}

// getSelectConditionConfigSettingInfo returns the ConfigSettingInfo
// provider of a condition of a select(), and the label of the target
// yielding it, with aliases expanded.
//
// Like Bazel, the visibility of the condition itself is ignored if it is
// an alias or label setting. Instead, the target to which it refers
// needs to be visible from the package containing the select(). Callers
// of skylib's selects.config_setting_group() depend on this. It declares
// aliases, which don't default to public visibility like
// config_setting() does. Aliases still need to be able to access the
// targets to which they refer.
func getSelectConditionConfigSettingInfo[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	e getProviderFromVisibleConfiguredTargetEnvironment[TReference, TMetadata],
	fromPackage label.CanonicalPackage,
	conditionIdentifier string,
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
) (model_core.Message[model_starlark_pb.Struct_FieldsView, TReference], string, error) {
	conditionResolvedLabel, err := label.NewResolvedLabel(conditionIdentifier)
	if err != nil {
		return model_core.Message[model_starlark_pb.Struct_FieldsView, TReference]{}, "", fmt.Errorf("invalid label: %w", err)
	}
	conditionLabel, err := conditionResolvedLabel.AsCanonical()
	if err != nil {
		return model_core.Message[model_starlark_pb.Struct_FieldsView, TReference]{}, "", err
	}

	// Targets are always visible from within their own package.
	patchedConfigurationReference := model_core.Patch(e, configurationReference)
	actualTarget := e.GetVisibleTargetValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.VisibleTarget_KeyBuilder{}).
				SetFromPackage(conditionLabel.GetCanonicalPackage().String()).
				SetToLabel(conditionLabel.String()).
				SetConfigurationReference(patchedConfigurationReference.Message),
			patchedConfigurationReference.Patcher,
		),
	)
	if !actualTarget.IsSet() {
		return model_core.Message[model_starlark_pb.Struct_FieldsView, TReference]{}, "", evaluation.ErrMissingDependency
	}
	actualLabelStr := actualTarget.Message.GetLabel()
	if actualLabelStr == "" {
		// Target is an alias() or label setting that is set to
		// None.
		return model_core.Message[model_starlark_pb.Struct_FieldsView, TReference]{}, "", errors.New("condition does not refer to a target")
	}
	return getProviderFromVisibleConfiguredTarget(
		e,
		fromPackage.String(),
		actualLabelStr,
		configurationReference,
		configSettingInfoProviderIdentifier,
	)
}

// getConfigSettingFlagValue returns the value of a build setting against
// which the flag_values of a config_setting() need to be matched.
//
// Rules that declare build settings may return FeatureFlagInfo to report
// a value that differs from the one that is stored in the configuration
// (e.g., to resolve "auto" to an actual value). If provided, it takes
// precedence.
func (c *baseComputer[TReference, TMetadata]) getConfigSettingFlagValue(
	ctx context.Context,
	e SelectEnvironment[TReference, TMetadata],
	analysisReaders *Readers[TReference],
	valueReaders *model_starlark.ValueReaders[TReference],
	fromPackage label.CanonicalPackage,
	buildSettingLabel label.CanonicalLabel,
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
) (model_core.Message[model_starlark_pb.ValueView, TReference], error) {
	visibleBuildSettingLabel, err := getVisibleBuildSettingLabel(e, configurationReference, fromPackage, buildSettingLabel)
	if err != nil {
		return model_core.Message[model_starlark_pb.ValueView, TReference]{}, err
	}
	targetValue := e.GetTargetValue((&model_analysis_pb.Target_KeyBuilder{}).
		SetLabel(visibleBuildSettingLabel))
	if !targetValue.IsSet() {
		return model_core.Message[model_starlark_pb.ValueView, TReference]{}, evaluation.ErrMissingDependency
	}

	// There is no need to do this for rule targets that are not
	// build settings, as BuildSettingValue already uses
	// FeatureFlagInfo for those.
	if targetValue.Message.GetDefinition().GetRuleTarget().GetBuildSetting().IsSet() {
		if value, err := getFeatureFlagInfoValue(ctx, e, valueReaders, visibleBuildSettingLabel, configurationReference); err != nil || value.IsSet() {
			return value, err
		}
	}
	return c.getBuildSettingValue(ctx, e, analysisReaders, fromPackage, buildSettingLabel, configurationReference)
}

type getSelectConditionBuildSettingLabelsEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	getProviderFromVisibleConfiguredTargetEnvironment[TReference, TMetadata]
	getVisibleBuildSettingLabelEnvironment[TReference, TMetadata]
}

// getSelectConditionBuildSettingLabels returns the labels of the build
// settings whose values are inspected by a condition of a select(),
// with aliases expanded.
func getSelectConditionBuildSettingLabels[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	e getSelectConditionBuildSettingLabelsEnvironment[TReference, TMetadata],
	valueReaders *model_starlark.ValueReaders[TReference],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
	fromPackage label.CanonicalPackage,
	conditionIdentifier string,
) ([]string, error) {
	configSettingInfo, configSettingLabelStr, err := getSelectConditionConfigSettingInfo(
		e,
		fromPackage,
		conditionIdentifier,
		configurationReference,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to obtain ConfigSettingInfo provider of target %#v: %w", conditionIdentifier, err)
	}
	configSettingLabel, err := label.NewCanonicalLabel(configSettingLabelStr)
	if err != nil {
		return nil, fmt.Errorf("invalid condition identifier %#v: %w", configSettingLabelStr, err)
	}
	flagValuesField, err := model_starlark.GetStructFieldValue(ctx, valueReaders.ListView, configSettingInfo, "flag_values")
	if err != nil {
		return nil, fmt.Errorf("failed to obtain \"flag_values\" field of ConfigSettingInfo provider of config setting %#v: %w", conditionIdentifier, err)
	}
	flagValuesDict := flagValuesField.Message.GetDict()
	if !flagValuesDict.IsSet() {
		return nil, fmt.Errorf("\"flag_values\" field of ConfigSettingInfo provider of config setting %#v is not a dict", conditionIdentifier)
	}

	var buildSettingLabels []string
	missingDependencies := false
	var errIter error
	for key := range model_starlark.AllDictLeafEntries(
		ctx,
		valueReaders.DictView,
		model_core.Nested(flagValuesField, flagValuesDict),
		&errIter,
	) {
		if key.Message.WhichKind() != model_starlark_pb.Value_Label_case {
			return nil, fmt.Errorf("\"flag_values\" field of ConfigSettingInfo provider of config setting %#v contains a key that is not a label", conditionIdentifier)
		}
		buildSettingLabel, err := label.NewCanonicalLabel(key.Message.GetLabel())
		if err != nil {
			return nil, fmt.Errorf("invalid build setting label %#v in \"flag_values\" field of ConfigSettingInfo provider of config setting %#v: %w", key.Message.GetLabel(), conditionIdentifier, err)
		}
		visibleBuildSettingLabel, err := getVisibleBuildSettingLabel(
			e,
			configurationReference,
			configSettingLabel.GetCanonicalPackage(),
			buildSettingLabel,
		)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, err
		}
		buildSettingLabels = append(buildSettingLabels, visibleBuildSettingLabel)
	}
	if errIter != nil {
		return nil, fmt.Errorf("failed to iterate \"flag_values\" field of ConfigSettingInfo provider of config setting %#v: %w", conditionIdentifier, errIter)
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}
	return buildSettingLabels, nil
}

type buildSettingValueComparer[TReference object.BasicReference] struct {
	context       context.Context
	valueReaders  *model_starlark.ValueReaders[TReference]
	fileReader    *model_filesystem.FileReader[TReference]
	labelResolver label.Resolver
	expectedValue string
	fromPackage   label.CanonicalPackage
}

func (vc *buildSettingValueComparer[TReference]) compareBuildSettingValue(actualValue model_core.Message[model_starlark_pb.ValueView, TReference]) (bool, error) {
	switch actualValue.Message.WhichKind() {
	case model_starlark_pb.Value_Bool_case:
		expectedBooleanValue, err := model_starlark.ParseBoolBuildSettingString(vc.expectedValue)
		if err != nil {
			return false, err
		}
		return expectedBooleanValue == actualValue.Message.GetBool(), nil
	case model_starlark_pb.Value_Dict_case:
		expectedKey, expectedEntryValue, err := model_starlark.ParseStringDictBuildSettingEntry(vc.expectedValue)
		if err != nil {
			return false, err
		}
		var errIter error
		for key, value := range model_starlark.AllDictLeafEntries(
			vc.context,
			vc.valueReaders.DictView,
			model_core.Nested(actualValue, actualValue.Message.GetDict()),
			&errIter,
		) {
			actualKey, ok, err := getStringValue(vc.context, vc.fileReader, key)
			if err != nil {
				return false, err
			}
			if !ok {
				return false, errors.New("build setting value is a dict containing a key that is not a string")
			}
			if actualKey == expectedKey {
				actualEntryValue, ok, err := getStringValue(vc.context, vc.fileReader, value)
				if err != nil {
					return false, err
				}
				if !ok {
					return false, fmt.Errorf("build setting value is a dict whose value for key %#v is not a string", actualKey)
				}
				return expectedEntryValue == actualEntryValue, nil
			}
		}
		if errIter != nil {
			return false, errIter
		}
		return false, nil
	case model_starlark_pb.Value_Label_case:
		// Parse label to obtain a canonical representation.
		apparentLabel, err := vc.fromPackage.AppendLabel(vc.expectedValue)
		if err != nil {
			return false, fmt.Errorf("invalid label %#v: %w", vc.expectedValue, err)
		}
		resolvedLabel, err := label.Resolve(vc.labelResolver, vc.fromPackage.GetCanonicalRepo(), apparentLabel)
		if err != nil {
			return false, fmt.Errorf("failed to resolve label %#v: %w", vc.expectedValue, err)
		}
		return resolvedLabel.String() == actualValue.Message.GetLabel(), nil
	case model_starlark_pb.Value_List_case:
		var errIter error
		for element := range model_starlark.AllListLeafElementsSkippingDuplicateParents(
			vc.context,
			vc.valueReaders.ListView,
			model_core.Nested(actualValue, actualValue.Message.GetList().GetElements()),
			/* listsSeen = */ map[model_core.Decodable[object.LocalReference]]struct{}{},
			&errIter,
		) {
			equal, err := vc.compareBuildSettingValue(element)
			if err != nil {
				return false, err
			}
			if equal {
				return true, nil
			}
		}
		if errIter != nil {
			return false, errIter
		}
		return false, nil
	case model_starlark_pb.Value_Str_case:
		actualString, _, err := getStringValue(vc.context, vc.fileReader, actualValue)
		if err != nil {
			return false, err
		}
		return vc.expectedValue == actualString, nil
	default:
		return false, errors.New("build setting value is of an unknown type")
	}
}

// SelectEnvironmentForTesting is used to generate mocks for testing
// ComputeSelectValue().
type SelectEnvironmentForTesting SelectEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
