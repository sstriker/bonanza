package evaluation_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"sync/atomic"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// impureTestFunctions returns the functions of a graph containing an
// impure key I, whose value differs every time it is computed. Keys D1
// and D2 depend on I and on overridden key A, and the root key R
// depends on D1 and D2.
func impureTestFunctions(runs *atomic.Uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		impureTestKeyI: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			b, ok := get(impureTestKeyB)
			return b*1000 + runs.Add(1), ok
		},
		impureTestKeyD1: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			i, okI := get(impureTestKeyI)
			a, okA := get(impureTestKeyA)
			return i + a, okI && okA
		},
		impureTestKeyD2: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			i, okI := get(impureTestKeyI)
			a, okA := get(impureTestKeyA)
			return i + 2*a, okI && okA
		},
		impureTestKeyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			d1, ok1 := get(impureTestKeyD1)
			d2, ok2 := get(impureTestKeyD2)
			return d1*100000 + d2, ok1 && ok2
		},
	}
}

const (
	// Keys for which overrides are provided.
	impureTestKeyA, impureTestKeyB = 1, 2
	// Impure key.
	impureTestKeyI = 10
	// Keys depending on the impure key.
	impureTestKeyD1, impureTestKeyD2 = 20, 21
	// Root key.
	impureTestKeyR = 30
)

func newImpureTestHarness(storage *cacheTestStorage) *cacheTestHarness {
	h := newCacheTestHarnessWithStorage(storage)
	h.isImpure = func(key uint32) bool { return key == impureTestKeyI }
	return h
}

// impureTestRootValue returns the value of the root key, given the
// value of the impure key and of key A.
func impureTestRootValue(i, a uint32) uint32 {
	return (i+a)*100000 + i + 2*a
}

// objectReferences returns whether an object in storage has an
// outgoing reference to another object.
func objectReferences(storage *cacheTestStorage, parent, child object.LocalReference) bool {
	contents := storage.objects[parent]
	for i := range contents.GetDegree() {
		if contents.GetOutgoingReference(i) == child {
			return true
		}
	}
	return false
}

func TestRecursiveComputerImpure(t *testing.T) {
	ctx := context.Background()

	t.Run("ClaimBeforeUse", func(t *testing.T) {
		// Keys depending on an impure key may only obtain its
		// value after storage has answered which claim it keeps.
		storage := newCacheTestStorage()
		h := newImpureTestHarness(storage)
		var runs atomic.Uint32
		var claimed, readBeforeClaim atomic.Bool
		functions := impureTestFunctions(&runs)
		d1 := functions[impureTestKeyD1]
		functions[impureTestKeyD1] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			// Don't request I again if it is missing, as it
			// may have been evaluated in the meantime.
			if _, ok := get(impureTestKeyI); !ok {
				return 0, false
			} else if !claimed.Load() {
				readBeforeClaim.Store(true)
			}
			return d1(get)
		}
		storage.onClaimTag = func([sha256.Size]byte, object.LocalReference) {
			claimed.Store(true)
		}
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2}, impureTestKeyR)
		require.Equal(t, impureTestRootValue(2001, 1), value)
		require.Equal(t, 1, evaluations[impureTestKeyI])
		require.True(t, claimed.Load())
		require.False(t, readBeforeClaim.Load())
	})

	t.Run("LostClaim", func(t *testing.T) {
		// Two builders compute the impure key at the same time.
		// The claim of the first one reaches storage first. The
		// second builder computes the key once, and gives the
		// value of the first one's claim to all keys depending
		// on it, without evaluating anything again.
		storage := newCacheTestStorage()
		var runs1, runs2 atomic.Uint32
		runs2.Store(500)
		overrides := map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2}
		var firstClaim atomic.Bool
		storage.onClaimTag = func([sha256.Size]byte, object.LocalReference) {
			if !firstClaim.Swap(true) {
				// Let the first builder complete its
				// build while the second one is about
				// to claim its value.
				value, _ := newImpureTestHarness(storage).build(ctx, t, impureTestFunctions(&runs1), overrides, impureTestKeyR)
				require.Equal(t, impureTestRootValue(2001, 1), value)
			}
		}
		// Let the second builder use other probe keys than
		// the first one, so that it evaluates them.
		h2 := newImpureTestHarness(storage)
		h2.builds = 100
		value, evaluations := h2.build(ctx, t, impureTestFunctions(&runs2), overrides, impureTestKeyR)
		require.Equal(t, impureTestRootValue(2001, 1), value)
		require.Equal(t, 1, evaluations[impureTestKeyI])
		require.Equal(t, uint32(501), runs2.Load())
		// The key depending on the impure key that requests it
		// first is evaluated once while its value is missing,
		// and once with the value of the claim that storage
		// keeps. The other one may also be a cache hit on what
		// the first builder uploaded.
		require.LessOrEqual(t, evaluations[impureTestKeyD1], 2)
		require.LessOrEqual(t, evaluations[impureTestKeyD2], 2)
		require.Equal(t, 2, max(evaluations[impureTestKeyD1], evaluations[impureTestKeyD2]))

		// Subsequent builds by either builder use the value of
		// the claim that storage kept.
		storage.onClaimTag = nil
		value, evaluations = h2.build(ctx, t, impureTestFunctions(&runs2), overrides, impureTestKeyR)
		require.Equal(t, impureTestRootValue(2001, 1), value)
		require.Zero(t, evaluations[impureTestKeyI])
		require.Zero(t, evaluations[impureTestKeyD1])
		require.Zero(t, evaluations[impureTestKeyD2])
	})

	t.Run("ValueHit", func(t *testing.T) {
		// If a key depending on the impure key needs to be
		// computed again, the value of the impure key is looked
		// up. It is the value of the claim that storage keeps,
		// and the key is not computed again.
		storage := newCacheTestStorage()
		h := newImpureTestHarness(storage)
		var runs atomic.Uint32
		value, _ := h.build(ctx, t, impureTestFunctions(&runs), map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2}, impureTestKeyR)
		require.Equal(t, impureTestRootValue(2001, 1), value)

		value, evaluations := h.build(ctx, t, impureTestFunctions(&runs), map[uint32]uint32{impureTestKeyA: 5, impureTestKeyB: 2}, impureTestKeyR)
		require.Equal(t, impureTestRootValue(2001, 5), value)
		require.Zero(t, evaluations[impureTestKeyI])
		require.Equal(t, 1, evaluations[impureTestKeyD1])
		require.Equal(t, uint32(1), runs.Load())
	})

	t.Run("CompleteLists", func(t *testing.T) {
		// Graphlets list the claims of all impure keys nested
		// in them at any depth, and of impure keys whose
		// identifying key is nested in them. Graphlets that
		// are hit yield the same set.
		//
		// Y nests impure key I1 and key P2, which identifies
		// impure key I2. I2 is hoisted out of P2, as it is its
		// only dependency. Z nests Y and W, which have the same
		// height.
		const keyI1, keyI2, keyP2, keyJ1, keyJ2, keyW, keyY, keyZ = 10, 11, 12, 20, 21, 22, 30, 40
		get := func(key uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(key) }
		}
		sum := func(a, b uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return func(get func(uint32) (uint32, bool)) (uint32, bool) {
				va, okA := get(a)
				vb, okB := get(b)
				return va + vb, okA && okB
			}
		}
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyI1: get(impureTestKeyA),
			keyI2: get(impureTestKeyB),
			keyP2: get(keyI2),
			keyJ1: get(impureTestKeyA),
			keyJ2: get(impureTestKeyB),
			keyW:  sum(keyJ1, keyJ2),
			keyY:  sum(keyI1, keyP2),
			keyZ:  sum(keyY, keyW),
		}
		h := newCacheTestHarness(t)
		h.isImpure = func(key uint32) bool { return key == keyI1 || key == keyI2 }
		h.identifiesImpure = func(key uint32) bool { return key == keyP2 }
		var impureKeys [][]object.LocalReference
		h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ks, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(keyZ))
			require.NoError(t, err)
			impureKeys = append(impureKeys, recursiveComputer.GetImpureKeysForTesting(ks))
		}
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2}, keyZ)
		require.Equal(t, uint32(6), value)
		// The second build obtains a hit on the graphlet of Z.
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2}, keyZ)
		require.Equal(t, uint32(6), value)
		require.Empty(t, evaluations)
		expected := []object.LocalReference{cacheTestKeyReference(keyI1), cacheTestKeyReference(keyI2)}
		slices.SortFunc(expected, func(a, b object.LocalReference) int {
			return bytes.Compare(a.GetRawReference(), b.GetRawReference())
		})
		require.Equal(t, [][]object.LocalReference{expected, expected}, impureKeys)
	})

	t.Run("SharedLists", func(t *testing.T) {
		// X and Y nest impure keys I and J. R depends on X, Y
		// and overridden key C, which differs between builds.
		// The graphlets of X, Y and R list the claims of I and J
		// through one object, which a build that obtains hits on
		// X and Y reads once. R's graphlet that this build writes
		// refers to that object, without writing it again.
		const keyC, keyI, keyJ, keyX, keyY, keyR = 3, 10, 11, 20, 21, 30
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyI: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(impureTestKeyB) },
			keyJ: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(impureTestKeyA) },
			keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, okI := get(keyI)
				j, okJ := get(keyJ)
				return i + j, okI && okJ
			},
			keyY: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, okI := get(keyI)
				j, okJ := get(keyJ)
				return i + 2*j, okI && okJ
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, okX := get(keyX)
				y, okY := get(keyY)
				c, okC := get(keyC)
				return x*100 + y*10 + c, okX && okY && okC
			},
		}
		overrides := func(c uint32) map[uint32]uint32 {
			return map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2, keyC: c}
		}
		storage := newCacheTestStorage()
		h := newCacheTestHarnessWithStorage(storage)
		h.queues = model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](1).NewQueues()
		h.isImpure = func(key uint32) bool { return key == keyI || key == keyJ }
		var claims []object.LocalReference
		storage.onClaimTag = func(keyHash [sha256.Size]byte, reference object.LocalReference) {
			claims = append(claims, reference)
		}

		value, _ := h.build(ctx, t, functions, overrides(1), keyR)
		require.Equal(t, uint32(300+40+1), value)
		require.Len(t, claims, 2)
		// R's graphlet misses, so that the graphlets of X and Y
		// are written.
		value, evaluations := h.build(ctx, t, functions, overrides(2), keyR)
		require.Equal(t, uint32(300+40+2), value)
		require.Zero(t, evaluations[keyI])
		require.Zero(t, evaluations[keyJ])

		var lists []object.LocalReference
		for reference := range storage.objects {
			if objectReferences(storage, reference, claims[0]) && objectReferences(storage, reference, claims[1]) {
				lists = append(lists, reference)
			}
		}
		require.Len(t, lists, 1)
		listedBy := 0
		for reference := range storage.objects {
			if objectReferences(storage, reference, lists[0]) {
				listedBy++
			}
		}
		require.GreaterOrEqual(t, listedBy, 3)

		clear(storage.readObjectsCounts)
		clear(storage.capturedObjectsCounts)
		value, evaluations = h.build(ctx, t, functions, overrides(3), keyR)
		require.Equal(t, uint32(300+40+3), value)
		require.Equal(t, 1, evaluations[keyR])
		for _, key := range []uint32{keyI, keyJ, keyX, keyY} {
			require.Zero(t, evaluations[key])
		}
		require.Equal(t, 1, storage.readObjectsCounts[lists[0]])
		rewritten := 0
		for reference := range storage.capturedObjectsCounts {
			if objectReferences(storage, reference, lists[0]) {
				rewritten++
			}
		}
		require.NotZero(t, rewritten)
		require.Zero(t, storage.capturedObjectsCounts[lists[0]])
	})

	t.Run("ListsKeptAcrossBuilds", func(t *testing.T) {
		// As SharedLists, with a builder that reads lists
		// through a parsed object pool. The builder keeps the
		// list object that it wrote, so that a later build
		// that hits X and Y doesn't read it from storage.
		// Another builder reads it once.
		const keyC, keyI, keyJ, keyX, keyY, keyR = 3, 10, 11, 20, 21, 30
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyI: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(impureTestKeyB) },
			keyJ: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(impureTestKeyA) },
			keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, okI := get(keyI)
				j, okJ := get(keyJ)
				return i + j, okI && okJ
			},
			keyY: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, okI := get(keyI)
				j, okJ := get(keyJ)
				return i + 2*j, okI && okJ
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, okX := get(keyX)
				y, okY := get(keyY)
				c, okC := get(keyC)
				return x*100 + y*10 + c, okX && okY && okC
			},
		}
		overrides := func(c uint32) map[uint32]uint32 {
			return map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2, keyC: c}
		}
		newHarness := func(storage *cacheTestStorage) *cacheTestHarness {
			h := newCacheTestHarnessWithStorage(storage)
			h.queues = model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](1).NewQueues()
			h.isImpure = func(key uint32) bool { return key == keyI || key == keyJ }
			return h
		}
		storage := newCacheTestStorage()
		h1 := newHarness(storage)
		h1.poolImpureEvaluations()
		var claims []object.LocalReference
		storage.onClaimTag = func(keyHash [sha256.Size]byte, reference object.LocalReference) {
			claims = append(claims, reference)
		}
		h1.build(ctx, t, functions, overrides(1), keyR)
		h1.build(ctx, t, functions, overrides(2), keyR)
		require.Len(t, claims, 2)
		var lists []object.LocalReference
		for reference := range storage.objects {
			if objectReferences(storage, reference, claims[0]) && objectReferences(storage, reference, claims[1]) {
				lists = append(lists, reference)
			}
		}
		require.Len(t, lists, 1)

		clear(storage.readObjectsCounts)
		value, evaluations := h1.build(ctx, t, functions, overrides(3), keyR)
		require.Equal(t, uint32(300+40+3), value)
		require.Equal(t, 1, evaluations[keyR])
		for _, key := range []uint32{keyI, keyJ, keyX, keyY} {
			require.Zero(t, evaluations[key])
		}
		require.Zero(t, storage.readObjectsCounts[lists[0]])

		h2 := newHarness(storage)
		h2.poolImpureEvaluations()
		value, evaluations = h2.build(ctx, t, functions, overrides(4), keyR)
		require.Equal(t, uint32(300+40+4), value)
		require.Equal(t, 1, evaluations[keyR])
		require.Equal(t, 1, storage.readObjectsCounts[lists[0]])
	})

	t.Run("ListReadBackFails", func(t *testing.T) {
		// X nests impure keys I and J. R depends on X and on
		// overridden key C, which differs between builds. The
		// builder reads the object of the list of the claims of
		// I and J back once it has written it, which fails. As
		// that only fills the builder's pool, X's graphlet is
		// still uploaded, and another builder obtains a hit on
		// it.
		const keyC, keyI, keyJ, keyX, keyR = 3, 10, 11, 20, 30
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyI: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(impureTestKeyB) },
			keyJ: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(impureTestKeyA) },
			keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, okI := get(keyI)
				j, okJ := get(keyJ)
				return i + j, okI && okJ
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, okX := get(keyX)
				c, okC := get(keyC)
				return x*10 + c, okX && okC
			},
		}
		overrides := func(c uint32) map[uint32]uint32 {
			return map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2, keyC: c}
		}
		newHarness := func(storage *cacheTestStorage) *cacheTestHarness {
			h := newCacheTestHarnessWithStorage(storage)
			h.isImpure = func(key uint32) bool { return key == keyI || key == keyJ }
			return h
		}
		storage := newCacheTestStorage()
		h1 := newHarness(storage)
		h1.failImpureEvaluationsReads()
		value, _ := h1.build(ctx, t, functions, overrides(1), keyR)
		require.Equal(t, uint32(31), value)

		h2 := newHarness(storage)
		value, evaluations := h2.build(ctx, t, functions, overrides(2), keyR)
		require.Equal(t, uint32(32), value)
		require.Equal(t, 1, evaluations[keyR])
		for _, key := range []uint32{keyI, keyJ, keyX} {
			require.Zero(t, evaluations[key])
		}
	})

	t.Run("SameLookupsAsPureKeys", func(t *testing.T) {
		// A build that is repeated against its own cache makes
		// the same lookups as it does when the key is pure.
		for _, hoisted := range [][]uint32{nil, {impureTestKeyI}} {
			resolvedTagsCounts := map[bool][]int{}
			for _, impure := range []bool{false, true} {
				h := newCacheTestHarness(t)
				h.hoistedKeys = hoisted
				if impure {
					h.isImpure = func(key uint32) bool { return key == impureTestKeyI }
				}
				var runs atomic.Uint32
				for range 2 {
					resolvedTagsCount := h.storage.resolvedTagsCount
					h.build(ctx, t, impureTestFunctions(&runs), map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2}, impureTestKeyR)
					resolvedTagsCounts[impure] = append(resolvedTagsCounts[impure], h.storage.resolvedTagsCount-resolvedTagsCount)
				}
			}
			require.Equal(t, resolvedTagsCounts[false][1], resolvedTagsCounts[true][1], "Hoisted keys %v", hoisted)
		}
	})
}
