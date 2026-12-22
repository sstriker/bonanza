package evaluation_test

import (
	"context"
	"errors"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestRecursiveComputerMultipleRuns(t *testing.T) {
	// Evaluate multiple sets of keys using a single
	// RecursiveComputer. X and Y depend on S, while F and G fail
	// during the first run.
	ctx := context.Background()
	const keyI, keyS, keyX, keyY, keyF, keyG, keyZ = 1, 10, 11, 12, 13, 14, 15

	var errF error
	computer := &cacheTestComputer{
		functions: map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyS: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(keyI) },
			keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(keyS) },
			keyY: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(keyS) },
			keyF: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(keyS) },
			keyZ: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(keyS) },
			keyG: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(keyF) },
		},
		getFailure: func(key uint32) error {
			if key == keyF {
				return errF
			}
			return nil
		},
		evaluations: map[uint32]int{},
	}
	h := newCacheTestHarness(t)
	queuesFactory := model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](4)
	recursiveComputer, err := h.newRecursiveComputer(computer, queuesFactory.NewQueues(), map[uint32]uint32{keyI: 5})
	require.NoError(t, err)

	run := func(keys ...uint32) error {
		queues := queuesFactory.NewQueues()
		require.True(t, model_evaluation.BeginRunForTesting(recursiveComputer, queues))
		var keyStates []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]
		for _, key := range keys {
			keyState, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(key))
			require.NoError(t, err)
			keyStates = append(keyStates, keyState)
		}
		return model_evaluation.EvaluateAndUploadForTesting(ctx, recursiveComputer, queues, keyStates /* uploadConcurrency = */, 2)
	}

	// The failure of F should be reported.
	errF = errors.New("F is broken")
	require.ErrorContains(t, run(keyG), "F is broken")

	// Keys that did not fail should remain available during
	// subsequent runs, without obtaining them from the cache.
	h.storage.evictTags()
	require.NoError(t, run(keyX))
	require.NoError(t, run(keyY, keyX))
	require.Equal(t, 1, computer.evaluations[keyS])

	// Keys that failed should be evaluated once more, as the reason
	// they failed may no longer apply.
	evaluationsF := computer.evaluations[keyF]
	require.ErrorContains(t, run(keyG), "F is broken")
	require.Less(t, evaluationsF, computer.evaluations[keyF])
	errF = nil
	require.NoError(t, run(keyG))
	require.Equal(t, 1, computer.evaluations[keyS])
	require.Equal(t, 1, computer.evaluations[keyX])

	// If results can't be uploaded, they should not be used by
	// subsequent runs.
	h.storage.updateTagError = errors.New("storage is offline")
	require.ErrorContains(t, run(keyZ), "storage is offline")
	h.storage.updateTagError = nil
	require.False(t, model_evaluation.BeginRunForTesting(recursiveComputer, queuesFactory.NewQueues()))
}
