package evaluation_test

import (
	"bytes"
	"context"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// TestRecursiveComputerFrontierKeysNeverNested checks that keys whose
// types are part of the frontier are never nested into the graphlets of
// their parents, even if their key reference would cause them to be.
// Their parents then depend on them only through their key and value.
func TestRecursiveComputerFrontierKeysNeverNested(t *testing.T) {
	ctx := context.Background()
	const keyA, keyD = 1, 100

	// Pick a key of the frontier whose reference sorts before the
	// one of D, meaning that D would nest it without a frontier.
	keyF := uint32(cacheTestFrontierKeyBase)
	for bytes.Compare(cacheTestKeyReference(keyF).GetRawReference(), cacheTestKeyReference(keyD).GetRawReference()) >= 0 {
		keyF++
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			f, ok := get(keyF)
			return f + 1, ok
		},
		keyF: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(keyA)
			return a * 2, ok
		},
	}

	// getTopLevelKeys builds D and returns which of D and F are
	// part of the evaluations of D at the top level, as opposed to
	// being nested into the graphlet of D.
	getTopLevelKeys := func(t *testing.T, frontier *model_evaluation.Frontier) []uint32 {
		h := newCacheTestHarness(t)
		h.frontier = frontier
		topLevelKeys := []uint32{}
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ksD, err := rc.GetOrCreateKeyState(cacheTestKey(keyD))
			require.NoError(t, err)
			evaluations, err := rc.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksD})
			require.NoError(t, err)
			for _, key := range []uint32{keyD, keyF} {
				for _, node := range evaluations.Message {
					if bytes.Equal(node.Summary, cacheTestKeyReference(key).GetRawReference()) {
						topLevelKeys = append(topLevelKeys, key)
					}
				}
			}
			evaluations.Discard()
		}
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyA: 3}, keyD)
		require.Equal(t, uint32(7), value)

		// A subsequent build obtains everything from the cache.
		h.inspect = nil
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 3}, keyD)
		require.Equal(t, uint32(7), value)
		require.Empty(t, evaluations)
		return topLevelKeys
	}

	require.Equal(t, []uint32{keyD}, getTopLevelKeys(t, nil))
	require.Equal(t, []uint32{keyD, keyF}, getTopLevelKeys(t, cacheTestFrontier))
}
