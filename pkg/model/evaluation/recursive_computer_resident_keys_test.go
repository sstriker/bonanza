package evaluation_test

import (
	"context"
	"runtime"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestRecursiveComputerResidentKeysBound(t *testing.T) {
	ctx := context.Background()

	t.Run("CacheTests", func(t *testing.T) {
		// Builds with a bound on resident keys build graphlets
		// as soon as keys are evaluated. If the bound is not
		// reached, builds should yield the same results, which
		// the tests of the cache verify.
		residentKeys := cacheTestResidentKeys{maximumResidentKeys: 1 << 32}
		t.Run("Cache", func(t *testing.T) { testRecursiveComputerCache(t, residentKeys) })
		t.Run("CacheLookupQueue", func(t *testing.T) { testRecursiveComputerCacheLookupQueue(t, residentKeys) })
		t.Run("CacheHoistedKeys", func(t *testing.T) { testRecursiveComputerCacheHoistedKeys(t, residentKeys) })
		t.Run("CacheEntries", func(t *testing.T) { testRecursiveComputerCacheEntries(t, residentKeys) })
		t.Run("AwaitingUploadBound", func(t *testing.T) { testRecursiveComputerAwaitingUploadBound(t, residentKeys) })
		t.Run("Impure", func(t *testing.T) { testRecursiveComputerImpure(t, residentKeys) })
		t.Run("Outcomes", func(t *testing.T) { testRecursiveComputerOutcomes(t, residentKeys) })
	})

	t.Run("DirectDependencies", func(t *testing.T) {
		// Key D depends on X and Y, which depend on I. The value
		// of Y is written into the cache, while X is a lookup
		// that writes nothing. None of the keys should refer to
		// their direct dependencies once they have been
		// uploaded. Without a bound on resident keys, X keeps
		// them, as its graphlet is only built once a key
		// nesting it needs it. With a bound, its graphlet is
		// built when it is evaluated.
		const keyI, keyX, keyY, keyD = 1, 1000, 1001, 1002
		getI := func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(keyI)
		}
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyX: getI,
			keyY: getI,
			keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, okX := get(keyX)
				y, okY := get(keyY)
				return x + y, okX && okY
			},
		}
		for _, maximumResidentKeys := range []uint64{0, 1 << 32} {
			h := newCacheTestHarness(t)
			h.isLookup = func(key uint32) bool { return key == keyX }
			h.maximumResidentKeys = maximumResidentKeys
			value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10}, keyD)
			require.Equal(t, uint32(20), value)
			for _, key := range []uint32{keyX, keyY, keyD} {
				ks, err := h.recursiveComputer.GetOrCreateKeyState(cacheTestKey(key))
				require.NoError(t, err)
				require.Equal(t, maximumResidentKeys == 0 && key == keyX, h.recursiveComputer.HoldsDirectDependenciesForTesting(ks), "Key %d, bound %d", key, maximumResidentKeys)
			}
		}
	})

	t.Run("DependencyEvaluatedDuringAttempt", func(t *testing.T) {
		// Key K depends on A. While the first attempt to
		// compute K is in progress, A gets evaluated. A should
		// remain referenced by K until K is evaluated.
		const keyI, keyA, keyK = 1, 1000, 1001
		h := newCacheTestHarness(t)
		getKeyState := func(key uint32) *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata] {
			ks, err := h.recursiveComputer.GetOrCreateKeyState(cacheTestKey(key))
			require.NoError(t, err)
			return ks
		}
		attempts := 0
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(keyI)
			},
			keyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				attempts++
				if attempts == 2 {
					require.Equal(t, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{getKeyState(keyA)}, h.recursiveComputer.GetDependenciesOfComputingKeyForTesting(getKeyState(keyK)))
				}
				a, ok := get(keyA)
				if !ok {
					require.NoError(t, h.recursiveComputer.WaitForEvaluation(ctx, getKeyState(keyA)))
				}
				return a, ok
			},
		}
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10}, keyK)
		require.Equal(t, uint32(10), value)
		require.Equal(t, 2, attempts)
	})

	t.Run("NoKeyStatesReachableAfterBuild", func(t *testing.T) {
		// Once a build is done and its RecursiveComputer is no
		// longer referenced, none of its key states should be
		// reachable.
		const keyI, keyX, keyD = 1, 1000, 1001
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(keyI)
			},
			keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(keyX)
			},
		}
		h := newCacheTestHarness(t)
		h.maximumResidentKeys = 1 << 32
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10}, keyD)
		require.Equal(t, uint32(10), value)
		keyStates := h.recursiveComputer.GetWeakKeyStatesForTesting()
		require.Len(t, keyStates, 4)
		h.recursiveComputer = nil
		runtime.GC()
		for _, ks := range keyStates {
			require.Nil(t, ks.Value())
		}
	})
}
