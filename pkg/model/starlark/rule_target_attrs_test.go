package starlark_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestAllRuleTargetAttrs(t *testing.T) {
	ruleDefinition := model_core.MustBuildView[model_starlark_pb.Rule_DefinitionView](
		(&model_starlark_pb.Rule_DefinitionBuilder{}).
			SetAttrs(protorecord.BuildRepeatedMessage(
				(&model_starlark_pb.NamedAttrBuilder{}).SetName("_private").Build(),
				(&model_starlark_pb.NamedAttrBuilder{}).SetName("a").Build(),
				(&model_starlark_pb.NamedAttrBuilder{}).SetName("b").Build(),
			)),
	)
	noneValue := (&model_starlark_pb.ValueBuilder{}).
		SetNone((&wellknown.EmptyBuilder{}).Build())
	noneGroup := (&model_starlark_pb.Select_GroupBuilder{}).
		SetNoMatchValue(noneValue.Build())
	type attr struct {
		name           string
		valuePartCount int
	}
	getAttrs := func(publicAttrValues ...*model_starlark_pb.RuleTarget_PublicAttrValueBuilder) ([]attr, error) {
		ruleTarget := model_core.NewSimpleMessage[object.LocalReference](model_core.MustBuildView[model_starlark_pb.RuleTargetView](
			(&model_starlark_pb.RuleTargetBuilder{}).
				SetPublicAttrValues(protorecord.BuildAll(publicAttrValues)),
		))
		var attrs []attr
		var errIter error
		for namedAttr, valueParts := range model_starlark.AllRuleTargetAttrs(ruleDefinition, ruleTarget, &errIter) {
			attrs = append(attrs, attr{
				name:           namedAttr.GetName(),
				valuePartCount: valueParts.Message.Len(),
			})
		}
		return attrs, errIter
	}
	newPublicAttrValue := func(valueParts ...*model_starlark_pb.Select_GroupBuilder) *model_starlark_pb.RuleTarget_PublicAttrValueBuilder {
		return (&model_starlark_pb.RuleTarget_PublicAttrValueBuilder{}).
			SetValueParts(protorecord.BuildAll(valueParts))
	}

	t.Run("DefaultValues", func(t *testing.T) {
		// Attrs whose value is None are left at their default
		// value.
		attrs, err := getAttrs(newPublicAttrValue(noneGroup), newPublicAttrValue(noneGroup))
		require.NoError(t, err)
		require.Equal(t, []attr{{"_private", 0}, {"a", 0}, {"b", 0}}, attrs)
	})

	t.Run("ExplicitValues", func(t *testing.T) {
		// Values consisting of multiple parts are concatenated,
		// meaning they are never None.
		attrs, err := getAttrs(
			newPublicAttrValue((&model_starlark_pb.Select_GroupBuilder{}).
				SetNoMatchValue((&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//:dep").Build())),
			newPublicAttrValue(noneGroup, noneGroup),
		)
		require.NoError(t, err)
		require.Equal(t, []attr{{"_private", 0}, {"a", 1}, {"b", 2}}, attrs)
	})

	t.Run("Select", func(t *testing.T) {
		// Even if the default branch of a select() is None, or
		// is absent, another branch may yield an explicit value.
		attrs, err := getAttrs(
			newPublicAttrValue((&model_starlark_pb.Select_GroupBuilder{}).
				SetConditions(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_ConditionBuilder{}).
					SetConditionIdentifier("@@main+//:linux").
					SetValue((&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//:dep").Build()).Build())).
				SetNoMatchValue(noneValue.Build())),
			newPublicAttrValue((&model_starlark_pb.Select_GroupBuilder{}).
				SetNoMatchError("no match")),
		)
		require.NoError(t, err)
		require.Equal(t, []attr{{"_private", 0}, {"a", 1}, {"b", 1}}, attrs)
	})

	t.Run("NoSelectGroups", func(t *testing.T) {
		_, err := getAttrs(newPublicAttrValue(noneGroup), newPublicAttrValue())
		require.EqualError(t, err, "attr \"b\" has no select groups")
	})

	t.Run("TooFewValues", func(t *testing.T) {
		_, err := getAttrs(newPublicAttrValue(noneGroup))
		require.EqualError(t, err, "rule target has fewer public attr values than the rule definition has public attrs")
	})

	t.Run("TooManyValues", func(t *testing.T) {
		_, err := getAttrs(newPublicAttrValue(noneGroup), newPublicAttrValue(noneGroup), newPublicAttrValue(noneGroup))
		require.EqualError(t, err, "rule target has 1 more public attr values than the rule definition has public attrs")
	})
}
