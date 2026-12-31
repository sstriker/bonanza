package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
)

func (*baseComputer[TReference, TMetadata]) ComputeTargetIncomingEdgeTransitionValue(ctx context.Context, key model_core.Message[model_analysis_pb.TargetIncomingEdgeTransition_KeyView, TReference], e TargetIncomingEdgeTransitionEnvironment[TReference, TMetadata]) (PatchedTargetIncomingEdgeTransitionValue[TMetadata], error) {
	targetLabel, err := label.NewCanonicalLabel(key.Message.GetLabel())
	if err != nil {
		return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, fmt.Errorf("invalid target label: %w", err)
	}
	targetValue := e.GetTargetValue((&model_analysis_pb.Target_KeyBuilder{}).
		SetLabel(targetLabel.String()))
	if !targetValue.IsSet() {
		return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	identityTransition := func() (PatchedTargetIncomingEdgeTransitionValue[TMetadata], error) {
		reference := model_core.Patch(e, model_core.Nested(key, key.Message.GetConfigurationReference()))
		return model_core.NewPatchedMessage(
			(&model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{}).
				SetOutputConfigurationReference(reference.Message),
			reference.Patcher,
		), nil
	}
	targetKind := targetValue.Message.GetDefinition()
	switch targetKind.WhichKind() {
	case model_starlark_pb.Target_Definition_PackageGroup_case, model_starlark_pb.Target_Definition_SourceFileTarget_case:
		// The properties of these targets don't depend on the
		// configuration. Transition to the empty configuration,
		// so that they are only analyzed once.
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{}), nil
	case model_starlark_pb.Target_Definition_PredeclaredOutputFileTarget_case:
		// Predeclared output files use the incoming edge
		// transition of the rule target that owns them, so that
		// they are analyzed in the same configuration.
		ownerTargetNameStr := targetKind.GetPredeclaredOutputFileTarget().GetOwnerTargetName()
		ownerTargetName, err := label.NewTargetName(ownerTargetNameStr)
		if err != nil {
			return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, fmt.Errorf("invalid owner target name %#v: %w", ownerTargetNameStr, err)
		}
		patchedConfigurationReference := model_core.Patch(e, model_core.Nested(key, key.Message.GetConfigurationReference()))
		ownerIncomingEdgeTransition := e.GetTargetIncomingEdgeTransitionValue(
			model_core.NewPatchedMessage(
				(&model_analysis_pb.TargetIncomingEdgeTransition_KeyBuilder{}).
					SetLabel(targetLabel.GetCanonicalPackage().AppendTargetName(ownerTargetName).String()).
					SetConfigurationReference(patchedConfigurationReference.Message),
				patchedConfigurationReference.Patcher,
			),
		)
		if !ownerIncomingEdgeTransition.IsSet() {
			return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		reference := model_core.Patch(e, model_core.Nested(ownerIncomingEdgeTransition, ownerIncomingEdgeTransition.Message.GetOutputConfigurationReference()))
		return model_core.NewPatchedMessage(
			(&model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{}).SetOutputConfigurationReference(reference.Message),
			reference.Patcher,
		), nil
	case model_starlark_pb.Target_Definition_RuleTarget_case:
		ruleTarget := model_core.Nested(targetValue, targetKind.GetRuleTarget())
		ruleIdentifier, err := label.NewCanonicalStarlarkIdentifier(ruleTarget.Message.GetRuleIdentifier())
		if err != nil {
			return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, err
		}
		ruleDefinition, err := getRuleDefinition(e, ruleIdentifier)
		if err != nil {
			return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, err
		}

		cfgTransition := ruleDefinition.Message.GetCfgTransition()
		switch cfgTransition.WhichKind() {
		case model_starlark_pb.Transition_None_case:
			return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{}), nil
		case model_starlark_pb.Transition_Target_case:
			return identityTransition()
		case model_starlark_pb.Transition_UserDefined_case:
		default:
			return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, fmt.Errorf("unsupported incoming edge transition %s", cfgTransition.WhichKind())
		}

		// Attempt to apply the incoming edge transition in a way that
		// can be shared by all targets of the same rule that leave the
		// same set of attrs at their default values.
		explicitAttrIndices, err := getExplicitAttrIndices(ruleDefinition.Message, ruleTarget)
		if err != nil {
			return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, err
		}
		configurationReference := model_core.Nested(key, key.Message.GetConfigurationReference())
		patchedConfigurationReference := model_core.Patch(e, configurationReference)
		incomingEdgeTransition := e.GetRuleUsageIncomingEdgeTransitionValue(
			model_core.NewPatchedMessage(
				(&model_analysis_pb.RuleUsageIncomingEdgeTransition_KeyBuilder{}).
					SetIdentifier(ruleIdentifier.String()).
					SetConfigurationReference(patchedConfigurationReference.Message).
					SetExplicitAttrIndices(protorecord.BuildRepeatedInt[uint32](explicitAttrIndices...)),
				patchedConfigurationReference.Patcher,
			),
		)
		if !incomingEdgeTransition.IsSet() {
			return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		switch incomingEdgeTransition.Message.WhichResult() {
		case model_analysis_pb.RuleUsageIncomingEdgeTransition_Value_OutputConfigurationReference_case:
			reference := model_core.Patch(e, model_core.Nested(incomingEdgeTransition, incomingEdgeTransition.Message.GetOutputConfigurationReference()))
			return model_core.NewPatchedMessage(
				(&model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{}).SetOutputConfigurationReference(reference.Message),
				reference.Patcher,
			), nil
		case model_analysis_pb.RuleUsageIncomingEdgeTransition_Value_DependsOnExplicitAttrs_case:
		default:
			return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, errors.New("unknown incoming edge transition result type")
		}

		// The incoming edge transition depends on attrs that are
		// explicitly set by this target. Apply it for just this
		// target.
		patchedConfigurationReference = model_core.Patch(e, configurationReference)
		targetSpecificTransition := e.GetRuleTargetIncomingEdgeTransitionValue(
			model_core.NewPatchedMessage(
				(&model_analysis_pb.RuleTargetIncomingEdgeTransition_KeyBuilder{}).
					SetLabel(targetLabel.String()).
					SetConfigurationReference(patchedConfigurationReference.Message),
				patchedConfigurationReference.Patcher,
			),
		)
		if !targetSpecificTransition.IsSet() {
			return PatchedTargetIncomingEdgeTransitionValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		reference := model_core.Patch(e, model_core.Nested(targetSpecificTransition, targetSpecificTransition.Message.GetOutputConfigurationReference()))
		return model_core.NewPatchedMessage(
			(&model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{}).SetOutputConfigurationReference(reference.Message),
			reference.Patcher,
		), nil
	default:
		// Other target kinds use an identity transition.
		//
		// TODO: Test suites currently don't depend on the
		// configuration either. Keep the configuration, as
		// building a test suite should eventually cause the
		// tests it contains to be built.
		return identityTransition()
	}
}

// TargetIncomingEdgeTransitionEnvironmentForTesting is used to generate
// mocks for testing ComputeTargetIncomingEdgeTransitionValue().
type TargetIncomingEdgeTransitionEnvironmentForTesting TargetIncomingEdgeTransitionEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
