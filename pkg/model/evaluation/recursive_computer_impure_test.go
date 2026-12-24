package evaluation_test

import (
	"context"
	"crypto/sha256"
	"sync/atomic"
	"testing"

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
