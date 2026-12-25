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
		/* cacheDeterministicEncoder = */ nil,
		/* cacheKeyedEncoder = */ nil,
		/* clock = */ nil,
		/* cacheLookupResultIndirectionMaximumAge = */ 0,
		/* minimumCachedGraphletHeight = */ 0,
		/* maximumAwaitingUploadKeys = */ 0,
		maximumResidentKeys,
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
