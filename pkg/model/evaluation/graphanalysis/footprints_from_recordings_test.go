package graphanalysis_test

import (
	"maps"
	"slices"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestComputeFootprintsFromRecordingsValue(t *testing.T) {
	ctx := t.Context()
	referenceFormat := object.SHA256V1ReferenceFormat
	binaryEncoderFactory := model_encoding.NewBinaryEncoderFactory( /* permitUnencryptedBinaryEncoders = */ true)
	var evaluationEncoders protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]
	encoder, err := binaryEncoderFactory.NewDeterministicBinaryEncoder(evaluationEncoders, uint32(referenceFormat.GetMaximumObjectSizeBytes()))
	require.NoError(t, err)
	e := newTestEnvironment()
	chunkingParameters := util.Must(chunking.NewParameters(1024, 8*1024, referenceFormat))
	computer := graphanalysis.NewBaseComputer[object.LocalReference, model_core.ReferenceMetadata](
		e.newIngester(),
		referenceFormat,
		binaryEncoderFactory,
		chunkingParameters,
	)

	// Record a cold build, a change to file 12, and a change to the
	// repository, performed by builders with the given minimum
	// heights of cached graphlets.
	newSeries := func() []*graphanalysis.Outcomes {
		return []*graphanalysis.Outcomes{
			newFootprintCountOutcomes(11, 1, false),
			newFootprintCountOutcomes(21, 1, false),
			newFootprintCountOutcomes(21, 2, false),
		}
	}
	series := newSeries()
	record := func(minimumCachedGraphletHeights ...*uint32) []model_core.Decodable[model_core.MetadataEntry[model_core.ReferenceMetadata]] {
		var recordingReferences []model_core.Decodable[model_core.MetadataEntry[model_core.ReferenceMetadata]]
		for i, outcomes := range newSeries() {
			outcomes.MinimumCachedGraphletHeight = minimumCachedGraphletHeights[i]
			recording, err := graphanalysis.NewRecording(
				ctx,
				outcomes,
				btree.Options[model_core.ReferenceMetadata]{
					Capturer:           e,
					ChunkingParameters: chunkingParameters,
				},
				model_core.NewDeterministicMessageObjectCreator[model_core.ReferenceMetadata, list_pb.ListView[model_graphanalysis_pb.RecordedKeysView]](referenceFormat, encoder),
			)
			require.NoError(t, err)
			recordingReference, err := model_core.NewDeterministicMessageObjectCreator[model_core.ReferenceMetadata, model_graphanalysis_pb.RecordingView](referenceFormat, encoder).WriteObject(ctx, e, model_core.BuildPatched(recording))
			require.NoError(t, err)
			recordingReferences = append(recordingReferences, recordingReference)
		}
		return recordingReferences
	}

	keyTypeReferences := func(set map[uint64]struct{}) protorecord.Built[protorecord.RepeatedInt[uint64]] {
		return protorecord.BuildRepeatedInt(slices.Sorted(maps.Keys(set))...)
	}
	treeKeyTypeReferences := keyTypeReferences(footprintCountKeyTypes.Tree)
	computeWithTreeKeyTypes := func(recordingReferences []model_core.Decodable[model_core.MetadataEntry[model_core.ReferenceMetadata]], hoistedKeys *model_evaluation.HoistedKeys, maximumSourceKeys uint32, treeKeyTypeReferences protorecord.Built[protorecord.RepeatedInt[uint64]]) (model_core.Message[model_graphanalysis_pb.FootprintsFromRecordings_ValueView, object.LocalReference], error) {
		key, _ := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[model_graphanalysis_pb.FootprintsFromRecordings_KeyView] {
			recordingReferenceMessages := make([]protorecord.Built[model_core_pb.DecodableReferenceView], 0, len(recordingReferences))
			for _, recordingReference := range recordingReferences {
				recordingReferenceMessages = append(recordingReferenceMessages, patcher.AddDecodableReference(recordingReference).Build())
			}
			return (&model_graphanalysis_pb.FootprintsFromRecordings_KeyBuilder{}).
				SetEvaluationEncoders(protorecord.NewEmbedded(evaluationEncoders, func(int) *int { return nil })).
				SetRecordingReferences(protorecord.BuildRepeatedMessage(recordingReferenceMessages...)).
				SetHoistedKeys(hoistedKeys.ToBuilder().Build()).
				SetMaximumFootprintSourceKeys(maximumSourceKeys).
				SetTreeKeyTypeReferences(treeKeyTypeReferences).
				SetFootprintLeafKeyTypeReferences(keyTypeReferences(footprintCountKeyTypes.FootprintLeaf)).
				SetLookupKeyTypeReferences(keyTypeReferences(footprintCountKeyTypes.Lookup)).
				SetImpureKeyTypeReferences(keyTypeReferences(footprintCountKeyTypes.Impure)).
				Build()
		}))
		patchedValue, err := computer.ComputeFootprintsFromRecordingsValue(ctx, key.Decay(), e)
		if err != nil {
			return model_core.Message[model_graphanalysis_pb.FootprintsFromRecordings_ValueView, object.LocalReference]{}, err
		}
		value, _ := model_core.SortAndSetReferences(model_core.NewPatchedMessage(patchedValue.Message.Build(), patchedValue.Patcher))
		return value.Decay(), nil
	}
	compute := func(minimumCachedGraphletHeight uint32, hoistedKeys *model_evaluation.HoistedKeys, maximumSourceKeys uint32) model_core.Message[model_graphanalysis_pb.FootprintsFromRecordings_ValueView, object.LocalReference] {
		h := &minimumCachedGraphletHeight
		return util.Must(computeWithTreeKeyTypes(record(h, h, h), hoistedKeys, maximumSourceKeys, treeKeyTypeReferences))
	}

	// The replays need to be equal to the ones of a FootprintCounter
	// that is given the parameters in the key, the height of the
	// recordings, and the builders' limits on value leaves and impure
	// keys.
	requireReplays := func(t *testing.T, value model_core.Message[model_graphanalysis_pb.FootprintsFromRecordings_ValueView, object.LocalReference], hoistedKeys *model_evaluation.HoistedKeys, maximumSourceKeys, minimumCachedGraphletHeight uint32) []graphanalysis.FootprintReplay {
		counter := graphanalysis.NewFootprintCounter(hoistedKeys, footprintCountKeyTypes, graphanalysis.FootprintCountParameters{
			MaximumSourceKeys:           int(maximumSourceKeys),
			MaximumValueLeaves:          model_evaluation.MaximumFootprintValueLeaves,
			MaximumImpureKeys:           model_evaluation.MaximumFootprintImpureKeys,
			MinimumCachedGraphletHeight: minimumCachedGraphletHeight,
		})
		requireCost := func(expected graphanalysis.BuildCost, actual model_graphanalysis_pb.FootprintsFromRecordings_EvaluationCostView) {
			require.Equal(t, uint32(expected.TagResolves), actual.GetTagResolves())
			require.Equal(t, uint32(expected.TagsWritten), actual.GetTagsWritten())
			require.Equal(t, uint32(expected.Rounds), actual.GetRounds())
			require.Equal(t, uint64(expected.BytesWritten), actual.GetBytesWritten())
			require.Equal(t, uint32(expected.ObjectReads), actual.GetObjectReads())
			require.Equal(t, uint32(expected.KeyStates), actual.GetKeyStates())
		}
		replayMessages := value.Message.GetReplays().ToSlice()
		require.Len(t, replayMessages, len(series))
		var replays []graphanalysis.FootprintReplay
		for i, outcomes := range series {
			var replay graphanalysis.FootprintReplay
			replay.WithoutFootprints, replay.WithFootprints = counter.Count(outcomes)
			requireCost(replay.WithoutFootprints, replayMessages[i].GetWithoutFootprints())
			requireCost(replay.WithFootprints, replayMessages[i].GetWithFootprints())
			replays = append(replays, replay)
		}
		require.Equal(t, graphanalysis.FootprintsPayOff(replays), value.Message.GetFootprintsPayOff())
		return replays
	}

	t.Run("Parameters", func(t *testing.T) {
		// The height from which graphlets are written is taken
		// from the recordings, and changes the tags that are
		// written. At height zero, all graphlets are written.
		noHoistedKeys := model_evaluation.NewHoistedKeys(nil)
		allGraphlets := requireReplays(t, compute(0, noHoistedKeys, 2), noHoistedKeys, 2, 0)
		fewGraphlets := requireReplays(t, compute(100, noHoistedKeys, 2), noHoistedKeys, 2, 100)
		require.Greater(t, allGraphlets[0].WithoutFootprints.TagsWritten, fewGraphlets[0].WithoutFootprints.TagsWritten)

		// The maximum number of source keys is part of the key.
		// Key 30 reads files 11 and 12. If only one source key
		// is permitted, its footprint is coarsened to module 10,
		// so that the cold build writes a shorter list of source
		// keys.
		oneSourceKey := requireReplays(t, compute(0, noHoistedKeys, 1), noHoistedKeys, 1, 0)
		require.Greater(t, allGraphlets[0].WithFootprints.BytesWritten, oneSourceKey[0].WithFootprints.BytesWritten)
	})

	t.Run("InvalidKey", func(t *testing.T) {
		noHoistedKeys := model_evaluation.NewHoistedKeys(nil)
		_, err := computeWithTreeKeyTypes(record(new(uint32(6)), new(uint32(6)), new(uint32(6))), noHoistedKeys, 0, treeKeyTypeReferences)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Maximum number of source keys of footprints is zero"), err)

		_, err = computeWithTreeKeyTypes(record(new(uint32(6)), new(uint32(6)), new(uint32(6))), noHoistedKeys, 2, protorecord.BuildRepeatedInt(uint64(treeKeyType), uint64(treeKeyType)))
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Reference at index 1 of tree key types is not higher than the one before it"), err)
	})

	t.Run("DifferentHeights", func(t *testing.T) {
		// All recordings need to have the same height, as the
		// tags that builds write are counted at that height.
		noHoistedKeys := model_evaluation.NewHoistedKeys(nil)
		_, err := computeWithTreeKeyTypes(record(new(uint32(6)), new(uint32(6)), new(uint32(4))), noHoistedKeys, 2, treeKeyTypeReferences)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Recording at index 2 has minimum height of cached graphlets 4, while the recording at index 0 has 6"), err)
	})

	t.Run("NoHeight", func(t *testing.T) {
		// Recordings of builds whose results don't state the
		// height can't be replayed, as it is not known which
		// tags the builds wrote.
		noHoistedKeys := model_evaluation.NewHoistedKeys(nil)
		_, err := computeWithTreeKeyTypes(record(new(uint32(6)), nil, new(uint32(6))), noHoistedKeys, 2, treeKeyTypeReferences)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Recording at index 1 does not state the minimum height of cached graphlets, as the builder or client that recorded it predates it; record the build again"), err)
	})

	t.Run("HoistedKeys", func(t *testing.T) {
		// Keys 20 and 22 are hoisted, so that the cold build
		// writes their graphlets, even though they are not tall
		// enough.
		hoistedKeys := model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
			model_evaluation_pb.KeyReferenceType_KEY: {20, 22},
		})
		noHoistedKeys := model_evaluation.NewHoistedKeys(nil)
		hoisted := requireReplays(t, compute(100, hoistedKeys, 2), hoistedKeys, 2, 100)
		notHoisted := requireReplays(t, compute(100, noHoistedKeys, 2), noHoistedKeys, 2, 100)
		require.Greater(t, hoisted[0].WithoutFootprints.TagsWritten, notHoisted[0].WithoutFootprints.TagsWritten)
	})
}
