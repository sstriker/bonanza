package analysis

import (
	"context"
	"fmt"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
)

// ComputeVisibleTargetWithAliasConstraintsValue resolves a label in
// the empty configuration, like VisibleTarget does. Instead of checking
// the target_compatible_with of aliases against the target platform of
// the empty configuration, it returns the constraints of all aliases
// that were expanded.
//
// Resolution through VisibleTarget stops at the first alias that has
// target_compatible_with set. Its actual target is resolved by calling
// into this function recursively, so that cycles of such aliases are
// detected by the evaluation framework.
func (*baseComputer[TReference, TMetadata]) ComputeVisibleTargetWithAliasConstraintsValue(ctx context.Context, key model_analysis_pb.VisibleTargetWithAliasConstraints_KeyView, e VisibleTargetWithAliasConstraintsEnvironment[TReference, TMetadata]) (PatchedVisibleTargetWithAliasConstraintsValue[TMetadata], error) {
	permitAliasNoMatch := key.GetPermitAliasNoMatch()
	visibleTargetValue := e.GetVisibleTargetValue(
		model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.VisibleTarget_KeyBuilder{}).
				SetFromPackage(key.GetFromPackage()).
				SetToLabel(key.GetToLabel()).
				SetPermitAliasNoMatch(permitAliasNoMatch).
				SetStopAtAliasWithTargetCompatibleWith(true),
		),
	)
	if !visibleTargetValue.IsSet() {
		return PatchedVisibleTargetWithAliasConstraintsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	visibleLabelStr := visibleTargetValue.Message.GetLabel()
	if visibleLabelStr == "" {
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}), nil
	}

	// If resolution stopped at an alias, it has
	// target_compatible_with set.
	targetValue := e.GetTargetValue((&model_analysis_pb.Target_KeyBuilder{}).
		SetLabel(visibleLabelStr))
	if !targetValue.IsSet() {
		return PatchedVisibleTargetWithAliasConstraintsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	definition := targetValue.Message.GetDefinition()
	if definition.WhichKind() != model_starlark_pb.Target_Definition_Alias_case {
		return model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}).
				SetLabel(visibleLabelStr),
		), nil
	}
	alias := model_core.Nested(targetValue, definition.GetAlias())
	aliasTargetCompatibleWith := alias.Message.GetTargetCompatibleWith()
	if aliasTargetCompatibleWith.IsEmpty() {
		return PatchedVisibleTargetWithAliasConstraintsValue[TMetadata]{}, fmt.Errorf("resolution of %#v stopped at alias %#v, which does not have target_compatible_with set", key.GetToLabel(), visibleLabelStr)
	}
	aliasLabel, err := label.NewCanonicalLabel(visibleLabelStr)
	if err != nil {
		return PatchedVisibleTargetWithAliasConstraintsValue[TMetadata]{}, fmt.Errorf("invalid alias label %#v: %w", visibleLabelStr, err)
	}

	valueReaders, gotValueReaders := getStarlarkValueReaders(e)
	if !gotValueReaders {
		return PatchedVisibleTargetWithAliasConstraintsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	emptyConfigurationReference := model_core.NewSimpleMessage[TReference](model_core_pb.DecodableReferenceView{})
	aliasConstraints, err := getTargetCompatibleWithConstraints(
		ctx,
		e,
		valueReaders,
		emptyConfigurationReference,
		aliasLabel,
		model_core.Nested(alias, aliasTargetCompatibleWith),
	)
	if err != nil {
		return PatchedVisibleTargetWithAliasConstraintsValue[TMetadata]{}, err
	}

	// Continue with the actual target of the alias, which may
	// itself be referenced through aliases.
	actualLabel, ok, err := getAliasActualLabel(e, emptyConfigurationReference, aliasLabel, alias, permitAliasNoMatch)
	if err != nil {
		return PatchedVisibleTargetWithAliasConstraintsValue[TMetadata]{}, err
	}
	if !ok {
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}), nil
	}
	actualValue := e.GetVisibleTargetWithAliasConstraintsValue(
		(&model_analysis_pb.VisibleTargetWithAliasConstraints_KeyBuilder{}).
			SetFromPackage(aliasLabel.GetCanonicalPackage().String()).
			SetToLabel(actualLabel.String()).
			SetPermitAliasNoMatch(permitAliasNoMatch),
	)
	if !actualValue.IsSet() {
		return PatchedVisibleTargetWithAliasConstraintsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	actualLabelStr := actualValue.Message.GetLabel()
	if actualLabelStr == "" {
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}), nil
	}

	constraints, ok := mergeConstraints(slices.Values(aliasConstraints), actualValue.Message.GetTargetCompatibleWith().Values())
	if !ok {
		if permitAliasNoMatch {
			return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}), nil
		}
		return PatchedVisibleTargetWithAliasConstraintsValue[TMetadata]{}, fmt.Errorf("alias %#v is incompatible with all platforms, as the target_compatible_with of the aliases through which it is referenced conflict", visibleLabelStr)
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.VisibleTargetWithAliasConstraints_ValueBuilder{}).
			SetLabel(actualLabelStr).
			SetTargetCompatibleWith(protorecord.BuildAll(constraints)),
	), nil
}

// VisibleTargetWithAliasConstraintsEnvironmentForTesting is used to
// generate mocks for testing
// ComputeVisibleTargetWithAliasConstraintsValue().
type VisibleTargetWithAliasConstraintsEnvironmentForTesting VisibleTargetWithAliasConstraintsEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
