package query

import (
	"bufio"
	"bytes"
	"io"
	"math/big"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	build_pb "github.com/bazelbuild/buildtools/build_proto"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/proto"
)

func newStringValue(s string) *model_starlark_pb.ValueBuilder {
	return (&model_starlark_pb.ValueBuilder{}).SetStr(
		(&model_filesystem_pb.MaybeInlineFileContentsBuilder{}).SetContentsInline([]byte(s)).Build(),
	)
}

func newListValue(elements ...*model_starlark_pb.ValueBuilder) *model_starlark_pb.ValueBuilder {
	leaves := make([]*model_starlark_pb.ValueListBuilder, 0, len(elements))
	for _, element := range elements {
		leaves = append(leaves, (&model_starlark_pb.ValueListBuilder{}).SetLeaf(element.Build()))
	}
	return (&model_starlark_pb.ValueBuilder{}).SetList(
		(&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).SetElements(protorecord.BuildAll(leaves)).Build(),
	)
}

func newAttrValue(value *model_starlark_pb.ValueBuilder, conditions ...string) protorecord.Built[model_starlark_pb.RuleTarget_AttrValueView] {
	group := (&model_starlark_pb.Select_GroupBuilder{}).SetNoMatchValue(value.Build())
	if len(conditions) > 0 {
		var conditionLeaves []protorecord.Built[model_starlark_pb.Select_ConditionView]
		for _, condition := range conditions {
			conditionLeaves = append(conditionLeaves, (&model_starlark_pb.Select_ConditionBuilder{}).
				SetConditionIdentifier(condition).
				SetValue(value.Build()).
				Build())
		}
		group.SetConditions(protorecord.BuildRepeatedMessage(conditionLeaves...))
	}
	return (&model_starlark_pb.RuleTarget_AttrValueBuilder{}).
		SetValueParts(protorecord.BuildRepeatedMessage(group.Build())).
		Build()
}

func TestProtoTargetConverter(t *testing.T) {
	pc := protoTargetConverter{context: t.Context()}
	convertWithOutputs := func(targetLabel string, definition *model_starlark_pb.Target_DefinitionBuilder, attrNames, publicOutputAttrNames, publicPredeclaredOutputAttrNames []string) *build_pb.Target {
		target, err := pc.convertTarget(
			util.Must(label.NewCanonicalLabel(targetLabel)),
			model_core.NewSimpleMessage[object.LocalReference](protorecord.ToView(definition.Build())),
			attrNames,
			publicOutputAttrNames,
			publicPredeclaredOutputAttrNames,
		)
		require.NoError(t, err)

		// The resulting message must be valid, meaning that all
		// required fields are set.
		data, err := proto.Marshal(target)
		require.NoError(t, err)
		var parsed build_pb.Target
		require.NoError(t, proto.Unmarshal(data, &parsed))
		return target
	}
	convert := func(targetLabel string, definition *model_starlark_pb.Target_DefinitionBuilder, attrNames ...string) *build_pb.Target {
		return convertWithOutputs(targetLabel, definition, attrNames, nil, nil)
	}

	t.Run("RuleTarget", func(t *testing.T) {
		// Only attributes whose types can be derived from their
		// values and that don't use select() are emitted. Like
		// Bazel, this includes private attributes that were set
		// by the rule's initializer, whose names start with a
		// dollar sign. Private attributes that were not set are
		// omitted.
		testutil.RequireEqualProto(t, &build_pb.Target{
			Type: build_pb.Target_RULE.Enum(),
			Rule: &build_pb.Rule{
				Name:      proto.String("@@main+//foo:bar"),
				RuleClass: proto.String("go_library"),
				Attribute: []*build_pb.Attribute{
					{
						Name:                proto.String("$private"),
						Type:                build_pb.Attribute_LABEL.Enum(),
						StringValue:         proto.String("@@main+//baz:private"),
						ExplicitlySpecified: proto.Bool(true),
					},
					{
						Name:                proto.String("deps"),
						Type:                build_pb.Attribute_LABEL_LIST.Enum(),
						StringListValue:     []string{"@@main+//baz:qux", "@@other+//:lib"},
						ExplicitlySpecified: proto.Bool(true),
					},
					{
						Name:                proto.String("importpath"),
						Type:                build_pb.Attribute_STRING.Enum(),
						StringValue:         proto.String("example.com/foo/bar"),
						ExplicitlySpecified: proto.Bool(true),
					},
					{
						Name:                proto.String("srcs"),
						Type:                build_pb.Attribute_LABEL.Enum(),
						StringValue:         proto.String("@@main+//foo:bar.go"),
						ExplicitlySpecified: proto.Bool(true),
					},
					{
						Name:                proto.String("tags"),
						Type:                build_pb.Attribute_STRING_LIST.Enum(),
						StringListValue:     []string{"manual"},
						ExplicitlySpecified: proto.Bool(true),
					},
				},
				RuleInput: []string{"@@main+//baz:private", "@@main+//baz:qux", "@@main+//foo:bar.go", "@@other+//:lib"},
			},
		}, convert(
			"@@main+//foo:bar",
			(&model_starlark_pb.Target_DefinitionBuilder{}).SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@rules_go+//go:def.bzl%go_library").
				SetAttrValues(protorecord.BuildRepeatedMessage(
					newAttrValue(newListValue(
						(&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//baz:qux"),
						(&model_starlark_pb.ValueBuilder{}).SetLabel("@@other+//:lib"),
					)),
					newAttrValue(newListValue()),
					newAttrValue(newStringValue("example.com/foo/bar")),
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build())),
					newAttrValue(newListValue(newStringValue("-x")), "@@main+//:linux"),
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//foo:bar.go")),
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//baz:private")),
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build())),
				)).
				SetTags(protorecord.BuildRepeatedString("manual")).
				Build()),
			"deps", "embed", "importpath", "importmap", "gc_goopts", "srcs", "_private", "_unset",
		))
	})

	t.Run("Values", func(t *testing.T) {
		// Booleans are also stored as integers, like in Bazel.
		// Integers that don't fit in 32 bits can't be
		// represented, and are omitted.
		testutil.RequireEqualProto(t, &build_pb.Target{
			Type: build_pb.Target_RULE.Enum(),
			Rule: &build_pb.Rule{
				Name:      proto.String("@@main+//foo:bar"),
				RuleClass: proto.String("my_rule"),
				Attribute: []*build_pb.Attribute{
					{
						Name:                proto.String("count"),
						Type:                build_pb.Attribute_INTEGER.Enum(),
						IntValue:            proto.Int32(-42),
						ExplicitlySpecified: proto.Bool(true),
					},
					{
						Name:                proto.String("env"),
						Type:                build_pb.Attribute_STRING_DICT.Enum(),
						StringDictValue:     []*build_pb.StringDictEntry{{Key: proto.String("FOO"), Value: proto.String("bar")}},
						ExplicitlySpecified: proto.Bool(true),
					},
					{
						Name:                proto.String("stamp"),
						Type:                build_pb.Attribute_BOOLEAN.Enum(),
						BooleanValue:        proto.Bool(true),
						IntValue:            proto.Int32(1),
						ExplicitlySpecified: proto.Bool(true),
					},
				},
			},
		}, convert(
			"@@main+//foo:bar",
			(&model_starlark_pb.Target_DefinitionBuilder{}).SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@main+//:defs.bzl%my_rule").
				SetAttrValues(protorecord.BuildRepeatedMessage(
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetInt(model_starlark.EncodeInt(big.NewInt(-42)))),
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetDict((&model_starlark_pb.DictBuilder{}).
						SetEntries(protorecord.BuildRepeatedMessage((&model_starlark_pb.Dict_EntryNodeBuilder{}).
							SetLeaf((&model_starlark_pb.Dict_EntryBuilder{}).
								SetKey(newStringValue("FOO").Build()).
								SetValue(newStringValue("bar").Build()).Build()).Build())).Build())),
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetInt(model_starlark.EncodeInt(big.NewInt(1<<40)))),
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetBool(true)),
				)).
				Build()),
			"count", "env", "size", "stamp",
		))
	})

	t.Run("Outputs", func(t *testing.T) {
		// Values of outputs are stored as labels. Like Bazel,
		// they should be written as outputs, and be listed in
		// rule_output instead of rule_input. Predeclared outputs
		// should only be listed in rule_output.
		testutil.RequireEqualProto(t, &build_pb.Target{
			Type: build_pb.Target_RULE.Enum(),
			Rule: &build_pb.Rule{
				Name:      proto.String("@@main+//foo:gen"),
				RuleClass: proto.String("genrule"),
				Attribute: []*build_pb.Attribute{
					{
						Name:                proto.String("out"),
						Type:                build_pb.Attribute_OUTPUT.Enum(),
						StringValue:         proto.String("@@main+//foo:gen.txt"),
						ExplicitlySpecified: proto.Bool(true),
					},
					{
						Name:                proto.String("outs"),
						Type:                build_pb.Attribute_OUTPUT_LIST.Enum(),
						StringListValue:     []string{"@@main+//foo:a.h", "@@main+//foo:b.h"},
						ExplicitlySpecified: proto.Bool(true),
					},
					{
						Name:                proto.String("srcs"),
						Type:                build_pb.Attribute_LABEL_LIST.Enum(),
						StringListValue:     []string{"@@main+//foo:in.txt"},
						ExplicitlySpecified: proto.Bool(true),
					},
				},
				RuleInput:  []string{"@@main+//foo:in.txt"},
				RuleOutput: []string{"@@main+//foo:a.h", "@@main+//foo:b.h", "@@main+//foo:gen.bin", "@@main+//foo:gen.txt"},
			},
		}, convertWithOutputs(
			"@@main+//foo:gen",
			(&model_starlark_pb.Target_DefinitionBuilder{}).SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@main+//:defs.bzl%genrule").
				SetAttrValues(protorecord.BuildRepeatedMessage(
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//foo:gen.bin")),
					newAttrValue((&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//foo:gen.txt")),
					newAttrValue(newListValue(
						(&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//foo:a.h"),
						(&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//foo:b.h"),
					)),
					newAttrValue(newListValue(
						(&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//foo:in.txt"),
					)),
				)).
				Build()),
			[]string{"bin", "out", "outs", "srcs"},
			[]string{"out", "outs"},
			[]string{"bin"},
		))
	})

	t.Run("Alias", func(t *testing.T) {
		testutil.RequireEqualProto(t, &build_pb.Target{
			Type: build_pb.Target_RULE.Enum(),
			Rule: &build_pb.Rule{
				Name:      proto.String("@@main+//foo:alias"),
				RuleClass: proto.String("alias"),
				Attribute: []*build_pb.Attribute{{
					Name:                proto.String("actual"),
					Type:                build_pb.Attribute_LABEL.Enum(),
					StringValue:         proto.String("@@main+//foo:bar"),
					ExplicitlySpecified: proto.Bool(true),
				}},
				RuleInput: []string{"@@main+//foo:bar"},
			},
		}, convert(
			"@@main+//foo:alias",
			(&model_starlark_pb.Target_DefinitionBuilder{}).SetAlias((&model_starlark_pb.AliasBuilder{}).
				SetActual((&model_starlark_pb.Select_GroupBuilder{}).
					SetNoMatchValue((&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//foo:bar").Build()).
					Build()).
				Build()),
		))
	})

	t.Run("Files", func(t *testing.T) {
		testutil.RequireEqualProto(t, &build_pb.Target{
			Type: build_pb.Target_SOURCE_FILE.Enum(),
			SourceFile: &build_pb.SourceFile{
				Name: proto.String("@@main+//foo:bar.go"),
			},
		}, convert(
			"@@main+//foo:bar.go",
			(&model_starlark_pb.Target_DefinitionBuilder{}).SetSourceFileTarget((&model_starlark_pb.SourceFileTargetBuilder{}).Build()),
		))
		testutil.RequireEqualProto(t, &build_pb.Target{
			Type: build_pb.Target_GENERATED_FILE.Enum(),
			GeneratedFile: &build_pb.GeneratedFile{
				Name:           proto.String("@@main+//foo:bar.pb.go"),
				GeneratingRule: proto.String("@@main+//foo:bar_proto"),
			},
		}, convert(
			"@@main+//foo:bar.pb.go",
			(&model_starlark_pb.Target_DefinitionBuilder{}).SetPredeclaredOutputFileTarget((&model_starlark_pb.PredeclaredOutputFileTargetBuilder{}).
				SetOwnerTargetName("bar_proto").
				Build()),
		))
	})

	t.Run("UnresolvedLabel", func(t *testing.T) {
		// Labels referring to repos that don't exist can't be
		// printed in canonical form, causing conversion to fail.
		_, err := pc.convertTarget(
			util.Must(label.NewCanonicalLabel("@@main+//foo:bar")),
			model_core.NewSimpleMessage[object.LocalReference](protorecord.ToView((&model_starlark_pb.Target_DefinitionBuilder{}).SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@rules_go+//go:def.bzl%go_library").
				SetAttrValues(protorecord.BuildRepeatedMessage(
					newAttrValue(newListValue(
						(&model_starlark_pb.ValueBuilder{}).SetLabel("@@[unknown repo 'missing']//:lib"),
					)),
				)).
				Build()).Build())),
			[]string{"deps"},
			nil,
			nil,
		)
		require.ErrorContains(t, err, "unknown repo 'missing'")
	})
}

func TestProtoTargetWriter(t *testing.T) {
	targets := []*build_pb.Target{
		{
			Type:       build_pb.Target_SOURCE_FILE.Enum(),
			SourceFile: &build_pb.SourceFile{Name: proto.String("@@main+//:a")},
		},
		{
			Type:       build_pb.Target_SOURCE_FILE.Enum(),
			SourceFile: &build_pb.SourceFile{Name: proto.String("@@main+//:b")},
		},
	}
	write := func(streamed bool) []byte {
		var buf bytes.Buffer
		pw := protoTargetWriter{w: &buf, streamed: streamed}
		for _, target := range targets {
			require.NoError(t, pw.writeTarget(target))
		}
		require.NoError(t, pw.finish())
		return buf.Bytes()
	}

	t.Run("Proto", func(t *testing.T) {
		// All targets should be written as a single
		// QueryResult message.
		var queryResult build_pb.QueryResult
		require.NoError(t, proto.Unmarshal(write(false), &queryResult))
		testutil.RequireEqualProto(t, &build_pb.QueryResult{Target: targets}, &queryResult)
	})

	t.Run("StreamedProto", func(t *testing.T) {
		// Each target should be written as a length-delimited
		// Target message.
		r := bufio.NewReader(bytes.NewReader(write(true)))
		for _, expectedTarget := range targets {
			var target build_pb.Target
			require.NoError(t, protodelim.UnmarshalFrom(r, &target))
			testutil.RequireEqualProto(t, expectedTarget, &target)
		}
		_, err := r.ReadByte()
		require.Equal(t, io.EOF, err)
	})
}
