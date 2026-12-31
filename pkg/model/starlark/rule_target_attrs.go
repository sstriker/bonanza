package starlark

import (
	"fmt"
	"iter"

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
		attrs := ruleDefinition.GetAttrs()
		attrValues := ruleTarget.Message.GetAttrValues()
		if attrValues.Len() != attrs.Len() {
			*errOut = fmt.Errorf("rule target has %d attr values, while the rule definition has %d attrs", attrValues.Len(), attrs.Len())
			return
		}
		for attrIndex, namedAttr := range attrs.All() {
			selectGroups := attrValues.At(attrIndex).GetValueParts()
			if selectGroups.IsEmpty() {
				*errOut = fmt.Errorf("attr %#v has no select groups", namedAttr.GetName())
				return
			}
			if isNoneSelectGroups(selectGroups) {
				selectGroups = protorecord.RepeatedMessage[model_starlark_pb.Select_GroupView]{}
			}
			if !yield(namedAttr, model_core.Nested(ruleTarget, selectGroups)) {
				return
			}
		}
	}
}
