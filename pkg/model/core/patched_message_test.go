package core_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestEmbedViewPatching(t *testing.T) {
	ctrl := gomock.NewController(t)

	t.Run("Nil", func(t *testing.T) {
		metadataCreator := NewMockReferenceMetadataCreatorForTesting(ctrl)
		patcher := model_core.NewReferencePatcher[model_core.ReferenceMetadata]()
		embedded := model_core.EmbedView(
			patcher,
			model_core.NewMessage(
				model_filesystem_pb.DirectoryLeaf_NodeView{},
				object.OutgoingReferencesList[object.LocalReference]{
					object.MustNewSHA256V1LocalReference("31233528b0ccc08d56724b2f132154967a89c4fb79de65fc65e3eeb42d9f89e4", 4828, 0, 0, 0),
					object.MustNewSHA256V1LocalReference("46d71098267fa33992257c061ba8fc48017e2bcac8f9ac3be8853c8337ec896e", 58511, 0, 0, 0),
					object.MustNewSHA256V1LocalReference("e1d1549332e44eddf28662dda4ca1aae36c3dcd597cd63b3c69737f88afd75d5", 213, 0, 0, 0),
				},
			),
			metadataCreator.Call,
		)

		references, metadata := patcher.SortAndSetReferences()
		require.Empty(t, references)
		require.Empty(t, metadata)

		protorecordtest.RequireEqual(t, &model_filesystem_pb.DirectoryLeaf_NodeBuilder{}, embedded)
	})

	t.Run("ValidReference", func(t *testing.T) {
		metadataCreator := NewMockReferenceMetadataCreatorForTesting(ctrl)
		metadata1 := NewMockReferenceMetadata(ctrl)
		metadataCreator.EXPECT().Call(1).Return(metadata1)
		patcher := model_core.NewReferencePatcher[model_core.ReferenceMetadata]()
		embedded := model_core.EmbedView(
			patcher,
			model_core.NewMessage(
				model_core.MustBuildView[model_filesystem_pb.DirectoryLeaf_NodeView]((&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
					SetName("a").
					SetFile((&model_filesystem_pb.FilePropertiesBuilder{}).
						SetContents((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
							SetReference(new(model_core_pb.Reference(1))).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(23).Build()).Build()).Build()).Build())),
				object.OutgoingReferencesList[object.LocalReference]{
					object.MustNewSHA256V1LocalReference("31233528b0ccc08d56724b2f132154967a89c4fb79de65fc65e3eeb42d9f89e4", 4828, 0, 0, 0),
					object.MustNewSHA256V1LocalReference("46d71098267fa33992257c061ba8fc48017e2bcac8f9ac3be8853c8337ec896e", 58511, 0, 0, 0),
					object.MustNewSHA256V1LocalReference("e1d1549332e44eddf28662dda4ca1aae36c3dcd597cd63b3c69737f88afd75d5", 213, 0, 0, 0),
				},
			),
			metadataCreator.Call,
		)

		references, metadata := patcher.SortAndSetReferences()
		require.Equal(t, object.OutgoingReferencesList[object.LocalReference]{
			object.MustNewSHA256V1LocalReference("46d71098267fa33992257c061ba8fc48017e2bcac8f9ac3be8853c8337ec896e", 58511, 0, 0, 0),
		}, references)
		require.Equal(t, []model_core.ReferenceMetadata{metadata1}, metadata)

		protorecordtest.RequireEqual(t, (&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
			SetName("a").
			SetFile((&model_filesystem_pb.FilePropertiesBuilder{}).
				SetContents((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
					SetReference(new(model_core_pb.Reference(0))).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(23).Build()).Build()).Build()).Build()), embedded)
	})

	t.Run("InvalidReference", func(t *testing.T) {
		// Messages are checked against their outgoing
		// references when unmarshaled. Embedding a message that
		// contains an index that is out of range thus indicates
		// a programming error.
		metadataCreator := NewMockReferenceMetadataCreatorForTesting(ctrl)
		patcher := model_core.NewReferencePatcher[model_core.ReferenceMetadata]()
		require.Panics(t, func() {
			model_core.EmbedView(
				patcher,
				model_core.NewMessage(
					model_core.MustBuildView[model_filesystem_pb.DirectoryLeaf_NodeView]((&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
						SetName("hello").
						SetFile((&model_filesystem_pb.FilePropertiesBuilder{}).
							SetContents((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
								SetReference(new(model_core_pb.Reference(41))).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(583).Build()).Build()).Build()).Build())),
					object.OutgoingReferencesList[object.LocalReference]{
						object.MustNewSHA256V1LocalReference("31233528b0ccc08d56724b2f132154967a89c4fb79de65fc65e3eeb42d9f89e4", 4828, 0, 0, 0),
					},
				),
				metadataCreator.Call,
			)
		})
	})
}

func TestMarshalOpaqueBuilder(t *testing.T) {
	ctrl := gomock.NewController(t)

	t.Run("RoundTrip", func(t *testing.T) {
		// Create a message that only references the last of
		// three outgoing references.
		metadataCreator := NewMockReferenceMetadataCreatorForTesting(ctrl)
		metadata1 := NewMockReferenceMetadata(ctrl)
		metadataCreator.EXPECT().Call(2).Return(metadata1)
		patcher := model_core.NewReferencePatcher[model_core.ReferenceMetadata]()
		embedded := model_core.EmbedView(
			patcher,
			model_core.NewMessage(
				model_core.MustBuildView[model_filesystem_pb.FileContentsView]((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
					SetReference(new(model_core_pb.Reference(2))).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(23).Build()).Build())),
				object.OutgoingReferencesList[object.LocalReference]{
					object.MustNewSHA256V1LocalReference("31233528b0ccc08d56724b2f132154967a89c4fb79de65fc65e3eeb42d9f89e4", 4828, 0, 0, 0),
					object.MustNewSHA256V1LocalReference("46d71098267fa33992257c061ba8fc48017e2bcac8f9ac3be8853c8337ec896e", 58511, 0, 0, 0),
					object.MustNewSHA256V1LocalReference("e1d1549332e44eddf28662dda4ca1aae36c3dcd597cd63b3c69737f88afd75d5", 213, 0, 0, 0),
				},
			),
			metadataCreator.Call,
		)

		m2 := model_core.MarshalOpaque(model_core.NewPatchedMessage(protorecord.UntypedMessage(embedded), patcher))

		// The resulting Opaque should only reference the
		// single object that is referenced by the message.
		references, metadata := m2.Patcher.SortAndSetReferences()
		require.Equal(t, object.OutgoingReferencesList[object.LocalReference]{
			object.MustNewSHA256V1LocalReference("e1d1549332e44eddf28662dda4ca1aae36c3dcd597cd63b3c69737f88afd75d5", 213, 0, 0, 0),
		}, references)
		require.Equal(t, []model_core.ReferenceMetadata{metadata1}, metadata)
		opaque := model_core.MustBuildView[model_core_pb.OpaqueView](m2.Message)
		require.Equal(t, 1, opaque.GetReferences().Len())
		require.Equal(t, model_core_pb.Reference(0), opaque.GetReferences().At(0))

		// Unmarshaling it should yield the original message,
		// with the reference renumbered to be top-level.
		m3, err := model_core.UnmarshalOpaque(
			model_core.NewMessage(opaque, object.OutgoingReferences[object.LocalReference](references)),
			model_core.NewViewUnmarshaler[model_filesystem_pb.FileContentsView](),
		)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, (&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
			SetReference(new(model_core_pb.Reference(0))).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(23).Build()).Build()), m3.Message)
		require.Equal(t, 1, m3.OutgoingReferences.GetDegree())
		require.Equal(
			t,
			object.MustNewSHA256V1LocalReference("e1d1549332e44eddf28662dda4ca1aae36c3dcd597cd63b3c69737f88afd75d5", 213, 0, 0, 0),
			m3.OutgoingReferences.GetOutgoingReference(0),
		)
	})
}

// newReferenceListForTesting creates a message for testing
// DeterministicMessageObjectCreator, containing a list of references.
func newReferenceListForTesting(referencesCount int) model_core.PatchedMessage[*model_core_pb.OpaqueBuilder, model_core.NoopReferenceMetadata] {
	patcher := model_core.NewReferencePatcher[model_core.NoopReferenceMetadata]()
	references := make([]*model_core_pb.Reference, 0, referencesCount)
	for i := range referencesCount {
		hash := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		references = append(references, patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
			LocalReference: object.MustNewSHA256V1LocalReference(hex.EncodeToString(hash[:]), 1000, 0, 0, 0),
		}))
	}
	// Links can't be stored in lists of their own, so store them
	// in a message.
	return model_core.NewPatchedMessage(
		(&model_core_pb.OpaqueBuilder{}).SetReferences(protorecord.BuildRepeatedLink(references...)),
		patcher,
	)
}

// longDecodingParametersEncoder is an encoder that returns decoding
// parameters that are too long to be stored in a Decodable.
type longDecodingParametersEncoder struct {
	model_encoding.DeterministicBinaryEncoder
}

func (longDecodingParametersEncoder) EncodeBinary(buf []byte, offset int) ([]byte, []byte, error) {
	return buf, make([]byte, 17), nil
}

func TestDeterministicMessageObjectCreator(t *testing.T) {
	encryptingEncoder := util.Must(model_encoding.NewEncryptingDeterministicBinaryEncoder(
		/* key = */ []byte{
			0x10, 0xc2, 0xfe, 0xfd, 0x4b, 0x11, 0x43, 0x9b,
			0x1e, 0x73, 0xda, 0x12, 0xef, 0x53, 0xd1, 0x31,
			0xf7, 0x7e, 0x6c, 0xb8, 0x2f, 0xdf, 0x79, 0xb0,
			0x90, 0x6b, 0x23, 0x3c, 0x4a, 0x32, 0xa0, 0x14,
		},
		/* additionalData = */ []byte("Additional data"),
	))
	encoders := map[string]model_encoding.DeterministicBinaryEncoder{
		"None":       model_encoding.NewChainedDeterministicBinaryEncoder(nil),
		"Encrypting": encryptingEncoder,
		"CompressingAndEncrypting": model_encoding.NewChainedDeterministicBinaryEncoder([]model_encoding.DeterministicBinaryEncoder{
			model_encoding.NewZstdCompressingDeterministicBinaryEncoder(1 << 20),
			encryptingEncoder,
		}),
	}
	referenceFormat := object.SHA256V1ReferenceFormat

	for name, encoder := range encoders {
		t.Run(name, func(t *testing.T) {
			for _, referencesCount := range []int{1, 2, 10, 100, 1000} {
				// The object should be identical to one
				// that is created by marshaling, encoding,
				// and adding outgoing references in
				// separate steps.
				expectedMessage := newReferenceListForTesting(referencesCount)
				expectedReferences, _ := expectedMessage.Patcher.SortAndSetReferences()
				data := util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](expectedMessage.Message)))
				encodedData, expectedDecodingParameters, err := encoder.EncodeBinary(data, 0)
				require.NoError(t, err)
				expectedContents := object.MustNewContents(referenceFormat.ToProto(), expectedReferences, encodedData)

				creator := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_core_pb.OpaqueView](referenceFormat, encoder)
				createdObject, err := creator.CreateObject(model_core.BuildPatched(newReferenceListForTesting(referencesCount)))
				require.NoError(t, err)
				require.Equal(t, expectedContents, createdObject.Value.Contents)
				require.Equal(t, expectedDecodingParameters, createdObject.GetDecodingParameters())
			}
		})
	}

	t.Run("WriteObject", func(t *testing.T) {
		// WriteObject() should capture the same object that
		// CreateObject() returns, and return its reference.
		creator := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_core_pb.OpaqueView](
			referenceFormat,
			model_encoding.NewChainedDeterministicBinaryEncoder(nil),
		)
		expectedObject, err := creator.CreateObject(model_core.BuildPatched(newReferenceListForTesting(3)))
		require.NoError(t, err)

		var capturedObject model_core.CreatedObject[model_core.NoopReferenceMetadata]
		metadataEntry, err := creator.WriteObject(
			context.Background(),
			model_core.CreatedObjectCapturerFunc[model_core.NoopReferenceMetadata](
				func(ctx context.Context, createdObject model_core.CreatedObject[model_core.NoopReferenceMetadata]) (model_core.NoopReferenceMetadata, error) {
					capturedObject = createdObject
					return model_core.NoopReferenceMetadata{}, nil
				},
			),
			model_core.BuildPatched(newReferenceListForTesting(3)),
		)
		require.NoError(t, err)
		require.Equal(t, expectedObject.Value.Contents, capturedObject.Contents)
		require.Same(t, expectedObject.Value.Monitor, capturedObject.Monitor)
		require.Equal(t, expectedObject.Value.GetLocalReference(), metadataEntry.Value.LocalReference)
		require.Equal(t, expectedObject.GetDecodingParameters(), metadataEntry.GetDecodingParameters())
	})

	t.Run("Metrics", func(t *testing.T) {
		// The sizes of objects should be recorded under the name
		// of the message type, both when they are created, and
		// when they are reported as being written to storage.
		creator := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_core_pb.OpaqueView](
			referenceFormat,
			model_encoding.NewChainedDeterministicBinaryEncoder(nil),
		)
		createdCountBefore, createdSumBefore := getObjectSizeHistogram(t, "bonanza_object_creator_objects_created_size_bytes")
		writtenCountBefore, writtenSumBefore := getObjectSizeHistogram(t, "bonanza_object_creator_objects_written_size_bytes")

		createdObject, err := creator.CreateObject(model_core.BuildPatched(newReferenceListForTesting(3)))
		require.NoError(t, err)
		sizeBytes := len(createdObject.Value.GetFullData())

		createdCount, createdSum := getObjectSizeHistogram(t, "bonanza_object_creator_objects_created_size_bytes")
		require.Equal(t, createdCountBefore+1, createdCount)
		require.Equal(t, createdSumBefore+float64(sizeBytes), createdSum)
		writtenCount, writtenSum := getObjectSizeHistogram(t, "bonanza_object_creator_objects_written_size_bytes")
		require.Equal(t, writtenCountBefore, writtenCount)
		require.Equal(t, writtenSumBefore, writtenSum)

		createdObject.Value.Monitor.ReportWritten(sizeBytes)

		writtenCount, writtenSum = getObjectSizeHistogram(t, "bonanza_object_creator_objects_written_size_bytes")
		require.Equal(t, writtenCountBefore+1, writtenCount)
		require.Equal(t, writtenSumBefore+float64(sizeBytes), writtenSum)
	})
}

// getObjectSizeHistogram returns the number of observations of one of
// the histograms of DeterministicMessageObjectCreator, and their sum,
// for objects containing model_core_pb.Opaque messages.
func getObjectSizeHistogram(t *testing.T, name string) (uint64, float64) {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, metricFamily := range metricFamilies {
		if metricFamily.GetName() == name {
			for _, metric := range metricFamily.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "type" && label.GetValue() == "bonanza.model.core.Opaque" {
						histogram := metric.GetHistogram()
						return histogram.GetSampleCount(), histogram.GetSampleSum()
					}
				}
			}
		}
	}
	return 0, 0
}

func TestDeterministicMessageObjectCreatorInvalidDecodingParameters(t *testing.T) {
	// If the decoding parameters are invalid, no object is returned.
	// The metadata of its outgoing references should be discarded.
	metadata := NewMockReferenceMetadata(gomock.NewController(t))
	metadata.EXPECT().Discard()
	patcher := model_core.NewReferencePatcher[*MockReferenceMetadata]()
	reference := patcher.AddReference(model_core.MetadataEntry[*MockReferenceMetadata]{
		LocalReference: object.MustNewSHA256V1LocalReference("31233528b0ccc08d56724b2f132154967a89c4fb79de65fc65e3eeb42d9f89e4", 4828, 0, 0, 0),
		Metadata:       metadata,
	})

	creator := model_core.NewDeterministicMessageObjectCreator[*MockReferenceMetadata, model_core_pb.OpaqueView](
		object.SHA256V1ReferenceFormat,
		longDecodingParametersEncoder{
			DeterministicBinaryEncoder: model_encoding.NewChainedDeterministicBinaryEncoder(nil),
		},
	)
	_, err := creator.CreateObject(
		model_core.BuildPatched(
			model_core.NewPatchedMessage(
				(&model_core_pb.OpaqueBuilder{}).SetReferences(protorecord.BuildRepeatedLink(reference)),
				patcher,
			),
		),
	)
	require.ErrorContains(t, err, "DecodingParameters is 17 bytes in size, which exceeds the permitted maximum of 16 bytes")
}

func BenchmarkDeterministicMessageObjectCreator(b *testing.B) {
	encoder := util.Must(model_encoding.NewEncryptingDeterministicBinaryEncoder(
		/* key = */ make([]byte, 32),
		/* additionalData = */ nil,
	))
	creator := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_core_pb.OpaqueView](object.SHA256V1ReferenceFormat, encoder)
	for _, referencesCount := range []int{10, 1000} {
		b.Run(strconv.Itoa(referencesCount), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				m := model_core.BuildPatched(newReferenceListForTesting(referencesCount))
				b.StartTimer()
				if _, err := creator.CreateObject(m); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
