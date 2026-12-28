package graphanalysis

import (
	"context"
	"maps"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// buildKeys converts a list of keys to the form in which they are stored
// in recordings, which is sorted and without duplicates.
func buildKeys(keys []Key) protorecord.Built[protorecord.RepeatedInt[uint64]] {
	references := make([]uint64, 0, len(keys))
	for _, key := range keys {
		references = append(references, uint64(key))
	}
	slices.Sort(references)
	return protorecord.BuildRepeatedInt(slices.Compact(references)...)
}

// readKeys performs the inverse of buildKeys.
func readKeys(references protorecord.RepeatedInt[uint64]) []Key {
	if references.Len() == 0 {
		return nil
	}
	keys := make([]Key, 0, references.Len())
	for reference := range references.Values() {
		keys = append(keys, Key(reference))
	}
	return keys
}

// RecordedKeysCreator is capable of creating objects of the B-tree in
// which the keys of a recording are stored.
type RecordedKeysCreator[TMetadata model_core.ReferenceMetadata] = model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_graphanalysis_pb.RecordedKeysView]]

// NewRecording converts outcomes to a recording that can be placed in
// storage. Its keys are stored in a B-tree, as recordings of large
// builds don't fit in a single object.
func NewRecording[TMetadata model_core.ReferenceMetadata](ctx context.Context, outcomes *Outcomes, btreeOptions btree.Options[TMetadata], keysCreator RecordedKeysCreator[TMetadata]) (model_core.PatchedMessage[*model_graphanalysis_pb.RecordingBuilder, TMetadata], error) {
	var bad model_core.PatchedMessage[*model_graphanalysis_pb.RecordingBuilder, TMetadata]
	if len(outcomes.KeyReferenceTypes) == 0 {
		return bad, status.Error(codes.InvalidArgument, "No key reference types are provided")
	}

	keysBuilder := btree.NewBuilder(
		ctx,
		btreeOptions,
		keysCreator,
		btree.Summarizer[model_graphanalysis_pb.RecordedKeyView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_graphanalysis_pb.RecordedKeyView]{}),
	)
	defer keysBuilder.Discard()
	for _, key := range slices.Sorted(maps.Keys(outcomes.Keys)) {
		outcome := outcomes.Keys[key]
		if len(outcome.KeyReferences) != len(outcomes.KeyReferenceTypes) {
			return bad, status.Errorf(codes.InvalidArgument, "Key %016x has %d references, while there are %d key reference types", uint64(key), len(outcome.KeyReferences), len(outcomes.KeyReferenceTypes))
		}
		if Key(outcome.KeyReferences[0]) != key {
			return bad, status.Errorf(codes.InvalidArgument, "References of key %016x do not start with that of the key itself", uint64(key))
		}
		if err := keysBuilder.PushChild(model_core.NewSimplePatchedMessage[TMetadata](
			btree.NewLeaf[model_graphanalysis_pb.RecordedKeyView, wellknown.EmptyView](
				(&model_graphanalysis_pb.RecordedKeyBuilder{}).
					SetKeyReferences(protorecord.BuildRepeatedInt(outcome.KeyReferences...)).
					SetValueReference(outcome.ValueReference).
					SetDependencyReferences(buildKeys(outcome.Dependencies)).
					Build(),
				struct{}{},
			),
		)); err != nil {
			return bad, err
		}
	}
	keys, err := keysBuilder.FinalizeList()
	if err != nil {
		return bad, err
	}
	recording := (&model_graphanalysis_pb.RecordingBuilder{}).
		SetKeyReferenceTypes(protorecord.BuildRepeatedInt(outcomes.KeyReferenceTypes...)).
		SetKeys(btree.BuildAll(keys.Message))
	if h := outcomes.MinimumCachedGraphletHeight; h != nil {
		recording.SetMinimumCachedGraphletHeight(*h)
	}
	return model_core.NewPatchedMessage(recording, keys.Patcher), nil
}

// RecordedKeysReader is capable of reading objects of the B-tree in
// which the keys of a recording are stored.
type RecordedKeysReader[TReference any] = model_parser.MessageObjectReader[TReference, list_pb.ListView[model_graphanalysis_pb.RecordedKeysView]]

// NewOutcomesFromRecording converts a recording back to the outcomes
// from which it was created.
func NewOutcomesFromRecording[TReference object.BasicReference](ctx context.Context, keysReader RecordedKeysReader[TReference], recording model_core.Message[model_graphanalysis_pb.RecordingView, TReference]) (*Outcomes, error) {
	keyReferenceTypes := slices.Collect(recording.Message.GetKeyReferenceTypes().Values())
	if len(keyReferenceTypes) == 0 {
		return nil, status.Error(codes.InvalidArgument, "No key reference types are provided")
	}
	outcomes := &Outcomes{
		KeyReferenceTypes: keyReferenceTypes,
		Keys:              map[Key]Outcome{},
	}
	if recording.Message.HasMinimumCachedGraphletHeight() {
		outcomes.MinimumCachedGraphletHeight = new(recording.Message.GetMinimumCachedGraphletHeight())
	}

	var previousKey Key
	var errIter error
	for recordedKey := range btree.AllLeaves(
		ctx,
		keysReader,
		model_core.Nested(recording, recording.Message.GetKeys()),
		&errIter,
	) {
		m := recordedKey.Message
		keyReferences := slices.Collect(m.GetKeyReferences().Values())
		if len(keyReferences) != len(keyReferenceTypes) {
			return nil, status.Errorf(codes.InvalidArgument, "Key has %d references, while there are %d key reference types", len(keyReferences), len(keyReferenceTypes))
		}
		key := Key(keyReferences[0])
		if len(outcomes.Keys) > 0 && key <= previousKey {
			return nil, status.Errorf(codes.InvalidArgument, "Key %016x is not higher than the one before it", uint64(key))
		}
		previousKey = key

		outcomes.Keys[key] = Outcome{
			KeyReferences:  keyReferences,
			ValueReference: m.GetValueReference(),
			Dependencies:   readKeys(m.GetDependencyReferences()),
		}
	}
	if errIter != nil {
		return nil, util.StatusWrap(errIter, "Failed to iterate keys")
	}
	return outcomes, nil
}
