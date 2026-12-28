package query

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	build_pb "github.com/bazelbuild/buildtools/build_proto"

	"google.golang.org/protobuf/proto"
)

// protoTargetConverter converts definitions of targets yielded by a
// query to the Target messages of Bazel's build.proto, as written by
// --output=proto and --output=streamed_proto.
//
// Unlike Bazel, only the attributes whose values have been provided
// explicitly are emitted, as Bonanza does not store the values of
// attributes that are left at their defaults. Furthermore, attributes
// are only emitted if their type can be derived from their value.
// This means that the following are omitted:
//
//   - Attributes whose value is a select() expression.
//   - Attributes whose value is an empty list or dict, or a dict that
//     does not map strings to strings.
//   - Attributes whose value is a string that is too large to be stored
//     inline.
//
// rule_input only contains the labels that are referenced by these
// attributes. Locations, rule outputs and the contents of package
// groups are not emitted.
type protoTargetConverter struct {
	context    context.Context
	listReader model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_starlark_pb.ValueListView]]
	dictReader model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_starlark_pb.Dict_EntryNodeView]]
}

func (pc *protoTargetConverter) convertTarget(targetLabel label.CanonicalLabel, definition model_core.Message[model_starlark_pb.Target_DefinitionView, object.LocalReference], publicAttrNames []string) (*build_pb.Target, error) {
	name := proto.String(targetLabel.String())
	switch definition.Message.WhichKind() {
	case model_starlark_pb.Target_Definition_Alias_case:
		rule := &build_pb.Rule{
			Name:      name,
			RuleClass: proto.String("alias"),
		}
		pc.appendAttr(rule, "actual", model_core.Nested(definition, definition.Message.GetAlias().GetActual()))
		return newRuleTarget(rule), nil
	case model_starlark_pb.Target_Definition_LabelSetting_case:
		labelSetting := definition.Message.GetLabelSetting()
		rule := &build_pb.Rule{
			Name:      name,
			RuleClass: proto.String("label_setting"),
		}
		if labelSetting.GetFlag() {
			rule.RuleClass = proto.String("label_flag")
		}
		if l := labelSetting.GetBuildSettingDefault(); l != "" {
			l = canonicalizeProtoLabel(l)
			rule.Attribute = append(rule.Attribute, &build_pb.Attribute{
				Name:                proto.String("build_setting_default"),
				Type:                build_pb.Attribute_LABEL.Enum(),
				StringValue:         proto.String(l),
				ExplicitlySpecified: proto.Bool(true),
			})
			rule.RuleInput = append(rule.RuleInput, l)
		}
		return newRuleTarget(rule), nil
	case model_starlark_pb.Target_Definition_PackageGroup_case:
		return &build_pb.Target{
			Type: build_pb.Target_PACKAGE_GROUP.Enum(),
			PackageGroup: &build_pb.PackageGroup{
				Name:                 name,
				IncludedPackageGroup: definition.Message.GetPackageGroup().GetIncludePackageGroups().ToSlice(),
			},
		}, nil
	case model_starlark_pb.Target_Definition_PredeclaredOutputFileTarget_case:
		generatingRule := targetLabel.String()
		if ownerTargetName, err := label.NewTargetName(definition.Message.GetPredeclaredOutputFileTarget().GetOwnerTargetName()); err == nil {
			generatingRule = targetLabel.GetCanonicalPackage().AppendTargetName(ownerTargetName).String()
		}
		return &build_pb.Target{
			Type: build_pb.Target_GENERATED_FILE.Enum(),
			GeneratedFile: &build_pb.GeneratedFile{
				Name:           name,
				GeneratingRule: proto.String(generatingRule),
			},
		}, nil
	case model_starlark_pb.Target_Definition_RuleTarget_case:
		ruleTarget := definition.Message.GetRuleTarget()
		ruleIdentifier, err := label.NewCanonicalStarlarkIdentifier(ruleTarget.GetRuleIdentifier())
		if err != nil {
			return nil, err
		}
		rule := &build_pb.Rule{
			Name:      name,
			RuleClass: proto.String(ruleIdentifier.GetStarlarkIdentifier().String()),
		}
		if publicAttrValues := ruleTarget.GetPublicAttrValues(); publicAttrValues.Len() == len(publicAttrNames) {
			for i, publicAttrValue := range publicAttrValues.All() {
				if valueParts := publicAttrValue.GetValueParts(); valueParts.Len() == 1 {
					pc.appendAttr(rule, publicAttrNames[i], model_core.Nested(definition, valueParts.At(0)))
				}
			}
		}
		if tags := ruleTarget.GetTags(); tags.Len() > 0 {
			rule.Attribute = append(rule.Attribute, &build_pb.Attribute{
				Name:                proto.String("tags"),
				Type:                build_pb.Attribute_STRING_LIST.Enum(),
				StringListValue:     tags.ToSlice(),
				ExplicitlySpecified: proto.Bool(true),
			})
		}
		slices.SortFunc(rule.Attribute, func(a, b *build_pb.Attribute) int {
			return strings.Compare(a.GetName(), b.GetName())
		})
		return newRuleTarget(rule), nil
	case model_starlark_pb.Target_Definition_SourceFileTarget_case:
		return &build_pb.Target{
			Type: build_pb.Target_SOURCE_FILE.Enum(),
			SourceFile: &build_pb.SourceFile{
				Name: name,
			},
		}, nil
	case model_starlark_pb.Target_Definition_TestSuite_case:
		rule := &build_pb.Rule{
			Name:      name,
			RuleClass: proto.String("test_suite"),
		}
		if tags := model_starlark.GetTestSuiteTags(definition.Message.GetTestSuite()); len(tags) > 0 {
			rule.Attribute = append(rule.Attribute, &build_pb.Attribute{
				Name:                proto.String("tags"),
				Type:                build_pb.Attribute_STRING_LIST.Enum(),
				StringListValue:     tags,
				ExplicitlySpecified: proto.Bool(true),
			})
		}
		return newRuleTarget(rule), nil
	default:
		return nil, errUnknownTargetKind
	}
}

var errUnknownTargetKind = errors.New("unknown target kind")

func newRuleTarget(rule *build_pb.Rule) *build_pb.Target {
	slices.Sort(rule.RuleInput)
	rule.RuleInput = slices.Compact(rule.RuleInput)
	return &build_pb.Target{
		Type: build_pb.Target_RULE.Enum(),
		Rule: rule,
	}
}

// canonicalizeProtoLabel converts a label contained in the value of an
// attribute to the form in which labels of targets are printed. If the
// label cannot be converted, it is returned as is.
func canonicalizeProtoLabel(s string) string {
	resolvedLabel, err := label.NewResolvedLabel(s)
	if err != nil {
		return s
	}
	canonicalLabel, err := resolvedLabel.AsCanonical()
	if err != nil {
		return s
	}
	return canonicalLabel.String()
}

// appendAttr appends an attribute to a rule if its value has a type
// that can be represented, and is not wrapped in select().
func (pc *protoTargetConverter) appendAttr(rule *build_pb.Rule, name string, group model_core.Message[model_starlark_pb.Select_GroupView, object.LocalReference]) {
	if !group.Message.GetConditions().IsEmpty() || !group.Message.GetNoMatchValue().IsSet() {
		return
	}
	attr, labels, ok := pc.convertValue(model_core.Nested(group, group.Message.GetNoMatchValue()))
	if !ok {
		return
	}
	attr.Name = proto.String(name)
	attr.ExplicitlySpecified = proto.Bool(true)
	rule.Attribute = append(rule.Attribute, attr)
	rule.RuleInput = append(rule.RuleInput, labels...)
}

// getInlineString returns the value of a string, if it is stored
// inline.
func getInlineString(value model_starlark_pb.ValueView) (string, bool) {
	contents := value.GetStr()
	switch contents.WhichLevel() {
	case model_filesystem_pb.MaybeInlineFileContents_Level_not_set_case, model_filesystem_pb.MaybeInlineFileContents_ContentsInline_case:
		return string(contents.GetContentsInline()), true
	default:
		return "", false
	}
}

// convertValue converts the value of an attribute to an Attribute
// message having its type and value set. It also returns the labels
// contained in the value.
func (pc *protoTargetConverter) convertValue(value model_core.Message[model_starlark_pb.ValueView, object.LocalReference]) (*build_pb.Attribute, []string, bool) {
	switch value.Message.WhichKind() {
	case model_starlark_pb.Value_Bool_case:
		b := value.Message.GetBool()
		i := int32(0)
		if b {
			i = 1
		}
		return &build_pb.Attribute{
			Type:         build_pb.Attribute_BOOLEAN.Enum(),
			BooleanValue: proto.Bool(b),
			IntValue:     proto.Int32(i),
		}, nil, true
	case model_starlark_pb.Value_Int_case:
		i := model_starlark.DecodeInt(value.Message.GetInt())
		if !i.IsInt64() || i.Int64() < math.MinInt32 || i.Int64() > math.MaxInt32 {
			return nil, nil, false
		}
		return &build_pb.Attribute{
			Type:     build_pb.Attribute_INTEGER.Enum(),
			IntValue: proto.Int32(int32(i.Int64())),
		}, nil, true
	case model_starlark_pb.Value_Label_case:
		l := canonicalizeProtoLabel(value.Message.GetLabel())
		return &build_pb.Attribute{
			Type:        build_pb.Attribute_LABEL.Enum(),
			StringValue: proto.String(l),
		}, []string{l}, true
	case model_starlark_pb.Value_Str_case:
		s, ok := getInlineString(value.Message)
		if !ok {
			return nil, nil, false
		}
		return &build_pb.Attribute{
			Type:        build_pb.Attribute_STRING.Enum(),
			StringValue: proto.String(s),
		}, nil, true
	case model_starlark_pb.Value_List_case:
		// Determine the type of the list from its elements,
		// which must either all be strings or all be labels.
		elementKind := model_starlark_pb.Value_Kind_not_set_case
		var elements []string
		var errIter error
		for element := range model_starlark.AllListLeafElements(pc.context, pc.listReader, model_core.Nested(value, value.Message.GetList().GetElements()), &errIter) {
			kind := element.Message.WhichKind()
			if len(elements) == 0 {
				elementKind = kind
			} else if kind != elementKind {
				return nil, nil, false
			}
			switch kind {
			case model_starlark_pb.Value_Label_case:
				elements = append(elements, canonicalizeProtoLabel(element.Message.GetLabel()))
			case model_starlark_pb.Value_Str_case:
				s, ok := getInlineString(element.Message)
				if !ok {
					return nil, nil, false
				}
				elements = append(elements, s)
			default:
				return nil, nil, false
			}
		}
		if errIter != nil || len(elements) == 0 {
			return nil, nil, false
		}
		if elementKind == model_starlark_pb.Value_Label_case {
			return &build_pb.Attribute{
				Type:            build_pb.Attribute_LABEL_LIST.Enum(),
				StringListValue: elements,
			}, elements, true
		}
		return &build_pb.Attribute{
			Type:            build_pb.Attribute_STRING_LIST.Enum(),
			StringListValue: elements,
		}, nil, true
	case model_starlark_pb.Value_Dict_case:
		var entries []*build_pb.StringDictEntry
		var errIter error
		for key, value := range model_starlark.AllDictLeafEntries(pc.context, pc.dictReader, model_core.Nested(value, value.Message.GetDict()), &errIter) {
			if key.Message.WhichKind() != model_starlark_pb.Value_Str_case || value.Message.WhichKind() != model_starlark_pb.Value_Str_case {
				return nil, nil, false
			}
			keyString, ok := getInlineString(key.Message)
			if !ok {
				return nil, nil, false
			}
			valueString, ok := getInlineString(value.Message)
			if !ok {
				return nil, nil, false
			}
			entries = append(entries, &build_pb.StringDictEntry{
				Key:   proto.String(keyString),
				Value: proto.String(valueString),
			})
		}
		if errIter != nil || len(entries) == 0 {
			return nil, nil, false
		}
		return &build_pb.Attribute{
			Type:            build_pb.Attribute_STRING_DICT.Enum(),
			StringDictValue: entries,
		}, nil, true
	default:
		return nil, nil, false
	}
}
