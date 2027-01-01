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
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

var declaredToolchainInfoProviderIdentifier = util.Must(label.NewCanonicalStarlarkIdentifier("@@builtins_core+//:exports.bzl%DeclaredToolchainInfo"))

var toolchainRuleIdentifier = util.Must(label.NewCanonicalStarlarkIdentifier("@@builtins_core+//:exports.bzl%toolchain"))

func (baseComputer[TReference, TMetadata]) ComputeDeclaredToolchainValue(ctx context.Context, key model_analysis_pb.DeclaredToolchain_KeyView, e DeclaredToolchainEnvironment[TReference, TMetadata]) (PatchedDeclaredToolchainValue[TMetadata], error) {
	canonicalToolchainLabel, err := label.NewCanonicalLabel(key.GetLabel())
	if err != nil {
		return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("invalid toolchain label %#v: %w", key.GetLabel(), err)
	}

	valueReaders, gotValueReaders := getStarlarkValueReaders(e)
	visibleTargetValue := e.GetVisibleTargetValue(
		model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.VisibleTarget_KeyBuilder{}).
				SetFromPackage(canonicalToolchainLabel.GetCanonicalPackage().String()).
				SetToLabel(canonicalToolchainLabel.String()).
				SetPermitAliasNoMatch(true),
		),
	)
	if !gotValueReaders || !visibleTargetValue.IsSet() {
		return PatchedDeclaredToolchainValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	toolchainLabelStr := visibleTargetValue.Message.GetLabel()
	if toolchainLabelStr == "" {
		// Target is an alias() for which none of the conditions match.
		// Callers should ignore it.
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.DeclaredToolchain_ValueBuilder{}), nil
	}
	toolchainLabel, err := label.NewCanonicalLabel(toolchainLabelStr)
	if err != nil {
		return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("invalid toolchain label %#v: %w", toolchainLabelStr, err)
	}

	targetValue := e.GetTargetValue((&model_analysis_pb.Target_KeyBuilder{}).
		SetLabel(toolchainLabelStr))
	if !targetValue.IsSet() {
		return PatchedDeclaredToolchainValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	targetDefinition := targetValue.Message.GetDefinition()
	if !targetDefinition.IsSet() {
		return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("toolchain %#v does not exist", toolchainLabelStr)
	}
	if targetDefinition.WhichKind() != model_starlark_pb.Target_Definition_RuleTarget_case {
		return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("toolchain %#v is not a rule target", toolchainLabelStr)
	}
	if targetDefinition.GetRuleTarget().GetRuleIdentifier() != toolchainRuleIdentifier.String() {
		return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("toolchain %#v is not a toolchain() target", toolchainLabelStr)
	}

	declaredToolchainInfoProvider, err := getProviderFromConfiguredTarget(
		e,
		toolchainLabelStr,
		model_core.Message[model_core_pb.DecodableReferenceView, TReference]{},
		declaredToolchainInfoProviderIdentifier,
	)
	if err != nil {
		if errors.Is(err, evaluation.ErrMissingDependency) {
			return PatchedDeclaredToolchainValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("toolchain %#v: %w", toolchainLabelStr, err)
	}

	getLabelList := func(key string, value model_core.Message[model_starlark_pb.ValueView, TReference]) ([]string, error) {
		l := value.Message.GetList()
		if !l.IsSet() {
			return nil, fmt.Errorf("%s field of DeclaredToolchainInfo of toolchain %#v is not a list", key, toolchainLabelStr)
		}
		var labels []string
		var errIter error
		for element := range model_starlark.AllListLeafElementsSkippingDuplicateParents(
			ctx,
			valueReaders.ListView,
			model_core.Nested(value, l.GetElements()),
			map[model_core.Decodable[object.LocalReference]]struct{}{},
			&errIter,
		) {
			if element.Message.WhichKind() != model_starlark_pb.Value_Label_case {
				return nil, fmt.Errorf("%s field of DeclaredToolchainInfo of toolchain %#v contains an element that is not a label", key, toolchainLabelStr)
			}
			labels = append(labels, element.Message.GetLabel())
		}
		return labels, errIter
	}

	var execCompatibleWithLabels, targetSettings []string
	var toolchain, toolchainType *string
	useTargetPlatformConstraints := false
	var errIter error
	for key, value := range model_starlark.AllStructFields(
		ctx,
		valueReaders.ListView,
		declaredToolchainInfoProvider,
		&errIter,
	) {
		switch key {
		case "exec_compatible_with":
			execCompatibleWithLabels, err = getLabelList(key, value)
			if err != nil {
				return PatchedDeclaredToolchainValue[TMetadata]{}, err
			}
		case "target_settings":
			targetSettings, err = getLabelList(key, value)
			if err != nil {
				return PatchedDeclaredToolchainValue[TMetadata]{}, err
			}
		case "toolchain":
			if value.Message.WhichKind() != model_starlark_pb.Value_Label_case {
				return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("toolchain field of DeclaredToolchainInfo of toolchain %#v is not a label", toolchainLabelStr)
			}
			toolchain = ptrTo(value.Message.GetLabel())
		case "toolchain_type":
			if value.Message.WhichKind() != model_starlark_pb.Value_Label_case {
				return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("toolchain_type field of DeclaredToolchainInfo of toolchain %#v is not a label", toolchainLabelStr)
			}
			toolchainType = ptrTo(value.Message.GetLabel())
		case "use_target_platform_constraints":
			if value.Message.WhichKind() != model_starlark_pb.Value_Bool_case {
				return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("use_target_platform_constraints field of DeclaredToolchainInfo of toolchain %#v is not a bool", toolchainLabelStr)
			}
			useTargetPlatformConstraints = value.Message.GetBool()
		}
	}
	if errIter != nil {
		return PatchedDeclaredToolchainValue[TMetadata]{}, errIter
	}
	if toolchain == nil {
		return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("DeclaredToolchainInfo of toolchain %#v does not contain field toolchain", toolchainLabelStr)
	}
	if toolchainType == nil {
		return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("DeclaredToolchainInfo of toolchain %#v does not contain field toolchain_type", toolchainLabelStr)
	}

	missingDependencies := false
	toolchainPackage := toolchainLabel.GetCanonicalPackage()
	execCompatibleWith, err := constraintValuesToConstraints(
		ctx,
		e,
		valueReaders,
		toolchainPackage,
		execCompatibleWithLabels,
	)
	if err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return PatchedDeclaredToolchainValue[TMetadata]{}, err
		}
		missingDependencies = true
	}

	// TODO: Is this using the right configuration?
	targetCompatibleWith, err := getTargetCompatibleWithConstraints(
		ctx,
		e,
		valueReaders,
		model_core.NewSimpleMessage[TReference](model_core_pb.DecodableReferenceView{}),
		toolchainLabel,
		model_core.Nested(targetValue, targetDefinition.GetRuleTarget().GetTargetCompatibleWith()),
	)
	if err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return PatchedDeclaredToolchainValue[TMetadata]{}, err
		}
		missingDependencies = true
	}

	var compatibleWith *model_analysis_pb.RegisteredToolchain_CompatibleWithBuilder
	if useTargetPlatformConstraints {
		if len(execCompatibleWith) > 0 {
			return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("exec_compatible_with of toolchain %#v is non-empty, while use_target_platform_constraints is set to True", toolchainLabelStr)
		}
		if len(targetCompatibleWith) > 0 {
			return PatchedDeclaredToolchainValue[TMetadata]{}, fmt.Errorf("target_compatible_with of toolchain %#v is non-empty, while use_target_platform_constraints is set to True", toolchainLabelStr)
		}
	} else {
		compatibleWith = (&model_analysis_pb.RegisteredToolchain_CompatibleWithBuilder{}).
			SetExec(protorecord.BuildAll(execCompatibleWith)).
			SetTarget(protorecord.BuildAll(targetCompatibleWith))
	}

	if missingDependencies {
		return PatchedDeclaredToolchainValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	slices.Sort(targetSettings)
	registeredToolchain := (&model_analysis_pb.RegisteredToolchainBuilder{}).
		SetTargetSettings(protorecord.BuildRepeatedString(slices.Compact(targetSettings)...)).
		SetToolchain(*toolchain)
	if compatibleWith != nil {
		registeredToolchain.SetCompatibleWith(compatibleWith.Build())
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.DeclaredToolchain_ValueBuilder{}).
			SetToolchainType(*toolchainType).
			SetToolchain(registeredToolchain.Build()),
	), nil
}

// DeclaredToolchainEnvironmentForTesting is used to generate mocks for
// testing ComputeDeclaredToolchainValue().
type DeclaredToolchainEnvironmentForTesting DeclaredToolchainEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
