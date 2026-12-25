package evaluation_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/types/known/wrapperspb"
)

func newCacheTestReader[TMessage model_core.ViewParser[TMessage]](h *cacheTestHarness) model_parser.MessageObjectReader[object.LocalReference, TMessage] {
	return model_parser.NewParsedObjectReader(
		h.storage,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](h.cacheDeterministicEncoder),
			model_parser.NewProtoObjectParser[object.LocalReference, TMessage](),
		),
	)
}

// readOutcomes returns the outcomes of the last build.
func (h *cacheTestHarness) readOutcomes(ctx context.Context, t *testing.T) *graphanalysis.Outcomes {
	results := h.evaluations.Decay()
	// The harness requests a different key during every build.
	action := protorecord.ToView(
		(&model_evaluation_pb.ActionBuilder{}).
			SetRequestedKeys(protorecord.BuildRepeatedMessage(
				(&model_evaluation_pb.KeysBuilder{}).
					SetLeaf((&model_core_pb.AnyBuilder{}).
						SetValue(newTestKey(&wrapperspb.StringValue{Value: fmt.Sprintf("probe-%d", h.builds)})).
						Build()).
					Build(),
			)).
			Build(),
	)
	outcomes, err := graphanalysis.ReadOutcomes(
		ctx,
		&graphanalysis.OutcomesReaders[object.LocalReference]{
			Evaluations: newCacheTestReader[list_pb.ListView[model_evaluation_pb.EvaluationsView]](h),
			Graphlet:    h.graphletReader,
			Evaluation:  newCacheTestReader[model_evaluation_pb.EvaluationView](h),
			Keys:        h.keysReader,
		},
		object.SHA256V1ReferenceFormat,
		model_core.NewSimpleMessage[object.LocalReference](action.GetRequestedKeys()),
		model_core.Nested(results, results.Message.GetElements()),
	)
	require.NoError(t, err)
	return outcomes
}

func cacheTestGraphKey(n uint32) graphanalysis.Key {
	return graphanalysis.Key(binary.LittleEndian.Uint64(cacheTestKeyReference(n).GetRawReference()))
}

// TestRecursiveComputerOutcomes validates that the outcomes of builds
// describe the full build graph, regardless of which parts of it were
// obtained from the cache, and of which keys are hoisted.
func TestRecursiveComputerOutcomes(t *testing.T) {
	testRecursiveComputerOutcomes(t, cacheTestResidentKeys{})
}

func testRecursiveComputerOutcomes(t *testing.T, residentKeys cacheTestResidentKeys) {
	ctx := context.Background()

	// Every leaf depends on an extraction, which yields a single bit
	// of key A. The root key depends on so many keys that its list
	// of dependencies is spilled. The constant key does not depend
	// on any input.
	const keyA, keyRoot, keyConstant = 1, 2, 3
	const firstExtraction, firstLeaf, count = 1000, 2000, 500
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum, ok := get(keyConstant)
			for i := uint32(0); i < count; i++ {
				value, okValue := get(firstLeaf + i)
				sum += value
				ok = ok && okValue
			}
			return sum, ok
		},
		keyConstant: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return 7, true
		},
	}
	for i := uint32(0); i < count; i++ {
		functions[firstExtraction+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(keyA)
			return a >> (i % 32) & 1, ok
		}
		functions[firstLeaf+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(firstExtraction + i)
			return v + 1, ok
		}
	}

	build := func(h *cacheTestHarness, a uint32) (map[graphanalysis.Key]graphanalysis.Outcome, int) {
		_, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: a}, keyRoot)
		outcomes := h.readOutcomes(ctx, t)

		// The only key on which no other keys depend should be
		// the one that the harness uses to obtain the value of
		// the root key. It is different for every build, so
		// leave it out of the comparison.
		roots := outcomes.GetRoots()
		require.Len(t, roots, 1)
		probe, ok := outcomes.Keys[roots[0]]
		require.True(t, ok)
		require.Equal(t, []graphanalysis.Key{cacheTestGraphKey(keyRoot)}, probe.Dependencies)
		keyTypeReference := util.Must(model_evaluation.NewKeyTypeReference(protorecord.ToView((wellknown.StringValueView{}).Type()), object.SHA256V1ReferenceFormat))
		require.Equal(t, []uint64{uint64(roots[0]), uint64(roots[0]), uint64(keyTypeReference)}, probe.KeyReferences)
		delete(outcomes.Keys, roots[0])
		return outcomes.Keys, len(evaluations)
	}

	// Outcomes should contain the input, the root, all extractions
	// and all leaves. They should not contain the constant key.
	expected, evaluationsCount := build(residentKeys.newHarness(t), 1<<3)
	require.NotZero(t, evaluationsCount)
	require.Len(t, expected, 2+2*count)
	require.Contains(t, expected, cacheTestGraphKey(keyA))
	require.NotContains(t, expected, cacheTestGraphKey(keyConstant))
	require.Len(t, expected[cacheTestGraphKey(keyRoot)].Dependencies, count)

	var extractions, mixture []uint32
	for i := uint32(0); i < count; i++ {
		extractions = append(extractions, firstExtraction+i)
		if i%2 == 0 {
			mixture = append(mixture, firstExtraction+i)
		}
		if i%3 == 0 {
			mixture = append(mixture, firstLeaf+i)
		}
	}
	for name, testCase := range map[string]struct {
		hoistedKeys []uint32
	}{
		"Empty":       {},
		"Extractions": {hoistedKeys: extractions},
		"Mixture":     {hoistedKeys: mixture},
	} {
		t.Run(name, func(t *testing.T) {
			// Perform the same build while a different one
			// is cached, causing part of the keys to be
			// evaluated.
			h := residentKeys.newHarness(t)
			h.hoistedKeys = testCase.hoistedKeys
			other, fullEvaluationsCount := build(h, 0)
			require.NotEqual(t, expected, other)
			actual, evaluationsCount := build(h, 1<<3)
			require.Less(t, evaluationsCount, fullEvaluationsCount)
			require.NotZero(t, evaluationsCount)
			require.Equal(t, expected, actual)

			// Perform the same build once more, obtaining
			// all results from the cache.
			actual, evaluationsCount = build(h, 1<<3)
			require.Zero(t, evaluationsCount)
			require.Equal(t, expected, actual)
		})
	}

	t.Run("SetChanges", func(t *testing.T) {
		// If the set changes between builds, graphlets that are
		// obtained from the cache and ones that are created
		// hoist different keys.
		h := residentKeys.newHarness(t)
		h.hoistedKeys = extractions
		build(h, 0)
		h.hoistedKeys = mixture
		build(h, 1<<5)
		h.hoistedKeys = nil
		actual, evaluationsCount := build(h, 1<<3)
		require.NotZero(t, evaluationsCount)
		require.Equal(t, expected, actual)

		h.hoistedKeys = extractions
		actual, evaluationsCount = build(h, 1<<3)
		require.Zero(t, evaluationsCount)
		require.Equal(t, expected, actual)
	})
}
