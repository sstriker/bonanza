package build

import (
	"strings"
	"testing"

	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/render"
	browser_pb "bonanza.build/pkg/proto/browser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func plainText(t *testing.T, n formatted.Node) string {
	var sb strings.Builder
	_, err := formatted.WritePlainText(n, &sb)
	require.NoError(t, err)
	return sb.String()
}

func TestMessageFormatter(t *testing.T) {
	var mf messageFormatter
	doc := render.Sequence(
		render.Concat(render.Styled(render.RoleCallee, "struct"), render.Text("(")),
		render.Text(")"),
		[]render.Doc{
			render.Concat(render.Styled(render.RoleFieldName, "a"), render.Text(" = "), render.Styled(render.RoleLiteral, `"xxxxxxxxxx"`)),
			render.Concat(render.Styled(render.RoleFieldName, "b"), render.Text(" = "), render.Styled(render.RoleReference, `"0123456789abcdef"`)),
		},
		true,
		false,
	)

	t.Run("SingleLine", func(t *testing.T) {
		require.Equal(
			t,
			`struct(a = "xxxxxxxxxx", b = "01234567...")`,
			plainText(t, mf.formatSingleLine(doc)),
		)
	})

	t.Run("MultiLine", func(t *testing.T) {
		// Sequences that don't fit should be spread across
		// multiple lines, using the provided indentation.
		require.Equal(
			t,
			"struct(\n  a = \"xxxxxxxxxx\",\n  b = \"01234567...\",\n)\n",
			plainText(t, FormatDoc(doc, 20, "  ")),
		)
		require.Equal(
			t,
			"struct(a = \"xxxxxxxxxx\", b = \"01234567...\")\n",
			plainText(t, FormatDoc(doc, 80, "  ")),
		)
	})
}

func TestMessageFormatterFormatKeyDescription(t *testing.T) {
	registry := util.Must(reflection.NewRegistry(model_analysis_pb.AnalysisFileDescriptor))
	describeKey := func(browserURL string, key protorecord.PayloadBuilder, name string) string {
		descriptor, ok := registry.FindMessageByName(name)
		require.True(t, ok)
		message := model_core.NewMessage[reflection.DynamicMessage, object.LocalReference](
			util.Must(reflection.ParseDynamicMessage(
				descriptor,
				util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](key))),
				protorecord.UnknownLinkTableSize,
			)),
			object.OutgoingReferencesList[object.LocalReference]{
				object.MustNewSHA256V1LocalReference("185e3ff1d1d2c9fd0a5b27bf4c9fe3f3a1f5f4f2f1a4d8c2b6e0a9d7c5b3a191", 100, 0, 0, 0),
			},
		)
		description, ok, err := model_evaluation.DescribeKey(message.Message)
		require.NoError(t, err)
		require.True(t, ok)
		mf := &messageFormatter{
			renderer:         render.Renderer{Pretty: true, Registry: registry},
			browser:          newBrowserLinker(browserURL, &browser_pb.LinkedEncodersBuilder{}),
			objectPathPrefix: []string{"object"},
		}
		var sb strings.Builder
		_, err = formatted.WriteVT100(mf.formatKeyDescription(description, message), &sb)
		require.NoError(t, err)
		return sb.String()
	}
	reference := (&model_core_pb.DecodableReferenceBuilder{}).SetReference(new(model_core_pb.Reference(0))).Build()
	rawActionResultKey := (&model_analysis_pb.RawActionResult_KeyBuilder{}).
		SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
			SetActionReference(reference).
			Build())

	t.Run("WithoutFields", func(t *testing.T) {
		// The description is the same for all actions. Let it
		// link to the action.
		require.Equal(
			t,
			"\x1b]8;;https://bonanza.example.com/object/GF4_8dHSyf0KWye_TJ_j86H19PLxpNjCtuCp18WzoZFkAAAAAAAAAA./bonanza.model.command.Action#encoders=\x1b\\Executing action\x1b]8;;\x1b\\",
			describeKey("https://bonanza.example.com/", rawActionResultKey, "bonanza.model.analysis.RawActionResult.Key"),
		)
	})

	t.Run("WithFields", func(t *testing.T) {
		// Descriptions containing fields already identify the
		// key, even if the key refers to objects.
		require.Equal(
			t,
			"Configuring rule \x1b[1m@@rules+//:defs.bzl%my_rule\x1b[22m",
			describeKey(
				"https://bonanza.example.com/",
				(&model_analysis_pb.ConfiguredRule_KeyBuilder{}).
					SetIdentifier("@@rules+//:defs.bzl%my_rule").
					SetConfigurationReference(reference),
				"bonanza.model.analysis.ConfiguredRule.Key",
			),
		)
	})

	t.Run("WithoutBrowser", func(t *testing.T) {
		require.Equal(t, "Executing action", describeKey("", rawActionResultKey, "bonanza.model.analysis.RawActionResult.Key"))
	})
}
