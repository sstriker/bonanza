package graphanalysis

import (
	"context"
	"fmt"
	"iter"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (c *baseComputer[TReference, TMetadata]) ComputeFootprintsFromRecordingsValue(ctx context.Context, key model_core.Message[model_graphanalysis_pb.FootprintsFromRecordings_KeyView, TReference], e FootprintsFromRecordingsEnvironment[TReference, TMetadata]) (PatchedFootprintsFromRecordingsValue[TMetadata], error) {
	encoder, err := c.binaryEncoderFactory.NewDeterministicBinaryEncoder(
		key.Message.GetEvaluationEncoders(),
		uint32(c.referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return PatchedFootprintsFromRecordingsValue[TMetadata]{}, fmt.Errorf("invalid evaluation encoders: %w", err)
	}
	hoistedKeys, err := model_evaluation.NewHoistedKeysFromView(key.Message.GetHoistedKeys())
	if err != nil {
		return PatchedFootprintsFromRecordingsValue[TMetadata]{}, fmt.Errorf("invalid hoisted keys: %w", err)
	}
	// Builders cap the number of source keys that actions request,
	// so the replay does the same.
	maximumSourceKeys := min(key.Message.GetMaximumFootprintSourceKeys(), model_evaluation.MaximumFootprintSourceKeys)
	if maximumSourceKeys == 0 {
		return PatchedFootprintsFromRecordingsValue[TMetadata]{}, status.Error(codes.InvalidArgument, "Maximum number of source keys of footprints is zero")
	}
	treeKeyTypes, err := newKeyTypeReferenceSet("tree", key.Message.GetTreeKeyTypeReferences().Values())
	if err != nil {
		return PatchedFootprintsFromRecordingsValue[TMetadata]{}, err
	}
	footprintLeafKeyTypes, err := newKeyTypeReferenceSet("footprint leaf", key.Message.GetFootprintLeafKeyTypeReferences().Values())
	if err != nil {
		return PatchedFootprintsFromRecordingsValue[TMetadata]{}, err
	}
	lookupKeyTypes, err := newKeyTypeReferenceSet("lookup", key.Message.GetLookupKeyTypeReferences().Values())
	if err != nil {
		return PatchedFootprintsFromRecordingsValue[TMetadata]{}, err
	}
	impureKeyTypes, err := newKeyTypeReferenceSet("impure", key.Message.GetImpureKeyTypeReferences().Values())
	if err != nil {
		return PatchedFootprintsFromRecordingsValue[TMetadata]{}, err
	}

	// Read recordings one at a time. As the counter only retains the
	// last one, the amount of memory needed does not depend on the
	// number of recordings. The tags that builds write depend on the
	// height of graphlets that builders write, which the recordings
	// state. Recordings of builds whose results did not state it
	// can't be replayed, as the tags that the builds wrote are not
	// known. The counter is created once the first one is read.
	recordingReader := NewRecordingReader(c.parsedObjectPoolIngester, encoder)
	var counter *FootprintCounter
	var minimumCachedGraphletHeight uint32
	var replays []FootprintReplay
	var replayMessages []protorecord.Built[model_graphanalysis_pb.FootprintsFromRecordings_ReplayView]
	for i, recordingReferenceMessage := range key.Message.GetRecordingReferences().All() {
		recordingReference, err := model_core.FlattenDecodableReference(model_core.Nested(key, recordingReferenceMessage))
		if err != nil {
			return PatchedFootprintsFromRecordingsValue[TMetadata]{}, fmt.Errorf("invalid recording reference at index %d: %w", i, err)
		}
		outcomes, err := recordingReader.ReadOutcomes(ctx, recordingReference)
		if err != nil {
			return PatchedFootprintsFromRecordingsValue[TMetadata]{}, fmt.Errorf("failed to read recording at index %d: %w", i, err)
		}
		if outcomes.MinimumCachedGraphletHeight == nil {
			return PatchedFootprintsFromRecordingsValue[TMetadata]{}, status.Errorf(codes.InvalidArgument, "Recording at index %d does not state the minimum height of cached graphlets, as the builder or client that recorded it predates it; record the build again", i)
		}
		if counter == nil {
			minimumCachedGraphletHeight = *outcomes.MinimumCachedGraphletHeight
			counter = NewFootprintCounter(
				hoistedKeys,
				FootprintKeyTypes{
					Tree:          treeKeyTypes,
					FootprintLeaf: footprintLeafKeyTypes,
					Lookup:        lookupKeyTypes,
					Impure:        impureKeyTypes,
				},
				FootprintCountParameters{
					MaximumSourceKeys:           int(maximumSourceKeys),
					MaximumValueLeaves:          model_evaluation.MaximumFootprintValueLeaves,
					MaximumImpureKeys:           model_evaluation.MaximumFootprintImpureKeys,
					MinimumCachedGraphletHeight: minimumCachedGraphletHeight,
				},
			)
		} else if *outcomes.MinimumCachedGraphletHeight != minimumCachedGraphletHeight {
			return PatchedFootprintsFromRecordingsValue[TMetadata]{}, status.Errorf(codes.InvalidArgument, "Recording at index %d has minimum height of cached graphlets %d, while the recording at index 0 has %d", i, *outcomes.MinimumCachedGraphletHeight, minimumCachedGraphletHeight)
		}
		var replay FootprintReplay
		replay.WithoutFootprints, replay.WithFootprints = counter.Count(outcomes)
		replays = append(replays, replay)
		replayMessages = append(
			replayMessages,
			(&model_graphanalysis_pb.FootprintsFromRecordings_ReplayBuilder{}).
				SetWithoutFootprints(newEvaluationCostBuilder(replay.WithoutFootprints).Build()).
				SetWithFootprints(newEvaluationCostBuilder(replay.WithFootprints).Build()).
				Build(),
		)
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_graphanalysis_pb.FootprintsFromRecordings_ValueBuilder{}).
			SetReplays(protorecord.BuildRepeatedMessage(replayMessages...)).
			SetFootprintsPayOff(FootprintsPayOff(replays)),
	), nil
}

// newKeyTypeReferenceSet returns a set containing references of types
// of keys, which need to be sorted and free of duplicates.
func newKeyTypeReferenceSet(name string, references iter.Seq[uint64]) (map[uint64]struct{}, error) {
	set := map[uint64]struct{}{}
	i := 0
	var previousReference uint64
	for reference := range references {
		if i > 0 && reference <= previousReference {
			return nil, status.Errorf(codes.InvalidArgument, "Reference at index %d of %s key types is not higher than the one before it", i, name)
		}
		set[reference] = struct{}{}
		previousReference = reference
		i++
	}
	return set, nil
}

func newEvaluationCostBuilder(cost BuildCost) *model_graphanalysis_pb.FootprintsFromRecordings_EvaluationCostBuilder {
	return (&model_graphanalysis_pb.FootprintsFromRecordings_EvaluationCostBuilder{}).
		SetTagResolves(uint32(cost.TagResolves)).
		SetTagsWritten(uint32(cost.TagsWritten)).
		SetRounds(uint32(cost.Rounds)).
		SetBytesWritten(uint64(cost.BytesWritten)).
		SetObjectReads(uint32(cost.ObjectReads)).
		SetKeyStates(uint32(cost.KeyStates))
}
