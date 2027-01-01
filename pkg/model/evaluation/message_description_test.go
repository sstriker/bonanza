package evaluation_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/codegen"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/render"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_description_pb "bonanza.build/pkg/proto/model/evaluation/description"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/reflect/protoreflect"
)

var analysisRegistry = func() *reflection.Registry {
	registry, err := reflection.NewRegistry(model_analysis_pb.AnalysisFileDescriptor, wellknown.WrappersFileDescriptor)
	if err != nil {
		panic(err)
	}
	return registry
}()

// analysisTestMessage creates a DynamicMessage containing the contents
// of a builder, whose type is declared in the analysis schema.
func analysisTestMessage(t *testing.T, fullName string, builder protorecord.PayloadBuilder) reflection.DynamicMessage {
	t.Helper()
	descriptor, ok := analysisRegistry.FindMessageByName(fullName)
	require.True(t, ok, fullName)
	message, err := reflection.ParseDynamicMessage(descriptor, util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](builder))), protorecord.UnknownLinkTableSize)
	require.NoError(t, err)
	return message
}

// messageIndex returns the index of a message declared in a file, so
// that fields of synthetic descriptors may refer to it.
func messageIndex(t *testing.T, file *reflection.FileDescriptor, fullName string) uint32 {
	t.Helper()
	index := uint32(0)
	for message := range file.Messages() {
		if message.FullName() == fullName {
			return index
		}
		index++
	}
	t.Fatalf("message %s not found", fullName)
	return 0
}

// newSyntheticMessage creates a descriptor of a message that is
// declared in a file of its own, having a given option set.
func newSyntheticMessage(t *testing.T, option reflection.Option[model_evaluation_description_pb.MessageDescriptionView], template string, data codegen.FileDescriptorData, dependencies ...*reflection.FileDescriptor) reflection.MessageDescriptor {
	t.Helper()
	// The last message in the file is the one carrying the option.
	message := &data.Messages[len(data.Messages)-1]
	message.Options = []codegen.OptionData{{
		Name:  option.Name(),
		Value: util.Must(protorecord.Marshal((&model_evaluation_description_pb.MessageDescriptionBuilder{}).SetTemplate(template).Build())),
	}}
	raw, _, err := codegen.MarshalFileDescriptor(&data)
	require.NoError(t, err)
	file := reflection.NewFileDescriptor(string(raw), dependencies...)
	return file.Message(len(data.Messages) - 1)
}

// newKeyMessageDescriptor creates a message descriptor for a key having
// a given key description template. The message contains a string
// field, a repeated string field, an enumeration field, a nested
// message containing a string field, a bytes field, and references to
// objects of both known and unknown types.
func newKeyMessageDescriptor(t *testing.T, template string) reflection.MessageDescriptor {
	decodableReferenceIndex := messageIndex(t, model_core_pb.CoreFileDescriptor, messagetype_pb.Name((model_core_pb.DecodableReferenceView{}).Type()))
	objectTypeOptions := []codegen.OptionData{{
		Name:  model_core_pb.ObjectTypeOption.Name(),
		Value: util.Must(protorecord.Marshal((model_command_pb.ActionView{}).Type())),
	}}
	return newSyntheticMessage(t, model_evaluation_description_pb.KeyDescriptionOption, template, codegen.FileDescriptorData{
		Messages: []codegen.MessageDescriptorData{
			{
				FullName: "key_description_test.Nested",
				Fields:   []codegen.FieldDescriptorData{{JSONName: "value", Number: 1, Kind: protoreflect.StringKind}},
			},
			{
				FullName: "key_description_test.Key",
				Fields: []codegen.FieldDescriptorData{
					{JSONName: "label", Number: 1, Kind: protoreflect.StringKind},
					{JSONName: "names", Number: 2, Kind: protoreflect.StringKind, IsList: true},
					{JSONName: "color", Number: 3, Kind: protoreflect.EnumKind, TypeIndex: 0},
					{JSONName: "nested", Number: 4, Kind: protoreflect.MessageKind, TypeIndex: 0},
					{JSONName: "data", Number: 5, Kind: protoreflect.BytesKind},
					{JSONName: "reference", Number: 6, Kind: protoreflect.MessageKind, TypeFile: 1, TypeIndex: decodableReferenceIndex, Options: objectTypeOptions},
					{JSONName: "references", Number: 7, Kind: protoreflect.MessageKind, IsList: true, TypeFile: 1, TypeIndex: decodableReferenceIndex, Options: objectTypeOptions},
					{JSONName: "untypedReference", Number: 8, Kind: protoreflect.MessageKind, TypeFile: 1, TypeIndex: decodableReferenceIndex},
				},
			},
		},
		Enums: []codegen.EnumDescriptorData{{
			Values: []codegen.EnumValueDescriptorData{
				{Name: "RED", Number: 0},
				{Name: "GREEN", Number: 1},
			},
		}},
	}, model_core_pb.CoreFileDescriptor)
}

// recordField is a field of a record that is constructed by tests.
type recordField struct {
	number  protorecord.FieldNumber
	payload []byte
	layout  protorecord.FieldLayout
}

// newRecord constructs a record. Fields must be provided in increasing
// field number order.
func newRecord(fields ...recordField) []byte {
	var mask uint64
	sizes := make([]int, 0, len(fields))
	layouts := make([]protorecord.FieldLayout, 0, len(fields))
	for _, field := range fields {
		mask |= protorecord.RecordFieldBit(field.number)
		sizes = append(sizes, len(field.payload))
		layouts = append(layouts, field.layout)
	}
	return protorecord.AppendRecord(nil, mask, sizes, layouts, func(dst []byte, i int) []byte {
		return append(dst, fields[i].payload...)
	})
}

func newStringList(values ...string) []byte {
	sizes := make([]int, 0, len(values))
	for _, value := range values {
		sizes = append(sizes, len(value))
	}
	return protorecord.AppendList(nil, sizes, protorecord.NoLinks, func(dst []byte, i int) []byte {
		return append(dst, values[i]...)
	})
}

func TestDescribeKey(t *testing.T) {
	t.Run("NoDescription", func(t *testing.T) {
		// Messages without a key description cannot be
		// described.
		key := analysisTestMessage(t, messagetype_pb.Name((wellknown.StringValueView{}).Type()), (&wellknown.StringValueBuilder{}).SetValue("hello"))
		_, ok, err := model_evaluation.DescribeKey(model_core.NewSimpleMessage[object.LocalReference](key))
		require.NoError(t, err)
		require.False(t, ok)

		ok, err = model_evaluation.ValidateKeyDescription(key.Descriptor())
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("ConfiguredTarget", func(t *testing.T) {
		description, ok, err := model_evaluation.DescribeKey(model_core.NewSimpleMessage[object.LocalReference](analysisTestMessage(t, messagetype_pb.Name((model_analysis_pb.ConfiguredTarget_KeyView{}).Type()),
			(&model_analysis_pb.ConfiguredTarget_KeyBuilder{}).SetTarget((&model_analysis_pb.TargetIdBuilder{}).SetLabel("@@foo+//bar:baz").Build()))))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []model_evaluation.MessageDescriptionSegment{
			{Text: "Analyzing "},
			{Text: "@@foo+//bar:baz", IsField: true},
		}, description.Segments)
		require.False(t, description.Counter.IsSet())
		require.Equal(t, "Analyzing @@foo+//bar:baz", description.String())
	})

	t.Run("NestedRepeatedField", func(t *testing.T) {
		description, ok, err := model_evaluation.DescribeKey(model_core.NewSimpleMessage[object.LocalReference](analysisTestMessage(t, messagetype_pb.Name((model_analysis_pb.HttpFileContents_KeyView{}).Type()),
			(&model_analysis_pb.HttpFileContents_KeyBuilder{}).SetFetchOptions(
				(&model_analysis_pb.HttpFetchOptionsBuilder{}).SetTarget(
					(&model_fetch_pb.TargetBuilder{}).SetUrls(protorecord.BuildRepeatedString("https://example.com/a", "https://example.org/a")).Build(),
				).Build(),
			))))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "Downloading https://example.com/a, https://example.org/a", description.String())
	})

	t.Run("ExecuteRequest", func(t *testing.T) {
		// Actions should be identified by their reference, both
		// while executing them, and when they fail.
		reference := util.Must(model_core.NewDecodable(
			object.MustNewSHA256V1LocalReference("185e3ff1d1d2c9fd0a5b27bf4c9fe3f3a1f5f4f2f1a4d8c2b6e0a9d7c5b3a191", 100, 0, 0, 0),
			/* decodingParameters = */ nil,
		))
		executeRequest := (&model_analysis_pb.ExecuteRequestBuilder{}).
			SetActionReference(
				(&model_core_pb.DecodableReferenceBuilder{}).
					SetReference(new(model_core_pb.Reference(0))).
					Build(),
			).
			Build()
		for fullName, key := range map[string]protorecord.PayloadBuilder{
			"bonanza.model.analysis.ActionResult.Key":           (&model_analysis_pb.ActionResult_KeyBuilder{}).SetExecuteRequest(executeRequest),
			"bonanza.model.analysis.RawActionResult.Key":        (&model_analysis_pb.RawActionResult_KeyBuilder{}).SetExecuteRequest(executeRequest),
			"bonanza.model.analysis.SuccessfulActionResult.Key": (&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).SetExecuteRequest(executeRequest),
		} {
			t.Run(fullName, func(t *testing.T) {
				description, ok, err := model_evaluation.DescribeKey(
					model_core.NewMessage(
						analysisTestMessage(t, fullName, key),
						object.OutgoingReferences[object.LocalReference](object.OutgoingReferencesList[object.LocalReference]{reference.Value}),
					),
				)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, []model_evaluation.MessageDescriptionSegment{
					{Text: "Executing action "},
					{
						Text:    model_core.DecodableLocalReferenceToString(reference),
						IsField: true,
						Link: &render.LinkTarget{
							Reference:  reference,
							ObjectType: "bonanza.model.command.Action",
						},
					},
				}, description.Segments)
			})
		}
	})

	t.Run("UnsetNestedMessage", func(t *testing.T) {
		// Placeholders referring to fields of unset messages
		// should yield default values.
		description, ok, err := model_evaluation.DescribeKey(model_core.NewSimpleMessage[object.LocalReference](analysisTestMessage(t, messagetype_pb.Name((model_analysis_pb.TargetActionResult_KeyView{}).Type()), &model_analysis_pb.TargetActionResult_KeyBuilder{})))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "Running an action of ", description.String())
	})

	t.Run("MultipleFields", func(t *testing.T) {
		description, ok, err := model_evaluation.DescribeKey(model_core.NewSimpleMessage[object.LocalReference](analysisTestMessage(t, messagetype_pb.Name((model_analysis_pb.CanonicalRepoName_KeyView{}).Type()),
			(&model_analysis_pb.CanonicalRepoName_KeyBuilder{}).SetFromCanonicalRepo("foo+").SetToApparentRepo("bar"))))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "Resolving repo @bar as seen from @@foo+", description.String())
	})

	t.Run("AllFieldKinds", func(t *testing.T) {
		messageDescriptor := newKeyMessageDescriptor(t, "{{{label}}} [{names}] {color} {nested.value}")
		key, err := reflection.ParseDynamicMessage(messageDescriptor, newRecord(
			recordField{number: 1, payload: []byte("a")},
			recordField{number: 2, payload: newStringList("b", "c"), layout: protorecord.FieldLayoutListOfFlaggedElements},
			recordField{number: 3, payload: protorecord.AppendInt(nil, 1)},
			recordField{number: 4, payload: newRecord(recordField{number: 1, payload: []byte("d")})},
		), protorecord.UnknownLinkTableSize)
		require.NoError(t, err)

		description, ok, err := model_evaluation.DescribeKey(model_core.NewSimpleMessage[object.LocalReference](key))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []model_evaluation.MessageDescriptionSegment{
			{Text: "{"},
			{Text: "a", IsField: true},
			{Text: "} ["},
			{Text: "b, c", IsField: true},
			{Text: "] "},
			{Text: "GREEN", IsField: true},
			{Text: " "},
			{Text: "d", IsField: true},
		}, description.Segments)
	})

	t.Run("Reference", func(t *testing.T) {
		messageDescriptor := newKeyMessageDescriptor(t, "Running {reference}")
		references := object.OutgoingReferencesList[object.LocalReference]{
			object.MustNewSHA256V1LocalReference("185e3ff1d1d2c9fd0a5b27bf4c9fe3f3a1f5f4f2f1a4d8c2b6e0a9d7c5b3a191", 100, 0, 0, 0),
			object.MustNewSHA256V1LocalReference("2b0c1f6d7c6ad0a3f1d5e8b94c7a6f5e4d3c2b1a0f9e8d7c6b5a493827160504", 200, 0, 0, 0),
		}
		describeKey := func(t *testing.T, contents []byte) (model_evaluation.MessageDescription, bool, error) {
			key, err := reflection.ParseDynamicMessage(messageDescriptor, contents, protorecord.UnknownLinkTableSize)
			require.NoError(t, err)
			return model_evaluation.DescribeKey(
				model_core.NewMessage(key, object.OutgoingReferences[object.LocalReference](references)),
			)
		}
		newKey := func(builder *model_core_pb.DecodableReferenceBuilder, layout protorecord.FieldLayout) []byte {
			return newRecord(recordField{
				number:  6,
				payload: util.Must(protorecord.Marshal(builder.Build())),
				layout:  layout,
			})
		}

		t.Run("Set", func(t *testing.T) {
			// References should be accompanied by the
			// information needed to link to the object.
			description, ok, err := describeKey(t, newKey(
				(&model_core_pb.DecodableReferenceBuilder{}).
					SetReference(new(model_core_pb.Reference(1))).
					SetDecodingParameters([]byte{1, 2, 3}),
				protorecord.FieldLayoutLinkOrMessageWithLinks,
			))
			require.NoError(t, err)
			require.True(t, ok)
			decodableReference := util.Must(model_core.NewDecodable(references[1], []byte{1, 2, 3}))
			require.Equal(t, []model_evaluation.MessageDescriptionSegment{
				{Text: "Running "},
				{
					Text:    model_core.DecodableLocalReferenceToString(decodableReference),
					IsField: true,
					Link: &render.LinkTarget{
						Reference:  decodableReference,
						ObjectType: "bonanza.model.command.Action",
					},
				},
			}, description.Segments)
		})

		t.Run("Unset", func(t *testing.T) {
			description, ok, err := describeKey(t, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, []model_evaluation.MessageDescriptionSegment{
				{Text: "Running "},
				{IsField: true},
			}, description.Segments)
		})

		t.Run("IndexOutOfBounds", func(t *testing.T) {
			_, ok, err := describeKey(t, newKey(
				(&model_core_pb.DecodableReferenceBuilder{}).
					SetReference(new(model_core_pb.Reference(2))),
				protorecord.FieldLayoutLinkOrMessageWithLinks,
			))
			require.False(t, ok)
			require.ErrorContains(t, err, "invalid reference in field key_description_test.Key.reference")
		})

		t.Run("NoIndex", func(t *testing.T) {
			_, ok, err := describeKey(t, newKey(
				(&model_core_pb.DecodableReferenceBuilder{}).
					SetDecodingParameters([]byte{1, 2, 3}),
				protorecord.FieldLayoutValueWithoutLinks,
			))
			require.False(t, ok)
			require.ErrorContains(t, err, "invalid reference in field key_description_test.Key.reference")
		})
	})

	t.Run("InvalidTemplates", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			template string
			err      string
		}{
			{"UnknownField", "{nonexistent}", "does not exist"},
			{"UnknownNestedField", "{nested.nonexistent}", "does not exist"},
			{"MessageField", "{nested}", "not of a scalar type"},
			{"BytesField", "{data}", "not of a scalar type"},
			{"RepeatedReferenceField", "{references}", "not of a scalar type"},
			{"UntypedReferenceField", "{untypedReference}", "not of a scalar type"},
			{"FieldOfScalar", "{label.length}", "not a singular message"},
			{"Unterminated", "Hello {label", "unterminated placeholder"},
			{"UnmatchedClosingBrace", "Hello }", "unmatched"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				messageDescriptor := newKeyMessageDescriptor(t, tc.template)
				ok, err := model_evaluation.ValidateKeyDescription(messageDescriptor)
				require.False(t, ok)
				require.ErrorContains(t, err, tc.err)

				key, err := reflection.ParseDynamicMessage(messageDescriptor, nil, protorecord.UnknownLinkTableSize)
				require.NoError(t, err)
				_, ok, err = model_evaluation.DescribeKey(model_core.NewSimpleMessage[object.LocalReference](key))
				require.False(t, ok)
				require.ErrorContains(t, err, tc.err)
			})
		}
	})
}

// newProgressMessageDescriptor creates a message descriptor for a
// progress message having the given fields and progress description
// template. Fields may refer to messages declared in
// bonanza.model.evaluation (type file 1) and bonanza.model.core (type
// file 2).
func newProgressMessageDescriptor(t *testing.T, template string, fields []codegen.FieldDescriptorData) reflection.MessageDescriptor {
	return newSyntheticMessage(t, model_evaluation_description_pb.ProgressDescriptionOption, template, codegen.FileDescriptorData{
		Messages: []codegen.MessageDescriptorData{{
			FullName: "progress_description_test.Progress",
			Fields:   fields,
		}},
	}, model_evaluation_pb.EvaluationFileDescriptor, model_core_pb.CoreFileDescriptor)
}

func progressCounterField(t *testing.T, name string, number protorecord.FieldNumber, repeated bool) codegen.FieldDescriptorData {
	return codegen.FieldDescriptorData{
		JSONName:  name,
		Number:    number,
		Kind:      protoreflect.MessageKind,
		IsList:    repeated,
		TypeFile:  1,
		TypeIndex: messageIndex(t, model_evaluation_pb.EvaluationFileDescriptor, messagetype_pb.Name((model_evaluation_pb.ProgressCounterView{}).Type())),
	}
}

func TestDescribeProgress(t *testing.T) {
	t.Run("NoDescription", func(t *testing.T) {
		// Key descriptions should not be used to describe
		// progress messages, and vice versa.
		_, ok, err := model_evaluation.DescribeProgress(analysisTestMessage(t, messagetype_pb.Name((model_analysis_pb.ConfiguredTarget_KeyView{}).Type()), &model_analysis_pb.ConfiguredTarget_KeyBuilder{}))
		require.NoError(t, err)
		require.False(t, ok)

		_, ok, err = model_evaluation.DescribeKey(model_core.NewSimpleMessage[object.LocalReference](analysisTestMessage(t, messagetype_pb.Name((model_analysis_pb.RawActionResult_ProgressView{}).Type()), &model_analysis_pb.RawActionResult_ProgressBuilder{})))
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("Enum", func(t *testing.T) {
		description, ok, err := model_evaluation.DescribeProgress(analysisTestMessage(t, messagetype_pb.Name((model_analysis_pb.RawActionResult_ProgressView{}).Type()),
			(&model_analysis_pb.RawActionResult_ProgressBuilder{}).SetStage(model_analysis_pb.RawActionResult_Progress_EXECUTING)))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "EXECUTING", description.String())
		require.False(t, description.Counter.IsSet())
	})

	t.Run("CounterBytes", func(t *testing.T) {
		for _, tc := range []struct {
			current, total uint64
			text           string
		}{
			{0, 0, "0 B"},
			{1023, 0, "1023 B"},
			{1024, 4096, "1.0 KiB of 4.0 KiB"},
			{12897485, 42047652, "12.3 MiB of 40.1 MiB"},
			{3 << 40, 0, "3.0 TiB"},
		} {
			counter := (&model_evaluation_pb.ProgressCounterBuilder{}).
				SetCurrent(tc.current).
				SetTotal(tc.total).
				SetUnit(model_evaluation_pb.ProgressCounter_BYTES)
			description, ok, err := model_evaluation.DescribeProgress(analysisTestMessage(t, messagetype_pb.Name((model_analysis_pb.HttpFileContents_ProgressView{}).Type()),
				(&model_analysis_pb.HttpFileContents_ProgressBuilder{}).SetDownloaded(counter.Build())))
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, []model_evaluation.MessageDescriptionSegment{
				{Text: tc.text, IsField: true},
			}, description.Segments)
			protorecordtest.RequireEqual(t, counter, description.Counter)
		}
	})

	t.Run("UnsetCounter", func(t *testing.T) {
		description, ok, err := model_evaluation.DescribeProgress(analysisTestMessage(t, messagetype_pb.Name((model_analysis_pb.HttpFileContents_ProgressView{}).Type()), &model_analysis_pb.HttpFileContents_ProgressBuilder{}))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "0", description.String())
		require.False(t, description.Counter.IsSet())
	})

	t.Run("CounterItemsInSyntheticMessage", func(t *testing.T) {
		messageDescriptor := newProgressMessageDescriptor(t, "Extracted {extracted} files", []codegen.FieldDescriptorData{
			progressCounterField(t, "extracted", 1, false),
		})
		counter := (&model_evaluation_pb.ProgressCounterBuilder{}).SetCurrent(3).SetTotal(10)
		progress, err := reflection.ParseDynamicMessage(messageDescriptor, newRecord(
			recordField{number: 1, payload: util.Must(protorecord.Marshal(counter.Build()))},
		), protorecord.UnknownLinkTableSize)
		require.NoError(t, err)

		description, ok, err := model_evaluation.DescribeProgress(progress)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "Extracted 3 of 10 files", description.String())
		protorecordtest.RequireEqual(t, counter, description.Counter)
	})

	t.Run("InvalidProgressMessages", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			fields []codegen.FieldDescriptorData
			err    string
		}{
			{
				"MultipleCounters",
				[]codegen.FieldDescriptorData{
					progressCounterField(t, "a", 1, false),
					progressCounterField(t, "b", 2, false),
				},
				"are both of type",
			},
			{
				"RepeatedCounter",
				[]codegen.FieldDescriptorData{
					progressCounterField(t, "a", 1, true),
				},
				"is a repeated field",
			},
			{
				"Reference",
				[]codegen.FieldDescriptorData{{
					JSONName:  "a",
					Number:    1,
					Kind:      protoreflect.MessageKind,
					TypeFile:  2,
					TypeIndex: messageIndex(t, model_core_pb.CoreFileDescriptor, messagetype_pb.Name((model_core_pb.DecodableReferenceView{}).Type())),
				}},
				"which refers to objects",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				messageDescriptor := newProgressMessageDescriptor(t, "Hello", tc.fields)
				ok, err := model_evaluation.ValidateProgressDescription(messageDescriptor)
				require.False(t, ok)
				require.ErrorContains(t, err, tc.err)
			})
		}
	})
}
