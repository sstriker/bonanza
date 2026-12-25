package evaluation

import (
	"fmt"
	"runtime"
	"testing"
	"unsafe"

	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

type testKeyState = KeyState[object.LocalReference, model_core.ReferenceMetadata]

func TestKeyStateSize(t *testing.T) {
	// Fields that are only needed in builds with a bound on resident
	// keys are kept outside of KeyState, so that builds without a
	// bound don't use more memory.
	if unsafe.Sizeof(uintptr(0)) == 8 {
		require.Equal(t, uintptr(240), unsafe.Sizeof(testKeyState{}))
	}
}

// newResidentKeysTestRecursiveComputer creates a RecursiveComputer that
// can only be used to index and order keys.
func newResidentKeysTestRecursiveComputer(maximumResidentKeys uint64) *RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata] {
	return NewRecursiveComputer[object.LocalReference, model_core.ReferenceMetadata](
		/* base = */ nil,
		/* evaluationQueuePicker = */ nil,
		object.SHA256V1ReferenceFormat,
		chunking.Parameters{},
		/* objectManager = */ nil,
		/* tagStore = */ nil,
		/* valueGranularityTagKeyReference = */ object.LocalReference{},
		/* graphletGranularityTagKeyReference = */ object.LocalReference{},
		/* graphletReader = */ nil,
		/* lookupResultReader = */ nil,
		/* lookupResultInitialReader = */ nil,
		/* keysReader = */ nil,
		/* impureEvaluationsReader = */ nil,
		/* evaluationReader = */ nil,
		/* footprintHitReader = */ nil,
		/* hoistedDependenciesReader = */ nil,
		/* cacheDeterministicEncoder = */ nil,
		/* cacheKeyedEncoder = */ nil,
		/* clock = */ nil,
		/* cacheLookupResultIndirectionMaximumAge = */ 0,
		/* minimumCachedGraphletHeight = */ 0,
		/* maximumAwaitingUploadKeys = */ 0,
		maximumResidentKeys,
		FootprintLimits{},
		NewHoistedKeys(nil),
		/* verifyListedClaims = */ false,
	)
}

func residentKeysTestKeyReference(i int) object.LocalReference {
	return object.MustNewSHA256V1LocalReference(fmt.Sprintf("%064x", i), 100, 0, 0, 0)
}

func TestResidentKeys(t *testing.T) {
	t.Run("AddAndLookup", func(t *testing.T) {
		for _, maximumResidentKeys := range []uint64{0, 1 << 20} {
			rc := newResidentKeysTestRecursiveComputer(maximumResidentKeys)

			// Key states that are referenced elsewhere
			// should be found by their reference.
			var keyStates []*testKeyState
			for i := range 2000 {
				ks := &testKeyState{keyReference: residentKeysTestKeyReference(i)}
				rc.residentKeys.addOverriddenLocked(ks)
				keyStates = append(keyStates, ks)
			}
			for i, ks := range keyStates {
				found, ok := rc.residentKeys.lookupLocked(residentKeysTestKeyReference(i))
				require.True(t, ok)
				require.Same(t, ks, found)
			}
			_, ok := rc.residentKeys.lookupLocked(residentKeysTestKeyReference(2000))
			require.False(t, ok)
			require.Equal(t, 2000, rc.GetResidentKeyStatesCountForTesting())

			// In builds with a bound, the index should not
			// keep key states alive, except for the ones
			// that are overridden. The number of entries
			// grows to at most twice the number of live
			// entries at the last sweep.
			if maximumResidentKeys == 0 {
				continue
			}
			rk := rc.residentKeys.(*boundedResidentKeys[object.LocalReference, model_core.ReferenceMetadata])
			clear(rk.overriddenKeys[500:])
			clear(keyStates[500:])
			keyStates = keyStates[:500]
			runtime.GC()
			require.Equal(t, 500, rc.GetResidentKeyStatesCountForTesting())
			_, ok = rc.residentKeys.lookupLocked(residentKeysTestKeyReference(1000))
			require.False(t, ok)
			for i := 2000; i < 4000; i++ {
				ks := &testKeyState{keyReference: residentKeysTestKeyReference(i)}
				rk.keys.store(ks.keyReference, ks)
				require.LessOrEqual(t, len(rk.keys.entries), 2*rk.keys.liveEntriesAtSweep+1)
			}
			runtime.KeepAlive(keyStates)
		}
	})
}

func TestNewestFirst(t *testing.T) {
	rc := newResidentKeysTestRecursiveComputer(10)
	rk := rc.residentKeys.(*boundedResidentKeys[object.LocalReference, model_core.ReferenceMetadata])
	queue := NewRecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]()
	newKey := func(i int, requester *testKeyState) *testKeyState {
		ks := &testKeyState{
			keyReference:     residentKeysTestKeyReference(i),
			valueState:       initialValueState[object.LocalReference, model_core.ReferenceMetadata]{},
			evaluationQueue:  queue,
			cacheLookupQueue: queue,
		}
		rk.addUnevaluatedLocked(ks, requester)
		return ks
	}
	pop := func() *testKeyState {
		ks := rk.popQueuedLocked(queue)
		rc.evaluatableKeysCount--
		rc.evaluatingKeys.pushLast(ks)
		return ks
	}
	block := func(ks *testKeyState, dependencies ...*testKeyState) {
		rc.evaluatingKeys.remove(ks)
		ks.valueState = &computingValueState[object.LocalReference, model_core.ReferenceMetadata]{
			dependencies: dependencies,
		}
		rc.blockedKeys.pushLast(ks)
		rk.blockLocked(ks, dependencies)
	}

	// Below half of the bound, keys are evaluated in the order in
	// which they are queued, and they have no order.
	a, b, c := newKey(1, nil), newKey(2, nil), newKey(3, nil)
	require.False(t, rk.newestFirst)
	require.Empty(t, rk.order)
	require.Same(t, a, pop())

	// Once half of the bound has been created, keys are evaluated
	// newest requests first. Keys that are queued move into the
	// heap of the queue, keeping the order in which they were
	// queued, and the newest key comes first.
	d := newKey(4, nil)
	require.False(t, rk.newestFirst)
	e := newKey(5, a)
	require.True(t, rk.newestFirst)
	require.Len(t, rk.order, 5)
	require.True(t, queue.queuedKeys.empty())
	require.Same(t, e, pop())

	// A key that becomes blocked gets the highest priority, and so
	// do its unevaluated dependencies, including keys that it
	// created and ones that were queued earlier.
	f := newKey(6, e)
	block(e, f, c)
	require.Same(t, f, pop())
	require.Same(t, c, pop())

	// A raise reaches the unevaluated dependencies of a key that is
	// blocked, also if they were queued before it.
	block(f, d)
	g := newKey(7, nil)
	rk.raiseLocked(f, rk.highestPriority+10)
	require.Equal(t, rk.highestPriority+10, rk.order[d].priority)
	require.Same(t, d, pop())
	require.Same(t, g, pop())
	require.Same(t, b, pop())
	require.True(t, queue.empty())
}
