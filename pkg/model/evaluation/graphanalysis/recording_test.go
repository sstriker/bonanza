package graphanalysis_test

import (
	"context"
	"encoding/binary"
	"sync"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testMetadata struct{}

func (testMetadata) Discard() {}

// testEnvironment is a simple environment for evaluating keys that
// stores objects in memory.
type testEnvironment struct {
	lock    sync.Mutex
	objects map[object.LocalReference]*object.Contents
}

func newTestEnvironment() *testEnvironment {
	return &testEnvironment{
		objects: map[object.LocalReference]*object.Contents{},
	}
}

func (e *testEnvironment) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.ReferenceMetadata]) (model_core.ReferenceMetadata, error) {
	e.lock.Lock()
	e.objects[createdObject.Contents.GetLocalReference()] = createdObject.Contents
	e.lock.Unlock()
	return testMetadata{}, nil
}

func (*testEnvironment) CaptureExistingObject(reference object.LocalReference) model_core.ReferenceMetadata {
	return testMetadata{}
}

func (*testEnvironment) ReferenceObject(capturedObject model_core.MetadataEntry[model_core.ReferenceMetadata]) object.LocalReference {
	return capturedObject.LocalReference
}

func (e *testEnvironment) ReadObject(ctx context.Context, reference object.LocalReference) (model_core.Message[[]byte, object.LocalReference], error) {
	e.lock.Lock()
	contents, ok := e.objects[reference]
	e.lock.Unlock()
	if !ok {
		return model_core.Message[[]byte, object.LocalReference]{}, status.Error(codes.NotFound, "Object not found")
	}
	return model_core.NewRawMessage(contents), nil
}

func (e *testEnvironment) newIngester() *model_parser.ParsedObjectPoolIngester[object.LocalReference] {
	return model_parser.NewParsedObjectPoolIngester[object.LocalReference](
		model_parser.NewParsedObjectPool(
			eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](),
			/* maximumCount = */ 100,
			/* maximumSizeBytes = */ 1e7,
		),
		e,
	)
}

func newTestReader[TMessage model_core.ViewParser[TMessage]](e *testEnvironment, encoder model_encoding.DeterministicBinaryEncoder) model_parser.MessageObjectReader[object.LocalReference, TMessage] {
	return model_parser.LookupParsedObjectReader(
		e.newIngester(),
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](encoder),
			model_parser.NewProtoObjectParser[object.LocalReference, TMessage](),
		),
	)
}

// newTestOutcomes creates outcomes in which every key depends on the
// ones before it. The last key is the one that was requested.
func newTestOutcomes(count graphanalysis.Key) *graphanalysis.Outcomes {
	outcomes := &graphanalysis.Outcomes{
		KeyReferenceTypes: []model_evaluation_pb.KeyReferenceType{
			model_evaluation_pb.KeyReferenceType_KEY,
			model_evaluation_pb.KeyReferenceType_ERASED_KEY,
			model_evaluation_pb.KeyReferenceType_KEY_TYPE,
		},
		Keys:                        map[graphanalysis.Key]graphanalysis.Outcome{},
		MinimumCachedGraphletHeight: new(uint32(6)),
	}
	keyTypeReferences := [...]uint64{
		uint64(util.Must(model_evaluation.NewKeyTypeReference(protorecord.ToView((model_evaluation_pb.ProgressCounterView{}).Type()), object.SHA256V1ReferenceFormat))),
		uint64(util.Must(model_evaluation.NewKeyTypeReference(protorecord.ToView((list_pb.ListView[model_evaluation_pb.EvaluationsView]{}).Type()), object.SHA256V1ReferenceFormat))),
	}
	for key := graphanalysis.Key(1); key <= count; key++ {
		outcome := graphanalysis.Outcome{
			KeyReferences:  []uint64{uint64(key), uint64(key / 10), keyTypeReferences[key/10%2]},
			ValueReference: uint64(key%10) * 0x123456789,
		}
		for dependency := max(1, int(key)-3); dependency < int(key); dependency++ {
			outcome.Dependencies = append(outcome.Dependencies, graphanalysis.Key(dependency))
		}
		outcomes.Keys[key] = outcome
	}
	return outcomes
}

func TestNewOutcomesFromRecording(t *testing.T) {
	read := func(keyReferenceTypes []model_evaluation_pb.KeyReferenceType, keys ...*model_graphanalysis_pb.RecordedKeyBuilder) error {
		var nodes []protorecord.Built[model_graphanalysis_pb.RecordedKeysView]
		for _, key := range keys {
			nodes = append(nodes, (&model_graphanalysis_pb.RecordedKeysBuilder{}).SetLeaf(key.Build()).Build())
		}
		_, err := graphanalysis.NewOutcomesFromRecording[object.LocalReference](
			t.Context(),
			nil,
			model_core.NewSimpleMessage[object.LocalReference](protorecord.ToView(
				(&model_graphanalysis_pb.RecordingBuilder{}).
					SetKeyReferenceTypes(protorecord.BuildRepeatedInt(keyReferenceTypes...)).
					SetKeys(protorecord.BuildRepeatedMessage(nodes...)).
					Build(),
			)),
		)
		return err
	}

	keyReferenceTypes := []model_evaluation_pb.KeyReferenceType{
		model_evaluation_pb.KeyReferenceType_KEY,
		model_evaluation_pb.KeyReferenceType_KEY_TYPE,
	}
	require.NoError(t, read(keyReferenceTypes))
	require.NoError(t, read(
		keyReferenceTypes,
		(&model_graphanalysis_pb.RecordedKeyBuilder{}).SetKeyReferences(protorecord.BuildRepeatedInt[uint64](1, 2)),
	))
	testutil.RequireEqualStatus(
		t,
		status.Error(codes.InvalidArgument, "No key reference types are provided"),
		read(nil),
	)
	testutil.RequireEqualStatus(
		t,
		status.Error(codes.InvalidArgument, "Key 0000000000000001 is not higher than the one before it"),
		read(
			keyReferenceTypes,
			(&model_graphanalysis_pb.RecordedKeyBuilder{}).SetKeyReferences(protorecord.BuildRepeatedInt[uint64](1, 2)),
			(&model_graphanalysis_pb.RecordedKeyBuilder{}).SetKeyReferences(protorecord.BuildRepeatedInt[uint64](1, 3)),
		),
	)
	testutil.RequireEqualStatus(
		t,
		status.Error(codes.InvalidArgument, "Key has 0 references, while there are 2 key reference types"),
		read(
			keyReferenceTypes,
			(&model_graphanalysis_pb.RecordedKeyBuilder{}).SetValueReference(1),
		),
	)
	testutil.RequireEqualStatus(
		t,
		status.Error(codes.InvalidArgument, "Key has 3 references, while there are 2 key reference types"),
		read(
			keyReferenceTypes,
			(&model_graphanalysis_pb.RecordedKeyBuilder{}).SetKeyReferences(protorecord.BuildRepeatedInt[uint64](1, 4)),
			(&model_graphanalysis_pb.RecordedKeyBuilder{}).SetKeyReferences(protorecord.BuildRepeatedInt[uint64](2, 3, 4)),
		),
	)
}

func TestNewRecordingSharesObjects(t *testing.T) {
	// If a key is added or changed, most of the objects of the
	// recording should remain the same. This should even be the case
	// if the key that is added has a type that was not used before.
	encoder, err := model_encoding.NewBinaryEncoderFactory(true).NewDeterministicBinaryEncoder(
		protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]{},
		uint32(object.SHA256V1ReferenceFormat.GetMaximumObjectSizeBytes()),
	)
	require.NoError(t, err)
	e := newTestEnvironment()
	record := func(outcomes *graphanalysis.Outcomes) {
		recording, err := graphanalysis.NewRecording(
			t.Context(),
			outcomes,
			btree.Options[model_core.ReferenceMetadata]{
				Capturer:           e,
				ChunkingParameters: util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
			},
			model_core.NewDeterministicMessageObjectCreator[model_core.ReferenceMetadata, list_pb.ListView[model_graphanalysis_pb.RecordedKeysView]](object.SHA256V1ReferenceFormat, encoder),
		)
		require.NoError(t, err)
		recording.Discard()
	}

	outcomes := newTestOutcomes(10000)
	record(outcomes)
	initialCount := len(e.objects)
	require.Greater(t, initialCount, 100)
	record(outcomes)
	require.Len(t, e.objects, initialCount)

	keyTypeReference := util.Must(model_evaluation.NewKeyTypeReference(protorecord.ToView((model_evaluation_pb.EvaluationView{}).Type()), object.SHA256V1ReferenceFormat))
	outcomes.Keys[0] = graphanalysis.Outcome{KeyReferences: []uint64{0, 0, uint64(keyTypeReference)}, ValueReference: 1}
	outcomes.Keys[5000] = graphanalysis.Outcome{KeyReferences: outcomes.Keys[5000].KeyReferences, ValueReference: 2}
	record(outcomes)
	require.Greater(t, len(e.objects), initialCount)
	require.Less(t, len(e.objects), initialCount+15)
}

func TestComputeRecordingFromEvaluationsValue(t *testing.T) {
	ctx := t.Context()
	referenceFormat := object.SHA256V1ReferenceFormat
	binaryEncoderFactory := model_encoding.NewBinaryEncoderFactory( /* permitUnencryptedBinaryEncoders = */ true)
	var evaluationEncoders protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]
	encoder, err := binaryEncoderFactory.NewDeterministicBinaryEncoder(evaluationEncoders, uint32(referenceFormat.GetMaximumObjectSizeBytes()))
	require.NoError(t, err)
	e := newTestEnvironment()
	computer := graphanalysis.NewBaseComputer[object.LocalReference, model_core.ReferenceMetadata](
		e.newIngester(),
		referenceFormat,
		binaryEncoderFactory,
		util.Must(chunking.NewParameters(1024, 8*1024, referenceFormat)),
	)
	newKey := func(n uint64) protorecord.Built[model_core_pb.TopLevelAnyView] {
		return model_core.NewTopLevelAny(
			(model_evaluation_pb.ProgressCounterView{}).Type(),
			(&model_evaluation_pb.ProgressCounterBuilder{}).SetCurrent(n),
		)
	}
	compute := func(outcomesReference model_core.Decodable[object.LocalReference]) (graphanalysis.PatchedRecordingFromEvaluationsValue[model_core.ReferenceMetadata], error) {
		key, _ := model_core.SortAndSetReferences(util.Must(model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) (protorecord.Built[model_graphanalysis_pb.RecordingFromEvaluations_KeyView], error) {
			return (&model_graphanalysis_pb.RecordingFromEvaluations_KeyBuilder{}).
				SetEvaluationEncoders(protorecord.NewEmbedded(evaluationEncoders, func(int) *int { return nil })).
				SetRequestedKeys(protorecord.BuildRepeatedMessage((&model_evaluation_pb.KeysBuilder{}).
					SetLeaf((&model_core_pb.AnyBuilder{}).SetValue(newKey(1)).Build()).
					Build())).
				SetOutcomesReference(patcher.AddDecodableReference(model_core.CopyDecodable(
					outcomesReference,
					model_core.CaptureExistingObject(e, outcomesReference.Value),
				)).Build()).
				SetMinimumCachedGraphletHeight(4).
				Build(), nil
		})))
		return computer.ComputeRecordingFromEvaluationsValue(ctx, key.Decay(), e)
	}

	// Create the outcomes of a build in which key 1 depends on
	// key 2, which is an input.
	getKeyReference := func(n uint64) []byte {
		return util.Must(model_core.ComputeTopLevelMessageReference(
			model_core.NewSimpleTopLevelMessage[object.LocalReference](protorecord.ToView(newKey(n))),
			referenceFormat,
		)).GetRawReference()
	}
	newEvaluatedKey := func(n uint64, evaluation *model_evaluation_pb.EvaluationBuilder) *model_evaluation_pb.EvaluatedKeyBuilder {
		return (&model_evaluation_pb.EvaluatedKeyBuilder{}).
			SetKeyReference(getKeyReference(n)).
			SetGraphlet((&model_evaluation_pb.GraphletBuilder{}).
				SetEvaluation((&model_core_spill_pb.SpillableBuilder[model_evaluation_pb.GraphletView, model_evaluation_pb.EvaluationView]{}).
					SetInline(evaluation.Build()).
					Build()).
				Build())
	}
	createdOutcomes, err := model_core.NewDeterministicMessageObjectCreator[model_core.ReferenceMetadata, list_pb.ListView[model_evaluation_pb.EvaluationsView]](
		referenceFormat,
		encoder,
	).CreateObject(
		model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](
			(&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
				SetElements(protorecord.BuildRepeatedMessage(
					(&model_evaluation_pb.EvaluationsBuilder{}).SetLeaf(newEvaluatedKey(1, (&model_evaluation_pb.EvaluationBuilder{}).
						SetValue((&model_core_pb.OpaqueBuilder{}).SetValue([]byte("one")).Build()).
						SetDirectVariableDependencyKeys(
							(&model_core_spill_pb.SpillableListBuilder[model_evaluation_pb.EvaluationView, model_evaluation_pb.KeysView]{}).
								SetInline((&list_pb.ListBuilder[model_evaluation_pb.KeysView]{}).
									SetElements(protorecord.BuildRepeatedMessage((&model_evaluation_pb.KeysBuilder{}).
										SetLeaf((&model_core_pb.AnyBuilder{}).SetValue(newKey(2)).Build()).
										Build())).
									Build()).
								Build(),
						)).
						Build()).Build(),
					(&model_evaluation_pb.EvaluationsBuilder{}).SetLeaf(newEvaluatedKey(2, (&model_evaluation_pb.EvaluationBuilder{}).
						SetValue((&model_core_pb.OpaqueBuilder{}).SetValue([]byte("two")).Build())).Build()).Build(),
				)).Build(),
		),
	)
	require.NoError(t, err)
	_, err = e.CaptureCreatedObject(ctx, createdOutcomes.Value)
	require.NoError(t, err)
	outcomesReference := model_core.CopyDecodable(createdOutcomes, createdOutcomes.Value.Contents.GetLocalReference())

	patchedValue, err := compute(outcomesReference)
	require.NoError(t, err)
	value, _ := model_core.SortAndSetReferences(model_core.NewPatchedMessage(patchedValue.Message.Build(), patchedValue.Patcher))
	recordingReference, err := model_core.FlattenDecodableReference(model_core.Nested(value.Decay(), value.Message.GetRecordingReference()))
	require.NoError(t, err)

	// The recording should remain usable if the outcomes are removed
	// from storage.
	delete(e.objects, outcomesReference.Value)
	recording, err := newTestReader[model_graphanalysis_pb.RecordingView](e, encoder).ReadObject(ctx, recordingReference)
	require.NoError(t, err)
	outcomes, err := graphanalysis.NewOutcomesFromRecording(
		ctx,
		newTestReader[list_pb.ListView[model_graphanalysis_pb.RecordedKeysView]](e, encoder),
		recording,
	)
	require.NoError(t, err)
	key1 := graphanalysis.Key(binary.LittleEndian.Uint64(getKeyReference(1)))
	key2 := graphanalysis.Key(binary.LittleEndian.Uint64(getKeyReference(2)))
	require.Len(t, outcomes.Keys, 2)
	require.Equal(t, []graphanalysis.Key{key2}, outcomes.Keys[key1].Dependencies)
	require.Empty(t, outcomes.Keys[key2].Dependencies)
	require.NotEqual(t, outcomes.Keys[key1].ValueReference, outcomes.Keys[key2].ValueReference)
	require.Equal(t, []graphanalysis.Key{key1}, outcomes.GetRoots())
	require.Equal(t, new(uint32(4)), outcomes.MinimumCachedGraphletHeight)
	keyTypeReference := util.Must(model_evaluation.NewKeyTypeReference(protorecord.ToView((model_evaluation_pb.ProgressCounterView{}).Type()), object.SHA256V1ReferenceFormat))
	require.Equal(t, []uint64{uint64(key1), uint64(key1), uint64(keyTypeReference)}, outcomes.Keys[key1].KeyReferences)
	require.Equal(t, []uint64{uint64(key2), uint64(key2), uint64(keyTypeReference)}, outcomes.Keys[key2].KeyReferences)
}
