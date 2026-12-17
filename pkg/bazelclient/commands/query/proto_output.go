package query

import (
	"context"
	"errors"
	"fmt"
	"io"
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

	"google.golang.org/protobuf/encoding/protodelim"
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
//   - Attributes whose value is a select() expression, or the
//     concatenation of one with another value.
//   - Attributes whose value is an empty list or dict, a list that
//     does not consist solely of strings or of labels, a dict that
//     does not map strings to strings, an integer that does not fit in
//     32 bits, or None.
//   - Attributes whose value is a string that is too large to be stored
//     inline.
//
// Unlike Bazel, tristate attrs are written as INTEGER, as Bonanza has
// no tristate type.
//
// Like in Bazel, private attributes that were set by the initializer of
// a rule are emitted as well, with the leading underscore of their
// names replaced by a dollar sign.
//
// Of the attributes of rule targets that are not stored as attribute
// values, only tags are emitted. This means that
// exec_compatible_with, target_compatible_with, visibility and other
// inheritable attributes are omitted, as are the build setting
// defaults of Starlark rules and the tests of test suites.
//
// rule_input and rule_output only contain the labels that are
// referenced by the attributes that are emitted, and the predeclared
// outputs declared using rule(outputs = ...). Unlike Bazel, which lists
// outputs in the order in which they are created, rule_output is
// sorted. Locations and the package specifications of package groups
// are not emitted.
type protoTargetConverter struct {
	context    context.Context
	listReader model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_starlark_pb.ValueListView]]
	dictReader model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_starlark_pb.Dict_EntryNodeView]]
}

// convertTarget converts the definition of a single target. For rule
// targets, attrNames, publicOutputAttrNames and
// publicPredeclaredOutputAttrNames need to be set to the fields of
// QueryTarget having the same names.
func (pc *protoTargetConverter) convertTarget(targetLabel label.CanonicalLabel, definition model_core.Message[model_starlark_pb.Target_DefinitionView, object.LocalReference], attrNames, publicOutputAttrNames, publicPredeclaredOutputAttrNames []string) (*build_pb.Target, error) {
	name := proto.String(targetLabel.String())
	switch definition.Message.WhichKind() {
	case model_starlark_pb.Target_Definition_Alias_case:
		rule := &build_pb.Rule{
			Name:      name,
			RuleClass: proto.String("alias"),
		}
		if err := pc.appendAttr(rule, "actual", model_core.Nested(definition, definition.Message.GetAlias().GetActual()), protoAttrKindInput); err != nil {
			return nil, err
		}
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
			l, err := canonicalizeProtoLabel(l)
			if err != nil {
				return nil, err
			}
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
		ownerTargetNameStr := definition.Message.GetPredeclaredOutputFileTarget().GetOwnerTargetName()
		ownerTargetName, err := label.NewTargetName(ownerTargetNameStr)
		if err != nil {
			return nil, fmt.Errorf("invalid owner target name %#v: %w", ownerTargetNameStr, err)
		}
		return &build_pb.Target{
			Type: build_pb.Target_GENERATED_FILE.Enum(),
			GeneratedFile: &build_pb.GeneratedFile{
				Name:           name,
				GeneratingRule: proto.String(targetLabel.GetCanonicalPackage().AppendTargetName(ownerTargetName).String()),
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
		attrValues := ruleTarget.GetAttrValues()
		if attrValues.Len() != len(attrNames) {
			return nil, fmt.Errorf("rule target has %d attr values, while %d attr names were provided", attrValues.Len(), len(attrNames))
		}
		for i, attrValue := range attrValues.All() {
			name := attrNames[i]
			if valueParts := attrValue.GetValueParts(); valueParts.Len() == 1 {
				kind := protoAttrKindInput
				if slices.Contains(publicOutputAttrNames, name) {
					kind = protoAttrKindOutput
				} else if slices.Contains(publicPredeclaredOutputAttrNames, name) {
					kind = protoAttrKindPredeclaredOutput
				}
				protoName := name
				if privateName, ok := strings.CutPrefix(name, "_"); ok {
					// Bazel's native name of a
					// private attribute.
					protoName = "$" + privateName
				}
				if err := pc.appendAttr(rule, protoName, model_core.Nested(definition, valueParts.At(0)), kind); err != nil {
					return nil, err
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
		return nil, errors.New("unknown target kind")
	}
}

func newRuleTarget(rule *build_pb.Rule) *build_pb.Target {
	slices.Sort(rule.RuleInput)
	rule.RuleInput = slices.Compact(rule.RuleInput)
	slices.Sort(rule.RuleOutput)
	rule.RuleOutput = slices.Compact(rule.RuleOutput)
	return &build_pb.Target{
		Type: build_pb.Target_RULE.Enum(),
		Rule: rule,
	}
}

// canonicalizeProtoLabel converts a label contained in the value of an
// attribute to the form in which labels of targets are printed. Like
// the evaluation of queries following dependencies, this fails if the
// label refers to a repo that does not exist.
func canonicalizeProtoLabel(s string) (string, error) {
	resolvedLabel, err := label.NewResolvedLabel(s)
	if err != nil {
		return "", fmt.Errorf("invalid label %#v: %w", s, err)
	}
	canonicalLabel, err := resolvedLabel.AsCanonical()
	if err != nil {
		return "", fmt.Errorf("invalid label %#v: %w", s, err)
	}
	return canonicalLabel.String(), nil
}

// protoAttrKind indicates how the value of an attribute is written by
// appendAttr().
type protoAttrKind int

const (
	// The attribute is written, and its labels are listed in
	// rule_input.
	protoAttrKindInput protoAttrKind = iota
	// The attribute is declared using attr.output() or
	// attr.output_list(). It is written as OUTPUT or OUTPUT_LIST,
	// and its labels are listed in rule_output.
	protoAttrKindOutput
	// The attribute corresponds to a predeclared output declared
	// using rule(outputs = ...). Like Bazel, its label is only
	// listed in rule_output, as it can't be set by the user.
	protoAttrKindPredeclaredOutput
)

// appendAttr appends an attribute to a rule if its value has a type
// that can be represented, and is not wrapped in select().
func (pc *protoTargetConverter) appendAttr(rule *build_pb.Rule, name string, group model_core.Message[model_starlark_pb.Select_GroupView, object.LocalReference], kind protoAttrKind) error {
	if !group.Message.GetConditions().IsEmpty() || !group.Message.GetNoMatchValue().IsSet() {
		return nil
	}
	attr, labels, err := pc.convertValue(model_core.Nested(group, group.Message.GetNoMatchValue()))
	if err != nil || attr == nil {
		return err
	}
	attr.Name = proto.String(name)
	attr.ExplicitlySpecified = proto.Bool(true)
	switch kind {
	case protoAttrKindInput:
		rule.RuleInput = append(rule.RuleInput, labels...)
	case protoAttrKindOutput:
		// The values of outputs are stored as labels. Like
		// Bazel, write them as outputs.
		switch attr.GetType() {
		case build_pb.Attribute_LABEL:
			attr.Type = build_pb.Attribute_OUTPUT.Enum()
		case build_pb.Attribute_LABEL_LIST:
			attr.Type = build_pb.Attribute_OUTPUT_LIST.Enum()
		default:
			return fmt.Errorf("value of output attribute %#v is not a label or a list of labels", name)
		}
		rule.RuleOutput = append(rule.RuleOutput, labels...)
	case protoAttrKindPredeclaredOutput:
		rule.RuleOutput = append(rule.RuleOutput, labels...)
		return nil
	default:
		panic("unknown attribute kind")
	}
	rule.Attribute = append(rule.Attribute, attr)
	return nil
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
// contained in the value. If the type of the value can't be derived
// from it, or can't be represented by build.proto, no Attribute
// message is returned, causing the attribute to be omitted. This is
// also the case for strings that are too large to be stored inline, as
// their contents are not loaded.
func (pc *protoTargetConverter) convertValue(value model_core.Message[model_starlark_pb.ValueView, object.LocalReference]) (*build_pb.Attribute, []string, error) {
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
		}, nil, nil
	case model_starlark_pb.Value_Int_case:
		i := model_starlark.DecodeInt(value.Message.GetInt())
		if !i.IsInt64() || i.Int64() < math.MinInt32 || i.Int64() > math.MaxInt32 {
			return nil, nil, nil
		}
		return &build_pb.Attribute{
			Type:     build_pb.Attribute_INTEGER.Enum(),
			IntValue: proto.Int32(int32(i.Int64())),
		}, nil, nil
	case model_starlark_pb.Value_Label_case:
		l, err := canonicalizeProtoLabel(value.Message.GetLabel())
		if err != nil {
			return nil, nil, err
		}
		return &build_pb.Attribute{
			Type:        build_pb.Attribute_LABEL.Enum(),
			StringValue: proto.String(l),
		}, []string{l}, nil
	case model_starlark_pb.Value_Str_case:
		s, ok := getInlineString(value.Message)
		if !ok {
			return nil, nil, nil
		}
		return &build_pb.Attribute{
			Type:        build_pb.Attribute_STRING.Enum(),
			StringValue: proto.String(s),
		}, nil, nil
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
				return nil, nil, nil
			}
			switch kind {
			case model_starlark_pb.Value_Label_case:
				l, err := canonicalizeProtoLabel(element.Message.GetLabel())
				if err != nil {
					return nil, nil, err
				}
				elements = append(elements, l)
			case model_starlark_pb.Value_Str_case:
				s, ok := getInlineString(element.Message)
				if !ok {
					return nil, nil, nil
				}
				elements = append(elements, s)
			default:
				return nil, nil, nil
			}
		}
		if errIter != nil {
			return nil, nil, errIter
		}
		if len(elements) == 0 {
			return nil, nil, nil
		}
		if elementKind == model_starlark_pb.Value_Label_case {
			return &build_pb.Attribute{
				Type:            build_pb.Attribute_LABEL_LIST.Enum(),
				StringListValue: elements,
			}, elements, nil
		}
		return &build_pb.Attribute{
			Type:            build_pb.Attribute_STRING_LIST.Enum(),
			StringListValue: elements,
		}, nil, nil
	case model_starlark_pb.Value_Dict_case:
		var entries []*build_pb.StringDictEntry
		var errIter error
		for key, value := range model_starlark.AllDictLeafEntries(pc.context, pc.dictReader, model_core.Nested(value, value.Message.GetDict()), &errIter) {
			if key.Message.WhichKind() != model_starlark_pb.Value_Str_case || value.Message.WhichKind() != model_starlark_pb.Value_Str_case {
				return nil, nil, nil
			}
			keyString, ok := getInlineString(key.Message)
			if !ok {
				return nil, nil, nil
			}
			valueString, ok := getInlineString(value.Message)
			if !ok {
				return nil, nil, nil
			}
			entries = append(entries, &build_pb.StringDictEntry{
				Key:   proto.String(keyString),
				Value: proto.String(valueString),
			})
		}
		if errIter != nil {
			return nil, nil, errIter
		}
		if len(entries) == 0 {
			return nil, nil, nil
		}
		return &build_pb.Attribute{
			Type:            build_pb.Attribute_STRING_DICT.Enum(),
			StringDictValue: entries,
		}, nil, nil
	default:
		// Other types of values, such as None, structs and
		// functions, can't be represented by build.proto.
		return nil, nil, nil
	}
}

// protoTargetWriter writes Target messages in the format used by
// --output=proto, where they are stored in a single QueryResult
// message, or by --output=streamed_proto, where, like in Bazel, each
// of them is written as a length-delimited message.
type protoTargetWriter struct {
	w        io.Writer
	streamed bool

	queryResult build_pb.QueryResult
}

func (pw *protoTargetWriter) writeTarget(target *build_pb.Target) error {
	if pw.streamed {
		_, err := protodelim.MarshalTo(pw.w, target)
		return err
	}
	pw.queryResult.Target = append(pw.queryResult.Target, target)
	return nil
}

// finish writes the QueryResult message containing all targets, if
// targets are not streamed.
func (pw *protoTargetWriter) finish() error {
	if pw.streamed {
		return nil
	}
	data, err := proto.Marshal(&pw.queryResult)
	if err != nil {
		return err
	}
	_, err = pw.w.Write(data)
	return err
}
