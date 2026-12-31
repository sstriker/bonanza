package starlark

import (
	"errors"
	"fmt"
	"iter"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
)

// isNoneSelectGroups returns whether the value of an attr is None,
// without using select(). Such attrs are left at their default value.
func isNoneSelectGroups(selectGroups protorecord.RepeatedMessage[model_starlark_pb.Select_GroupView]) bool {
	if selectGroups.Len() != 1 {
		return false
	}
	selectGroup := selectGroups.At(0)
	return selectGroup.GetConditions().IsEmpty() && selectGroup.GetNoMatchValue().GetNone().IsSet()
}

// AllRuleTargetAttrs iterates over all attrs of a rule, in the order in
// which they are stored in the rule definition. For each attr it yields
// the value that is set by the rule target, in the form of a sequence
// of select() expressions. This sequence is empty if the rule target
// leaves the attr at its default value.
func AllRuleTargetAttrs[TReference any](
	ruleDefinition model_starlark_pb.Rule_DefinitionView,
	ruleTarget model_core.Message[model_starlark_pb.RuleTargetView, TReference],
	errOut *error,
) iter.Seq2[model_starlark_pb.NamedAttrView, model_core.Message[protorecord.RepeatedMessage[model_starlark_pb.Select_GroupView], TReference]] {
	return func(yield func(model_starlark_pb.NamedAttrView, model_core.Message[protorecord.RepeatedMessage[model_starlark_pb.Select_GroupView], TReference]) bool) {
		publicAttrValues := ruleTarget.Message.GetPublicAttrValues()
		publicAttrValuesIndex := 0
		privateAttrValues := ruleTarget.Message.GetPrivateAttrValues()
		privateAttrValuesIndex := 0
		for namedAttr := range ruleDefinition.GetAttrs().Values() {
			var selectGroups protorecord.RepeatedMessage[model_starlark_pb.Select_GroupView]
			isSet := false
			if !strings.HasPrefix(namedAttr.GetName(), "_") {
				if publicAttrValuesIndex >= publicAttrValues.Len() {
					*errOut = errors.New("rule target has fewer public attr values than the rule definition has public attrs")
					return
				}
				selectGroups = publicAttrValues.At(publicAttrValuesIndex).GetValueParts()
				isSet = true
				publicAttrValuesIndex++
			} else if privateAttrValuesIndex < privateAttrValues.Len() {
				if privateAttrValue := privateAttrValues.At(privateAttrValuesIndex); privateAttrValue.GetName() == namedAttr.GetName() {
					selectGroups = privateAttrValue.GetValueParts()
					isSet = true
					privateAttrValuesIndex++
				}
			}
			if isSet {
				if selectGroups.IsEmpty() {
					*errOut = fmt.Errorf("attr %#v has no select groups", namedAttr.GetName())
					return
				}
				if isNoneSelectGroups(selectGroups) {
					selectGroups = protorecord.RepeatedMessage[model_starlark_pb.Select_GroupView]{}
				}
			}
			if !yield(namedAttr, model_core.Nested(ruleTarget, selectGroups)) {
				return
			}
		}
		if l := publicAttrValues.Len() - publicAttrValuesIndex; l != 0 {
			*errOut = fmt.Errorf("rule target has %d more public attr values than the rule definition has public attrs", l)
			return
		}
		if privateAttrValuesIndex < privateAttrValues.Len() {
			*errOut = fmt.Errorf("private attr value %#v is not sorted, or does not refer to a private attr of the rule", privateAttrValues.At(privateAttrValuesIndex).GetName())
		}
	}
}
