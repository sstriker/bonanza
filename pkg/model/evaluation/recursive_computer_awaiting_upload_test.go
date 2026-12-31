package evaluation_test

import (
	"context"
	"maps"
	"sync"
	"testing"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestRecursiveComputerAwaitingUploadBound(t *testing.T) {
	testRecursiveComputerAwaitingUploadBound(t, cacheTestResidentKeys{})
}

func testRecursiveComputerAwaitingUploadBound(t *testing.T, residentKeys cacheTestResidentKeys) {
	ctx := context.Background()

	// Key D depends on many keys X, which each depend on I. As none
	// of them are lookups, each of their values is written into the
	// cache.
	const keyI, keyD, keyC, keyE, firstKeyX, keysXCount = 1, 1000, 1001, 1002, 2000, 50
	const evaluationConcurrency = 4
	const expectedValue = keysXCount*(firstKeyX+1) + keysXCount*(keysXCount-1)/2

	// newFunctions returns the functions of the keys. Keys X record
	// the largest number of keys awaiting upload that they observe.
	newFunctions := func(h *cacheTestHarness, maximumObserved *uint64) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		var lock sync.Mutex
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
		for keyX := uint32(firstKeyX); keyX < firstKeyX+keysXCount; keyX++ {
			functions[keyX] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				awaitingUpload := h.recursiveComputer.GetAwaitingUploadKeysCountForTesting()
				lock.Lock()
				*maximumObserved = max(*maximumObserved, awaitingUpload)
				lock.Unlock()
				i, ok := get(keyI)
				return i + keyX, ok
			}
		}
		functions[keyD] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum, allOK := uint32(0), true
			for keyX := uint32(firstKeyX); keyX < firstKeyX+keysXCount; keyX++ {
				x, ok := get(keyX)
				sum += x
				allOK = allOK && ok
			}
			return sum, allOK
		}
		return functions
	}

	// newHarness creates a harness whose storage is slow to write
	// tags, so that keys await upload while others are evaluated.
	newHarness := func(t *testing.T, maximumAwaitingUploadKeys uint64) *cacheTestHarness {
		h := residentKeys.newHarness(t)
		h.queues = model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](evaluationConcurrency).NewQueues()
		h.maximumAwaitingUploadKeys = maximumAwaitingUploadKeys
		h.storage.onUpdateTag = func() { time.Sleep(time.Millisecond) }
		return h
	}

	t.Run("Unbounded", func(t *testing.T) {
		// Without a bound, evaluation continues while keys
		// await upload.
		h := newHarness(t, 0)
		var maximumObserved uint64
		value, _, attempts, err := h.buildRestarting(ctx, t, newFunctions(h, &maximumObserved), map[uint32]uint32{keyI: 1}, keyD)
		require.NoError(t, err)
		require.Equal(t, uint32(expectedValue), value)
		require.Equal(t, 1, attempts)
		require.Greater(t, maximumObserved, uint64(2+evaluationConcurrency))
	})

	t.Run("Bounded", func(t *testing.T) {
		// With a bound, the number of keys awaiting upload may
		// only exceed it by the number of keys that are being
		// evaluated.
		h := newHarness(t, 2)
		var maximumObserved uint64
		value, _, attempts, err := h.buildRestarting(ctx, t, newFunctions(h, &maximumObserved), map[uint32]uint32{keyI: 1}, keyD)
		require.NoError(t, err)
		require.Equal(t, uint32(expectedValue), value)
		require.Equal(t, 1, attempts)
		require.LessOrEqual(t, maximumObserved, uint64(2+evaluationConcurrency))

		// All results have been written.
		value, evaluations, _, err := h.buildRestarting(ctx, t, newFunctions(h, &maximumObserved), map[uint32]uint32{keyI: 1}, keyD)
		require.NoError(t, err)
		require.Equal(t, uint32(expectedValue), value)
		require.Empty(t, evaluations)
	})

	t.Run("Cycle", func(t *testing.T) {
		// Cycles should still be detected if evaluation is
		// paused while keys await upload. D also depends on C,
		// which forms a cycle with E.
		h := newHarness(t, 1)
		var maximumObserved uint64
		functions := maps.Clone(newFunctions(h, &maximumObserved))
		getAllX := functions[keyD]
		functions[keyC] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(keyE)
		}
		functions[keyE] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(keyC)
		}
		functions[keyD] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			x, okX := getAllX(get)
			c, okC := get(keyC)
			return x + c, okX && okC
		}
		_, _, _, err := h.buildRestarting(ctx, t, functions, map[uint32]uint32{keyI: 1}, keyD)
		require.ErrorContains(t, err, "cyclic dependency detected")
		require.LessOrEqual(t, maximumObserved, uint64(1+evaluationConcurrency))
	})
}
