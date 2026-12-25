package evaluation_test

import (
	"context"
	"crypto/sha256"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestRecursiveComputerResidentKeysBound(t *testing.T) {
	ctx := context.Background()

	for name, residentKeys := range map[string]cacheTestResidentKeys{
		"CacheTests": {
			maximumResidentKeys: 1 << 32,
		},
		"CacheTestsNewestFirst": {
			maximumResidentKeys:         1 << 32,
			evaluateNewestRequestsFirst: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Builds with a bound on resident keys build
			// graphlets as soon as keys are evaluated, and
			// evaluate keys newest requests first once half
			// of the bound has been created. If the bound is
			// not reached, builds should yield the same
			// results, which the tests of the cache verify.
			t.Run("Cache", func(t *testing.T) { testRecursiveComputerCache(t, residentKeys) })
			t.Run("CacheLookupQueue", func(t *testing.T) { testRecursiveComputerCacheLookupQueue(t, residentKeys) })
			t.Run("CacheHoistedKeys", func(t *testing.T) { testRecursiveComputerCacheHoistedKeys(t, residentKeys) })
			t.Run("CacheEntries", func(t *testing.T) { testRecursiveComputerCacheEntries(t, residentKeys) })
			t.Run("AwaitingUploadBound", func(t *testing.T) { testRecursiveComputerAwaitingUploadBound(t, residentKeys) })
			t.Run("Impure", func(t *testing.T) { testRecursiveComputerImpure(t, residentKeys) })
			t.Run("Outcomes", func(t *testing.T) { testRecursiveComputerOutcomes(t, residentKeys) })
		})
	}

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

	t.Run("Forgetting", func(t *testing.T) {
		// Key R depends on keys A, each of which depends on two
		// keys B that are shared with adjacent keys A. B depends
		// on overridden key I. As A and B are lookups, they write
		// nothing, and the graphlets of B are nested into the
		// graphlets of A. B is therefore forgotten once it is no
		// longer referenced, and computed once more if another
		// key A requests it later on.
		const keyI, keyR, firstKeyA, firstKeyB, keysACount = 1, 1000, 2000, 3000, 40
		newFunctions := func(h *cacheTestHarness) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
			functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
				keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					// Request keys A one at a time, so
					// that each is evaluated before the
					// next one is requested.
					sum := uint32(0)
					for keyA := uint32(firstKeyA); keyA < firstKeyA+keysACount; keyA++ {
						a, ok := get(keyA)
						if !ok {
							return 0, false
						}
						sum += a
					}
					return sum, true
				},
			}
			for i := uint32(0); i < keysACount; i++ {
				functions[firstKeyA+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					runtime.GC()
					require.NoError(t, h.recursiveComputer.CheckKeyStatesForTesting())
					b1, ok1 := get(firstKeyB + i)
					b2, ok2 := get(firstKeyB + i + 1)
					return b1 + b2, ok1 && ok2
				}
			}
			for i := uint32(0); i <= keysACount; i++ {
				functions[firstKeyB+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					v, ok := get(keyI)
					return v + i, ok
				}
			}
			return functions
		}
		isLookup := func(key uint32) bool { return key >= firstKeyA }
		const expectedValue = 2*keysACount*10 + keysACount*keysACount

		hUnbounded := newCacheTestHarness(t)
		hUnbounded.isLookup = isLookup
		value, unboundedEvaluations := hUnbounded.build(ctx, t, newFunctions(hUnbounded), map[uint32]uint32{keyI: 10}, keyR)
		require.Equal(t, uint32(expectedValue), value)

		// With a bound, keys are forgotten and evaluated once
		// more. As only lookups are forgotten, the results that
		// are written into the cache should be identical.
		h := newCacheTestHarness(t)
		h.isLookup = isLookup
		h.maximumResidentKeys = 4
		value, evaluations := h.build(ctx, t, newFunctions(h), map[uint32]uint32{keyI: 10}, keyR)
		require.Equal(t, uint32(expectedValue), value)
		reevaluatedKeys := 0
		for key, count := range evaluations {
			if count > unboundedEvaluations[key] {
				require.True(t, isLookup(key), "Key %d", key)
				reevaluatedKeys++
			}
		}
		require.NotZero(t, reevaluatedKeys)
		require.Equal(t, hUnbounded.storage.tags, h.storage.tags)

		// Once the build is done, only keys that are still
		// referenced remain in memory.
		runtime.GC()
		require.NoError(t, h.recursiveComputer.CheckKeyStatesForTesting())
		require.Less(t, h.recursiveComputer.GetResidentKeyStatesCountForTesting(), keysACount)

		// A subsequent build should obtain the same results
		// from the cache.
		value, evaluations = h.build(ctx, t, newFunctions(h), map[uint32]uint32{keyI: 10}, keyR)
		require.Equal(t, uint32(expectedValue), value)
		require.Empty(t, evaluations)
	})

	t.Run("ForgottenKeyGraphletRequired", func(t *testing.T) {
		// Key R requests keys A one at a time. They are lookups
		// that only depend on overridden key I, meaning that
		// they write nothing. As R holds them, keys A remain in
		// memory once they are forgotten.
		const keyI, keyR, firstKeyA, keysACount = 1, 1000, 2000, 8
		keyStatesA := map[uint32]*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{}
		newFunctions := func(h *cacheTestHarness) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
			functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
				keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					sum := uint32(0)
					for keyA := uint32(firstKeyA); keyA < firstKeyA+keysACount; keyA++ {
						a, ok := get(keyA)
						if !ok {
							return 0, false
						}
						sum += a
					}
					return sum, true
				},
			}
			for i := uint32(0); i < keysACount; i++ {
				functions[firstKeyA+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					ks, err := h.recursiveComputer.GetOrCreateKeyState(cacheTestKey(firstKeyA + i))
					require.NoError(t, err)
					keyStatesA[firstKeyA+i] = ks
					v, ok := get(keyI)
					return v + i, ok
				}
			}
			return functions
		}
		isLookup := func(key uint32) bool { return key >= firstKeyA }

		h := newCacheTestHarness(t)
		h.isLookup = isLookup
		h.maximumResidentKeys = 4
		h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			// Once the graphlet of a key that is forgotten is
			// required, it should be uploaded.
			ksA0 := keyStatesA[firstKeyA]
			require.True(t, recursiveComputer.IsForgottenForTesting(ksA0))
			recursiveComputer.GracefullyStopUploading([]*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksA0})

			// A key that is forgotten and requested again
			// should be put back on the list of completed
			// keys.
			ksA1 := keyStatesA[firstKeyA+1]
			require.True(t, recursiveComputer.IsForgottenForTesting(ksA1))
			ks, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(firstKeyA + 1))
			require.NoError(t, err)
			require.Same(t, ksA1, ks)
			require.True(t, recursiveComputer.IsCompletedForTesting(ksA1))
			require.NoError(t, recursiveComputer.CheckKeyStatesForTesting())
		}
		value, _ := h.build(ctx, t, newFunctions(h), map[uint32]uint32{keyI: 10}, keyR)
		require.Equal(t, uint32(keysACount*10+keysACount*(keysACount-1)/2), value)
		h.inspect = nil
		clear(keyStatesA)

		// The graphlet of the first key A should have been
		// written, so that a subsequent build that requests it
		// gets a cache hit. Other keys A have no graphlets, and
		// are evaluated once more.
		value, evaluations := h.build(ctx, t, newFunctions(h), map[uint32]uint32{keyI: 10}, firstKeyA)
		require.Equal(t, uint32(10), value)
		require.Empty(t, evaluations)
		value, evaluations = h.build(ctx, t, newFunctions(h), map[uint32]uint32{keyI: 10}, firstKeyA+2)
		require.Equal(t, uint32(12), value)
		require.Equal(t, map[uint32]int{firstKeyA + 2: 1}, evaluations)
	})

	t.Run("ForgettingKeysThatWrite", func(t *testing.T) {
		// The same graph as in Forgetting, except that keys A
		// and B write their values. Keys may only be removed
		// from the list of completed keys once they have been
		// uploaded. Uploads happen while evaluation is in
		// progress. Before a key A requests its dependencies,
		// all uploads are awaited, so that keys B that it shares
		// with the previous key A have been forgotten.
		const keyI, keyR, firstKeyA, firstKeyB, keysACount = 1, 1000, 2000, 3000, 20
		var checkErrors atomic.Pointer[error]
		newFunctions := func(h *cacheTestHarness) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
			functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
				keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					sum := uint32(0)
					for keyA := uint32(firstKeyA); keyA < firstKeyA+keysACount; keyA++ {
						a, ok := get(keyA)
						if !ok {
							return 0, false
						}
						sum += a
					}
					return sum, true
				},
			}
			for i := uint32(0); i < keysACount; i++ {
				functions[firstKeyA+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					if h.maximumResidentKeys > 0 {
						for deadline := time.Now().Add(10 * time.Second); h.recursiveComputer.GetAwaitingUploadKeysCountForTesting() > 0 && time.Now().Before(deadline); {
							time.Sleep(time.Millisecond)
						}
						runtime.GC()
						if err := h.recursiveComputer.CheckKeyStatesForTesting(); err != nil {
							checkErrors.Store(&err)
						}
					}
					b1, ok1 := get(firstKeyB + i)
					b2, ok2 := get(firstKeyB + i + 1)
					return b1 + b2, ok1 && ok2
				}
			}
			for i := uint32(0); i <= keysACount; i++ {
				functions[firstKeyB+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					v, ok := get(keyI)
					return v + i, ok
				}
			}
			return functions
		}
		const expectedValue = 2*keysACount*10 + keysACount*keysACount

		hUnbounded := newCacheTestHarness(t)
		value, unboundedEvaluations, _, err := hUnbounded.buildRestarting(ctx, t, newFunctions(hUnbounded), map[uint32]uint32{keyI: 10}, keyR)
		require.NoError(t, err)
		require.Equal(t, uint32(expectedValue), value)

		// Keys B that are forgotten are created once more, and
		// obtain their values from the cache, which takes more
		// tag resolves. No key is evaluated more often than
		// without a bound, and the same results are written.
		h := newCacheTestHarness(t)
		h.maximumResidentKeys = 4
		value, evaluations, _, err := h.buildRestarting(ctx, t, newFunctions(h), map[uint32]uint32{keyI: 10}, keyR)
		require.NoError(t, err)
		require.Nil(t, checkErrors.Load())
		require.Equal(t, uint32(expectedValue), value)
		require.Equal(t, unboundedEvaluations, evaluations)
		require.Equal(t, hUnbounded.storage.tags, h.storage.tags)
		require.Greater(t, h.storage.resolvedTagsCount, hUnbounded.storage.resolvedTagsCount)
	})

	t.Run("ReloadedImpureKey", func(t *testing.T) {
		// Key R requests key Q and keys A one at a time. The
		// first and the last key A depend on Q and on impure key
		// P, whose value differs every time it is computed. As P
		// and Q have graphlets of the same height, they are
		// nested into the graphlets of keys A, meaning that keys
		// A don't refer to P once they have been evaluated.
		// Before the second key A is evaluated, P is uploaded,
		// so that the keys A that follow cause it to be
		// forgotten. Once the last key A requests P, it should be
		// created once more, and take the claim to which it is
		// bound, without being computed or looked up once more.
		const keyX, keyP, keyQ, keyR, firstKeyA, keysACount = 1, 10, 11, 1000, 2000, 8
		type observation struct {
			waitedForUploads, uploadsDone bool
			checkedP, pForgotten          bool
		}
		newFunctions := func(h *cacheTestHarness, runs *atomic.Uint32, observed *observation) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
			functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
				keyP: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					x, ok := get(keyX)
					return x*1000 + runs.Add(1), ok
				},
				keyQ: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					x, ok := get(keyX)
					return x + 500, ok
				},
				keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					sum, ok := get(keyQ)
					if !ok {
						return 0, false
					}
					for keyA := uint32(firstKeyA); keyA < firstKeyA+keysACount; keyA++ {
						a, ok := get(keyA)
						if !ok {
							return 0, false
						}
						sum += a
					}
					return sum, true
				},
			}
			for i := uint32(0); i < keysACount; i++ {
				functions[firstKeyA+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					if i == 1 && h.maximumResidentKeys > 0 && !observed.waitedForUploads {
						// Wait for P to be uploaded.
						observed.waitedForUploads = true
						for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
							if h.recursiveComputer.GetAwaitingUploadKeysCountForTesting() == 0 {
								observed.uploadsDone = true
								break
							}
						}
					}
					if i != 0 && i != keysACount-1 {
						x, ok := get(keyX)
						return x + i, ok
					}
					if i == keysACount-1 && h.maximumResidentKeys > 0 && !observed.checkedP {
						// P should have been garbage
						// collected.
						observed.checkedP = true
						runtime.GC()
						observed.pForgotten = !h.recursiveComputer.HasKeyStateForTesting(cacheTestKeyReference(keyP))
					}
					p, okP := get(keyP)
					q, okQ := get(keyQ)
					return p + q + i, okP && okQ
				}
			}
			return functions
		}
		isLookup := func(key uint32) bool { return key >= firstKeyA }
		isImpure := func(key uint32) bool { return key == keyP }

		hUnbounded := newCacheTestHarness(t)
		hUnbounded.isLookup = isLookup
		hUnbounded.isImpure = isImpure
		var unboundedRuns atomic.Uint32
		var unboundedObserved observation
		unboundedValue, unboundedEvaluations, _, err := hUnbounded.buildRestarting(ctx, t, newFunctions(hUnbounded, &unboundedRuns, &unboundedObserved), map[uint32]uint32{keyX: 7}, keyR)
		require.NoError(t, err)
		require.Equal(t, uint32(507+2*(7001+507)+(keysACount-2)*7+keysACount*(keysACount-1)/2), unboundedValue)
		require.Equal(t, 1, unboundedEvaluations[keyP])

		h := newCacheTestHarness(t)
		h.isLookup = isLookup
		h.isImpure = isImpure
		h.maximumResidentKeys = 4
		var claims atomic.Uint32
		h.storage.onClaimTag = func([sha256.Size]byte, object.LocalReference) {
			claims.Add(1)
		}
		var runs atomic.Uint32
		var observed observation
		value, evaluations, _, err := h.buildRestarting(ctx, t, newFunctions(h, &runs, &observed), map[uint32]uint32{keyX: 7}, keyR)
		require.NoError(t, err)
		require.Equal(t, observation{
			waitedForUploads: true,
			uploadsDone:      true,
			checkedP:         true,
			pForgotten:       true,
		}, observed)
		require.Equal(t, unboundedValue, value)
		require.Equal(t, 1, evaluations[keyP])
		require.Equal(t, uint32(1), claims.Load())
		require.Equal(t, hUnbounded.storage.resolvedTagsCount, h.storage.resolvedTagsCount)
		require.Equal(t, hUnbounded.storage.tags, h.storage.tags)
	})
}
