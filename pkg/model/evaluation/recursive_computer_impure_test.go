package evaluation_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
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

// impureTestClaim is a call to ClaimTag() that is observed by tests.
type impureTestClaim struct {
	keyHash   [sha256.Size]byte
	reference object.LocalReference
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

	// Keys of a graph in which key X nests impure key I, and key Y
	// nests impure key I as well. Key Z depends on X, and requests I
	// once X has been evaluated. Key R depends on X and Y, requesting
	// Y once X has been evaluated, so that graphlets of X are hit
	// before the ones of Y.
	const keyI, keyJ, keyX, keyY, keyZ, keyR = 10, 11, 20, 21, 22, 30
	listTestFunctions := func(runs *atomic.Uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		sum := func(a, b uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return func(get func(uint32) (uint32, bool)) (uint32, bool) {
				va, okA := get(a)
				vb, okB := get(b)
				return va + vb, okA && okB
			}
		}
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyI: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				b, ok := get(impureTestKeyB)
				return b*1000 + runs.Add(1), ok
			},
			keyJ: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(impureTestKeyA) },
			keyX: sum(keyI, keyJ),
			keyY: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, okI := get(keyI)
				j, okJ := get(keyJ)
				return i + 2*j, okI && okJ
			},
			keyZ: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, ok := get(keyX)
				if !ok {
					return 0, false
				}
				i, ok := get(keyI)
				return x + i, ok
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, ok := get(keyX)
				if !ok {
					return 0, false
				}
				y, ok := get(keyY)
				return x + y, ok
			},
		}
	}
	listTestOverrides := map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2}
	// newListTestHarness returns a harness, and a function that
	// returns the key hash of the tag holding the claims of I and
	// the first claim that was written.
	newListTestHarness := func(storage *cacheTestStorage) (*cacheTestHarness, func() impureTestClaim) {
		h := newCacheTestHarnessWithStorage(storage)
		h.isImpure = func(key uint32) bool { return key == keyI }
		var lock sync.Mutex
		var claims []impureTestClaim
		storage.onClaimTag = func(keyHash [sha256.Size]byte, reference object.LocalReference) {
			lock.Lock()
			claims = append(claims, impureTestClaim{keyHash: keyHash, reference: reference})
			lock.Unlock()
		}
		return h, func() impureTestClaim {
			lock.Lock()
			defer lock.Unlock()
			return claims[0]
		}
	}

	t.Run("ListedClaimWrittenBack", func(t *testing.T) {
		// X's graphlet lists the claim of I. If storage dropped
		// that claim, a build that obtains a hit on X's graphlet
		// and then needs I does not compute I. It writes the
		// listed claim back, and uses its value.
		storage := newCacheTestStorage()
		h, getFirstClaim := newListTestHarness(storage)
		var runs atomic.Uint32
		value, _ := h.build(ctx, t, listTestFunctions(&runs), listTestOverrides, keyX)
		require.Equal(t, uint32(2002), value)
		firstClaim := getFirstClaim()
		delete(storage.tags, firstClaim.keyHash)

		value, evaluations := h.build(ctx, t, listTestFunctions(&runs), listTestOverrides, keyZ)
		require.Equal(t, uint32(2002+2001), value)
		require.Zero(t, evaluations[keyI])
		require.Zero(t, evaluations[keyX])
		require.Equal(t, firstClaim.reference, storage.tags[firstClaim.keyHash])
	})

	// writeTwoClaims writes X's graphlet listing claim c1 of I, and
	// Y's graphlet listing claim c2 of I, by letting storage drop c1
	// before Y is built.
	writeTwoClaims := func(t *testing.T, h *cacheTestHarness, getFirstClaim func() impureTestClaim, runs *atomic.Uint32) impureTestClaim {
		value, _ := h.build(ctx, t, listTestFunctions(runs), listTestOverrides, keyX)
		require.Equal(t, uint32(2002), value)
		firstClaim := getFirstClaim()
		delete(h.storage.tags, firstClaim.keyHash)
		runs.Store(500)
		value, evaluations := h.build(ctx, t, listTestFunctions(runs), listTestOverrides, keyY)
		require.Equal(t, uint32(2501+2), value)
		require.Equal(t, 1, evaluations[keyI])
		return firstClaim
	}

	t.Run("ListsWithOtherIdentities", func(t *testing.T) {
		// X's and Y's graphlets list claims of I with different
		// identities. Storage keeps the claim that X's graphlet
		// lists. A build that obtains hits on both uses X's
		// graphlet, but not Y's. Y is evaluated again with the
		// value of I that storage keeps, without computing I.
		storage := newCacheTestStorage()
		h, getFirstClaim := newListTestHarness(storage)
		var runs atomic.Uint32
		firstClaim := writeTwoClaims(t, h, getFirstClaim, &runs)
		storage.tags[firstClaim.keyHash] = firstClaim.reference

		value, evaluations := h.build(ctx, t, listTestFunctions(&runs), listTestOverrides, keyR)
		require.Equal(t, uint32(2002+2003), value)
		require.Zero(t, evaluations[keyI])
		require.Zero(t, evaluations[keyX])
		require.NotZero(t, evaluations[keyY])

		// The graphlets that were rewritten list the claim that
		// storage keeps. The next build obtains a hit on all of
		// them.
		value, evaluations = h.build(ctx, t, listTestFunctions(&runs), listTestOverrides, keyR)
		require.Equal(t, uint32(2002+2003), value)
		require.Empty(t, evaluations)
	})

	t.Run("ListsWithSameIdentity", func(t *testing.T) {
		// If the claims listed by X's and Y's graphlets have the
		// same identity, both graphlets are used.
		storage := newCacheTestStorage()
		h, getFirstClaim := newListTestHarness(storage)
		h.identity = func(key, value uint32) uint32 { return value / 1000 }
		var runs atomic.Uint32
		writeTwoClaims(t, h, getFirstClaim, &runs)

		value, evaluations := h.build(ctx, t, listTestFunctions(&runs), listTestOverrides, keyR)
		require.Equal(t, uint32(2002+2503), value)
		require.Zero(t, evaluations[keyI])
		require.Zero(t, evaluations[keyX])
		require.Zero(t, evaluations[keyY])
	})

	t.Run("SharedLists", func(t *testing.T) {
		// X and Y nest impure keys I and J. R depends on X, Y
		// and overridden key C, which differs between builds.
		// The graphlets of X, Y and R list the claims of I and J
		// through one object, which a build that obtains hits on
		// X and Y reads once. R's graphlet that this build writes
		// refers to that object, without writing it again.
		const keyC = 3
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
		const keyC = 3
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
		const keyC = 3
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

	t.Run("OverriddenKey", func(t *testing.T) {
		// A graphlet that lists a claim of a key that is
		// overridden is not used.
		storage := newCacheTestStorage()
		h, _ := newListTestHarness(storage)
		var runs atomic.Uint32
		value, _ := h.build(ctx, t, listTestFunctions(&runs), listTestOverrides, keyX)
		require.Equal(t, uint32(2002), value)
		value, evaluations := h.build(ctx, t, listTestFunctions(&runs), map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2, keyI: 7}, keyX)
		require.Equal(t, uint32(8), value)
		require.Equal(t, 1, evaluations[keyX])
	})

	// Keys of a graph in which key X nests impure key I and key J,
	// and hoists key H. H depends on overridden key C, which differs
	// between builds, so that H is evaluated in every build, while
	// its value and X's graphlet stay the same. H waits for
	// waitForH, so that tests can order the evaluation of I against
	// the hit on X's graphlet.
	const keyC, keyH = 3, 12
	hoistingTestOverrides := func(build uint32) map[uint32]uint32 {
		return map[uint32]uint32{impureTestKeyA: 1, impureTestKeyB: 2, keyC: build}
	}
	hoistingTestFunctions := func(runs *atomic.Uint32, waitForH func()) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyI: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				b, ok := get(impureTestKeyB)
				return b*1000 + runs.Add(1), ok
			},
			keyJ: func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(impureTestKeyA) },
			keyH: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				_, ok := get(keyC)
				if ok && waitForH != nil {
					waitForH()
				}
				return 1, ok
			},
			keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, okI := get(keyI)
				j, okJ := get(keyJ)
				h, okH := get(keyH)
				return i + j + h, okI && okJ && okH
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, ok := get(keyX)
				if !ok {
					return 0, false
				}
				i, ok := get(keyI)
				return x*10000 + i, ok
			},
		}
	}
	newHoistingTestHarness := func(storage *cacheTestStorage) (*cacheTestHarness, func() impureTestClaim) {
		h, getFirstClaim := newListTestHarness(storage)
		h.hoistedKeys = []uint32{keyH}
		return h, getFirstClaim
	}
	waitForEvaluation := func(h *cacheTestHarness, key uint32) {
		ks := util.Must(h.recursiveComputer.GetOrCreateKeyState(cacheTestKey(key)))
		h.recursiveComputer.WaitForEvaluation(ctx, ks)
	}

	t.Run("FailedKeyRejectsList", func(t *testing.T) {
		// If I fails while it is not bound to a claim, X's
		// graphlet, which lists a claim of I, is not used. X is
		// evaluated, and fails as well.
		storage := newCacheTestStorage()
		h, getFirstClaim := newHoistingTestHarness(storage)
		var runs atomic.Uint32
		value, _ := h.build(ctx, t, hoistingTestFunctions(&runs, nil), hoistingTestOverrides(1), keyX)
		require.Equal(t, uint32(2003), value)
		firstClaim := getFirstClaim()
		delete(storage.tags, firstClaim.keyHash)

		h.requestedKeys = []uint32{keyI}
		h.fails = func(key uint32) bool { return key == keyI }
		_, evaluations, err := h.tryBuild(ctx, t, hoistingTestFunctions(&runs, func() { waitForEvaluation(h, keyI) }), hoistingTestOverrides(2), keyX)
		require.ErrorContains(t, err, "Evaluation of key 10 failed")
		require.Equal(t, 1, evaluations[keyI])
		require.Equal(t, 1, evaluations[keyX])
	})

	t.Run("FailedListedKeyAdopts", func(t *testing.T) {
		// I is computed, and a hit on X's graphlet binds it to
		// the claim that the graphlet lists. If computing I
		// fails afterwards, I takes the value of that claim, and
		// the build succeeds.
		storage := newCacheTestStorage()
		h, getFirstClaim := newHoistingTestHarness(storage)
		var runs atomic.Uint32
		value, _ := h.build(ctx, t, hoistingTestFunctions(&runs, nil), hoistingTestOverrides(1), keyX)
		require.Equal(t, uint32(2003), value)
		firstClaim := getFirstClaim()
		delete(storage.tags, firstClaim.keyHash)

		iComputed := make(chan struct{})
		var closeIComputed sync.Once
		functions := hoistingTestFunctions(&runs, func() { <-iComputed })
		functions[keyI] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			closeIComputed.Do(func() { close(iComputed) })
			waitForEvaluation(h, keyX)
			return 0, true
		}
		h.requestedKeys = []uint32{keyI}
		h.fails = func(key uint32) bool { return key == keyI }
		value, evaluations := h.build(ctx, t, functions, hoistingTestOverrides(2), keyR)
		require.Equal(t, uint32(2003*10000+2001), value)
		require.Equal(t, 1, evaluations[keyI])
		require.Zero(t, evaluations[keyX])
		require.Equal(t, firstClaim.reference, storage.tags[firstClaim.keyHash])
	})

	t.Run("IdentifyingKeyOtherIdentity", func(t *testing.T) {
		// P is the identifying key of I. If the identity in the
		// claim of I is not P's value, the claim is corrupt.
		const keyP = 40
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyI: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				b, ok := get(impureTestKeyB)
				return b * 1000, ok
			},
			keyP: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, ok := get(keyI)
				return i / 1000, ok
			},
		}
		correctIdentity := func(key, value uint32) uint32 { return value / 1000 }
		wrongIdentity := func(key, value uint32) uint32 { return value/1000 + 7 }

		// P fails when it is computed.
		h, _ := newListTestHarness(newCacheTestStorage())
		h.identity = wrongIdentity
		h.identifiesImpure = func(key uint32) bool { return key == keyP }
		_, _, err := h.tryBuild(ctx, t, functions, listTestOverrides, keyP)
		require.ErrorContains(t, err, "holds another identity than the value of its identifying key")

		// A build writes P's graphlet, listing a correct claim
		// of I. The claim is dropped, and the next build writes a
		// corrupt one. It does not compute P, as P's value is a
		// hit, but it rewrites P's graphlet, listing the corrupt
		// claim.
		storage := newCacheTestStorage()
		h, getFirstClaim := newListTestHarness(storage)
		h.identity = correctIdentity
		h.identifiesImpure = func(key uint32) bool { return key == keyP }
		value, _ := h.build(ctx, t, functions, listTestOverrides, keyP)
		require.Equal(t, uint32(2), value)
		delete(storage.tags, getFirstClaim().keyHash)
		h.identity = wrongIdentity
		value, evaluations := h.build(ctx, t, functions, listTestOverrides, keyP)
		require.Equal(t, uint32(2), value)
		require.Zero(t, evaluations[keyP])

		// A hit on that graphlet is not used, as P's value is not
		// the identity of the claim it lists. P is computed, and
		// fails.
		h.isLookup = func(key uint32) bool { return key == keyP }
		_, evaluations, err = h.tryBuild(ctx, t, functions, listTestOverrides, keyP)
		require.ErrorContains(t, err, "holds another identity than the value of its identifying key")
		require.NotZero(t, evaluations[keyP])
		require.Zero(t, evaluations[keyI])
	})

	t.Run("IdentifyingKeyOtherIdentityAcceptedList", func(t *testing.T) {
		// As above, but P's graphlet lists the claims of two
		// impure keys, I and J, through the same object as Q's
		// graphlet. A build that obtains a hit on Q's graphlet
		// first accepts the list. The hit on P's graphlet is
		// not used either, as P's value is not the identity of
		// the claim of I that the list names. The list is read
		// once.
		const keyP, keyQ, keyK1, keyK2, keyT1, keyT2 = 40, 41, 42, 43, 44, 45
		get := func(key uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(key) }
		}
		qThenP := func(get func(uint32) (uint32, bool)) (uint32, bool) {
			q, ok := get(keyQ)
			if !ok {
				return 0, false
			}
			p, ok := get(keyP)
			return q*10 + p, ok
		}
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyI: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				b, ok := get(impureTestKeyB)
				return b * 1000, ok
			},
			keyJ:  get(impureTestKeyA),
			keyK1: get(keyJ),
			keyK2: get(keyJ),
			// P and Q depend on I and on K1 and K2, which have
			// the same height, so that all are nested.
			keyP: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, okI := get(keyI)
				_, ok1 := get(keyK1)
				_, ok2 := get(keyK2)
				return i / 1000, okI && ok1 && ok2
			},
			keyQ: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, okI := get(keyI)
				k1, ok1 := get(keyK1)
				k2, ok2 := get(keyK2)
				return i + k1 + k2, okI && ok1 && ok2
			},
			keyT1: qThenP,
			keyT2: qThenP,
		}
		storage := newCacheTestStorage()
		h := newCacheTestHarnessWithStorage(storage)
		h.isImpure = func(key uint32) bool { return key == keyI || key == keyJ }
		h.identifiesImpure = func(key uint32) bool { return key == keyP }
		h.identity = func(key, value uint32) uint32 { return value / 1000 }
		var claims []impureTestClaim
		storage.onClaimTag = func(keyHash [sha256.Size]byte, reference object.LocalReference) {
			claims = append(claims, impureTestClaim{keyHash: keyHash, reference: reference})
		}
		value, _ := h.build(ctx, t, functions, listTestOverrides, keyI)
		require.Equal(t, uint32(2000), value)
		value, _ = h.build(ctx, t, functions, listTestOverrides, keyT1)
		require.Equal(t, uint32(20022), value)
		require.Len(t, claims, 2)
		claimI, claimJ := claims[0], claims[1]

		// The claim of I is dropped, and the next build writes a
		// corrupt one, which the rewritten graphlets of P and Q
		// list.
		delete(storage.tags, claimI.keyHash)
		h.identity = func(key, value uint32) uint32 { return value/1000 + 7 }
		value, evaluations := h.build(ctx, t, functions, listTestOverrides, keyP)
		require.Equal(t, uint32(2), value)
		require.Zero(t, evaluations[keyP])
		value, evaluations = h.build(ctx, t, functions, listTestOverrides, keyQ)
		require.Equal(t, uint32(2002), value)
		require.Zero(t, evaluations[keyQ])
		require.Zero(t, evaluations[keyI])
		corruptClaim := storage.tags[claimI.keyHash]
		require.NotEqual(t, claimI.reference, corruptClaim)
		var lists []object.LocalReference
		for reference := range storage.objects {
			if objectReferences(storage, reference, corruptClaim) && objectReferences(storage, reference, claimJ.reference) {
				lists = append(lists, reference)
			}
		}
		require.Len(t, lists, 1)

		clear(storage.readObjectsCounts)
		h.isLookup = func(key uint32) bool { return key == keyP }
		_, evaluations, err := h.tryBuild(ctx, t, functions, listTestOverrides, keyT2)
		require.ErrorContains(t, err, "holds another identity than the value of its identifying key")
		require.Zero(t, evaluations[keyQ])
		require.NotZero(t, evaluations[keyP])
		require.Equal(t, 1, storage.readObjectsCounts[lists[0]])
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
