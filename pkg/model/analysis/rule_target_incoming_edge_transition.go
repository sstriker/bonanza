package analysis

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"
)

func (c *baseComputer[TReference, TMetadata]) ComputeRuleTargetIncomingEdgeTransitionValue(ctx context.Context, key model_core.Message[model_analysis_pb.RuleTargetIncomingEdgeTransition_KeyView, TReference], e RuleTargetIncomingEdgeTransitionEnvironment[TReference, TMetadata]) (PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata], error) {
	targetLabel, err := label.NewCanonicalLabel(key.Message.GetLabel())
	if err != nil {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, fmt.Errorf("invalid target label: %w", err)
	}
	targetValue := e.GetTargetValue((&model_analysis_pb.Target_KeyBuilder{}).
		SetLabel(targetLabel.String()))
	if !targetValue.IsSet() {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	targetKind := targetValue.Message.GetDefinition()
	if targetKind.WhichKind() != model_starlark_pb.Target_Definition_RuleTarget_case {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, errors.New("target is not a rule target")
	}
	ruleTarget := model_core.Nested(targetValue, targetKind.GetRuleTarget())
	ruleIdentifier, err := label.NewCanonicalStarlarkIdentifier(ruleTarget.Message.GetRuleIdentifier())
	if err != nil {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, err
	}
	ruleDefinition, err := getRuleDefinition(e, ruleIdentifier)
	if err != nil {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, err
	}
	cfgTransition := ruleDefinition.Message.GetCfgTransition().GetUserDefined()
	if !cfgTransition.IsSet() {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, errors.New("expected a user-defined incoming edge transition")
	}

	// Apply the transition. Provide all attr values that don't depend
	// on a configuration, and those using select() that can be
	// resolved using the configuration prior to transitioning.
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	starlarkValueEncoders, gotStarlarkValueEncoders := getStarlarkValueEncoders(e)
	allBuiltinsModulesNames := e.GetBuiltinsModuleNamesValue(&model_analysis_pb.BuiltinsModuleNames_KeyBuilder{})
	if !gotAnalysisEncoders || !gotStarlarkValueEncoders || !allBuiltinsModulesNames.IsSet() {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	thread, err := c.newStarlarkThread(ctx, e, starlarkValueEncoders, allBuiltinsModulesNames.Message.GetBuiltinsModuleNames().ToSlice())
	if err != nil {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, err
	}
	_, edgeTransitionAttrValues, err := getConfigurationFreeAttrValues[TReference, TMetadata](
		thread,
		starlarkValueEncoders,
		targetLabel,
		ruleTarget,
		ruleDefinition,
	)
	if err != nil {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, err
	}

	configurationReference := model_core.Nested(key, key.Message.GetConfigurationReference())
	if err := addSelectEdgeTransitionAttrValues(
		ctx,
		e,
		thread,
		starlarkValueEncoders,
		targetLabel.GetCanonicalPackage(),
		ruleTarget,
		ruleDefinition,
		configurationReference,
		edgeTransitionAttrValues,
	); err != nil {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, err
	}

	transitionResult, err := c.performUserDefinedTransitionCached(
		ctx,
		e,
		analysisEncoders,
		starlarkValueEncoders,
		model_core.Nested(ruleDefinition, cfgTransition),
		configurationReference,
		model_starlark.NewStructFromDict[TReference, TMetadata](nil, edgeTransitionAttrValues),
	)
	if err != nil {
		if errors.Is(err, errTransitionDependsOnAttrs) {
			return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, fmt.Errorf("incoming edge transition used by rule %#v: %w", ruleIdentifier.String(), err)
		}
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, err
	}
	entries := transitionResult.Message.GetEntries()
	if l := entries.Len(); l != 1 {
		return PatchedRuleTargetIncomingEdgeTransitionValue[TMetadata]{}, fmt.Errorf("incoming edge transition used by rule %#v is a 1:%d transition, while a 1:1 transition was expected", ruleIdentifier.String(), l)
	}
	reference := model_core.Patch(e, model_core.Nested(transitionResult, entries.At(0).GetOutputConfigurationReference()))
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RuleTargetIncomingEdgeTransition_ValueBuilder{}).
			SetOutputConfigurationReference(reference.Message),
		reference.Patcher,
	), nil
}

type addSelectEdgeTransitionAttrValuesEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	getExpectedTransitionOutputEnvironment[TReference, TMetadata]
	getSelectConditionBuildSettingLabelsEnvironment[TReference, TMetadata]
	getValueFromSelectGroupEnvironment[TReference, TMetadata]
}

// addSelectEdgeTransitionAttrValues extends the attr values obtained
// from getConfigurationFreeAttrValues() with the values of attrs that
// use select(), so that they can be accessed by the incoming edge
// transition of the rule. These are resolved using the configuration
// that is provided to the transition.
//
// The configuration in which the target ends up being analyzed may
// differ from the one provided to the transition, meaning that select()
// may yield a different value there. Attrs are therefore omitted if any
// of the conditions directly read build settings that the transition
// may change. Attrs for which no condition matches are omitted as well,
// as another condition may match after transitioning.
//
// This does not cover conditions that depend on build settings
// indirectly. Most notably, if the transition changes --platforms,
// conditions on constraint values are still evaluated against the
// original target platform. The transition may then observe a value that
// differs from the one provided to the rule's implementation function.
// This is consistent with Bazel.
func addSelectEdgeTransitionAttrValues[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	e addSelectEdgeTransitionAttrValuesEnvironment[TReference, TMetadata],
	thread *eval.Thread,
	starlarkValueEncoders *StarlarkValueEncoders[TReference, TMetadata],
	targetPackage label.CanonicalPackage,
	ruleTarget model_core.Message[model_starlark_pb.RuleTargetView, TReference],
	ruleDefinition model_core.Message[model_starlark_pb.Rule_DefinitionView, TReference],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
	edgeTransitionAttrValues map[string]any,
) error {
	var transitionOutputLabels map[string]struct{}
	publicAttrValues := ruleTarget.Message.GetPublicAttrValues()
	publicAttrValuesIndex := 0
	missingDependencies := false
ProcessAttrs:
	for namedAttr := range ruleDefinition.Message.GetAttrs().Values() {
		name := namedAttr.GetName()
		if strings.HasPrefix(name, "_") {
			continue
		}
		// The number of public attr values has already been
		// validated by getConfigurationFreeAttrValues().
		publicAttrValue := publicAttrValues.At(publicAttrValuesIndex)
		publicAttrValuesIndex++
		if _, ok := edgeTransitionAttrValues[name]; ok {
			// Attr does not depend on the configuration.
			continue
		}

		if transitionOutputLabels == nil {
			var err error
			transitionOutputLabels, err = getUserDefinedTransitionOutputLabels[TReference, TMetadata](
				e,
				model_core.Nested(ruleDefinition, ruleDefinition.Message.GetCfgTransition().GetUserDefined()),
			)
			if err != nil {
				return err
			}
		}

		missingConditions := false
		for selectGroup := range publicAttrValue.GetValueParts().Values() {
			for condition := range selectGroup.GetConditions().Values() {
				buildSettingLabels, err := getSelectConditionBuildSettingLabels(
					ctx,
					e,
					&starlarkValueEncoders.Readers,
					configurationReference,
					targetPackage,
					condition.GetConditionIdentifier(),
				)
				if err != nil {
					if errors.Is(err, evaluation.ErrMissingDependency) {
						missingConditions = true
						continue
					}
					return fmt.Errorf("attr %#v: %w", name, err)
				}
				for _, buildSettingLabel := range buildSettingLabels {
					if _, ok := transitionOutputLabels[buildSettingLabel]; ok {
						continue ProcessAttrs
					}
				}
			}
		}
		if missingConditions {
			missingDependencies = true
			continue
		}

		valueParts, _, err := getAttrValueParts(
			e,
			configurationReference,
			targetPackage,
			model_core.Nested(ruleDefinition, namedAttr),
			model_core.Nested(ruleTarget, publicAttrValue),
		)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
			}
			// Suppress any other errors. If the value also
			// can't be resolved after transitioning, they
			// are reported when configuring the target.
			continue
		}
		attrValue, err := decodeEdgeTransitionAttrValue[TReference, TMetadata](thread, starlarkValueEncoders, valueParts)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return fmt.Errorf("attr %#v: %w", name, err)
		}
		edgeTransitionAttrValues[name] = attrValue
	}
	if missingDependencies {
		return evaluation.ErrMissingDependency
	}
	return nil
}

// RuleTargetIncomingEdgeTransitionEnvironmentForTesting is used to
// generate mocks for testing
// ComputeRuleTargetIncomingEdgeTransitionValue().
type RuleTargetIncomingEdgeTransitionEnvironmentForTesting RuleTargetIncomingEdgeTransitionEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
