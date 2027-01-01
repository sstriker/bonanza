package build

import (
	"strings"
	"testing"

	"bonanza.build/pkg/bazelclient/formatted"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/render"
	browser_pb "bonanza.build/pkg/proto/browser"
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

func TestMessageFormatterFormatMessageDescription(t *testing.T) {
	reference := util.Must(model_core.NewDecodable(
		object.MustNewSHA256V1LocalReference("185e3ff1d1d2c9fd0a5b27bf4c9fe3f3a1f5f4f2f1a4d8c2b6e0a9d7c5b3a191", 100, 0, 0, 0),
		/* decodingParameters = */ nil,
	))
	description := model_evaluation.MessageDescription{
		Segments: []model_evaluation.MessageDescriptionSegment{
			{Text: "Executing action "},
			{
				Text:    model_core.DecodableLocalReferenceToString(reference),
				IsField: true,
				Link: &render.LinkTarget{
					Reference:  reference,
					ObjectType: "bonanza.model.command.Action",
				},
			},
			{Text: " of "},
			{Text: "//foo", IsField: true},
		},
	}
	format := func(browser *browserLinker) string {
		mf := messageFormatter{
			browser:          browser,
			objectPathPrefix: []string{"object"},
		}
		var sb strings.Builder
		_, err := formatted.WriteVT100(mf.formatMessageDescription(description), &sb)
		require.NoError(t, err)
		return sb.String()
	}

	t.Run("WithBrowser", func(t *testing.T) {
		require.Equal(
			t,
			"Executing action \x1b]8;;https://bonanza.example.com/object/GF4_8dHSyf0KWye_TJ_j86H19PLxpNjCtuCp18WzoZFkAAAAAAAAAA./bonanza.model.command.Action#encoders=\x1b\\\x1b[1mGF4_8dHS...\x1b]8;;\x1b\\\x1b[22m of \x1b[1m//foo\x1b[22m",
			format(newBrowserLinker("https://bonanza.example.com/", &browser_pb.LinkedEncodersBuilder{})),
		)
	})

	t.Run("WithoutBrowser", func(t *testing.T) {
		require.Equal(
			t,
			"Executing action \x1b[1mGF4_8dHS...\x1b[22m of \x1b[1m//foo\x1b[22m",
			format(nil),
		)
	})
}
