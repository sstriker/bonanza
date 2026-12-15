package query

import (
	"testing"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	build_pb "github.com/bazelbuild/buildtools/build_proto"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/proto"
)

func TestGetQueryResultOrder(t *testing.T) {
	newQuery := func(s string) label.Query[label.ApparentTargetPattern] {
		return util.Must(label.NewQuery(s, label.NewApparentTargetPattern))
	}

	t.Run("Auto", func(t *testing.T) {
		// Like Bazel, only somepath() is printed in dependency
		// order by default, so that the path is printed from
		// start to end.
		require.Equal(t, model_analysis_pb.QueryResult_LABEL, getQueryResultOrder(arguments.OrderOutput_Auto, newQuery("deps(@foo//:a)")))
		require.Equal(t, model_analysis_pb.QueryResult_DEPENDENCIES, getQueryResultOrder(arguments.OrderOutput_Auto, newQuery("somepath(@foo//:a, @foo//:b)")))
		require.Equal(t, model_analysis_pb.QueryResult_LABEL, getQueryResultOrder(arguments.OrderOutput_Auto, newQuery("somepath(@foo//:a, @foo//:b) + @foo//:c")))
	})

	t.Run("Explicit", func(t *testing.T) {
		require.Equal(t, model_analysis_pb.QueryResult_LABEL, getQueryResultOrder(arguments.OrderOutput_No, newQuery("somepath(@foo//:a, @foo//:b)")))
		require.Equal(t, model_analysis_pb.QueryResult_DEPENDENCIES, getQueryResultOrder(arguments.OrderOutput_Deps, newQuery("deps(@foo//:a)")))
		require.Equal(t, model_analysis_pb.QueryResult_DEPENDENCIES, getQueryResultOrder(arguments.OrderOutput_Full, newQuery("deps(@foo//:a)")))
	})
}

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

func newPublicAttrValue(value *model_starlark_pb.ValueBuilder, conditions ...string) protorecord.Built[model_starlark_pb.RuleTarget_PublicAttrValueView] {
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
	return (&model_starlark_pb.RuleTarget_PublicAttrValueBuilder{}).
		SetValueParts(protorecord.BuildRepeatedMessage(group.Build())).
		Build()
}

func TestProtoTargetConverter(t *testing.T) {
	pc := protoTargetConverter{context: t.Context()}
	convert := func(targetLabel string, definition *model_starlark_pb.Target_DefinitionBuilder, publicAttrNames ...string) *build_pb.Target {
		target, err := pc.convertTarget(
			util.Must(label.NewCanonicalLabel(targetLabel)),
			model_core.NewSimpleMessage[object.LocalReference](protorecord.ToView(definition.Build())),
			publicAttrNames,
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

	t.Run("RuleTarget", func(t *testing.T) {
		// Only attributes whose types can be derived from their
		// values and that don't use select() are emitted.
		testutil.RequireEqualProto(t, &build_pb.Target{
			Type: build_pb.Target_RULE.Enum(),
			Rule: &build_pb.Rule{
				Name:      proto.String("@@main+//foo:bar"),
				RuleClass: proto.String("go_library"),
				Attribute: []*build_pb.Attribute{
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
				RuleInput: []string{"@@main+//baz:qux", "@@main+//foo:bar.go", "@@other+//:lib"},
			},
		}, convert(
			"@@main+//foo:bar",
			(&model_starlark_pb.Target_DefinitionBuilder{}).SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@rules_go+//go:def.bzl%go_library").
				SetPublicAttrValues(protorecord.BuildRepeatedMessage(
					newPublicAttrValue(newListValue(
						(&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//baz:qux"),
						(&model_starlark_pb.ValueBuilder{}).SetLabel("@@other+//:lib"),
					)),
					newPublicAttrValue(newListValue()),
					newPublicAttrValue(newStringValue("example.com/foo/bar")),
					newPublicAttrValue((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build())),
					newPublicAttrValue(newListValue(newStringValue("-x")), "@@main+//:linux"),
					newPublicAttrValue((&model_starlark_pb.ValueBuilder{}).SetLabel("@@main+//foo:bar.go")),
				)).
				SetTags(protorecord.BuildRepeatedString("manual")).
				Build()),
			"deps", "embed", "importpath", "importmap", "gc_goopts", "srcs",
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
}
