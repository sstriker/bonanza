package evaluation_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecursiveComputerImpureKeysHoisted(t *testing.T) {
	// Key K belongs to a function that is not pure. Key D depends on
	// it, and on Y and Z, whose graphlets have the same height as
	// the one of K. This ensures that K is not hoisted merely
	// because it is the tallest.
	ctx := context.Background()
	const keyI, keyJ, keyD, keyY, keyZ, keyK = 1, 2, 1001, 1002, 1003, cacheTestImpureKeyBase
	getJ := func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return get(keyJ)
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(keyI)
		},
		keyY: getJ,
		keyZ: getJ,
		keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			k, okK := get(keyK)
			_, okY := get(keyY)
			_, okZ := get(keyZ)
			return k, okK && okY && okZ
		},
	}
	getTopLevelKeys := func(t *testing.T, h *cacheTestHarness) []uint32 {
		var topLevelKeys []uint32
		h.inspect = cacheTestGetTopLevelKeys(ctx, t, keyD, []uint32{keyK, keyY, keyZ, keyD}, &topLevelKeys)
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyI: 42, keyJ: 1}, keyD)
		require.Equal(t, uint32(42), value)
		return topLevelKeys
	}

	t.Run("Set", func(t *testing.T) {
		// Whether the client provides a set that contains the
		// type of K should not make any difference.
		hNotListed := newCacheTestHarness(t)
		require.Equal(t, []uint32{keyK, keyD}, getTopLevelKeys(t, hNotListed))

		hListed := newCacheTestHarness(t)
		hListed.hoistedAlwaysHoistedKeyTypes = true
		require.Equal(t, []uint32{keyK, keyD}, getTopLevelKeys(t, hListed))
		require.Equal(t, hNotListed.storage.tags, hListed.storage.tags)
	})

	t.Run("NoSet", func(t *testing.T) {
		// If no set is provided, all keys should be hoisted, as
		// opposed to only K.
		h := newCacheTestHarness(t)
		h.noHoistedKeys = true
		require.Equal(t, []uint32{keyK, keyY, keyZ, keyD}, getTopLevelKeys(t, h))
	})
}

func TestRecursiveComputerOutcomeKeysHoisted(t *testing.T) {
	// Key O describes the outcome of key K, which belongs to a
	// function that is not pure. Key D depends on O, and on Y and
	// Z, whose graphlets have the same height as the one of O. This
	// ensures that O is not hoisted merely because it is the
	// tallest.
	ctx := context.Background()
	const keyI, keyJ, keyD, keyY, keyZ, keyK, keyO = 1, 2, 1001, 1002, 1003, cacheTestImpureKeyBase, cacheTestOutcomeKeyBase
	getJ := func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return get(keyJ)
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(keyI)
		},
		keyO: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			k, ok := get(keyK)
			return k / 10, ok
		},
		keyY: getJ,
		keyZ: getJ,
		keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			o, okO := get(keyO)
			_, okY := get(keyY)
			_, okZ := get(keyZ)
			return o, okO && okY && okZ
		},
	}

	t.Run("Set", func(t *testing.T) {
		// Whether the client provides a set that contains the
		// types of K and O should not make any difference.
		getTopLevelKeys := func(t *testing.T, h *cacheTestHarness) []uint32 {
			var topLevelKeys []uint32
			h.inspect = cacheTestGetTopLevelKeys(ctx, t, keyD, []uint32{keyK, keyO, keyY, keyZ, keyD}, &topLevelKeys)
			value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyI: 42, keyJ: 1}, keyD)
			require.Equal(t, uint32(4), value)
			return topLevelKeys
		}

		hNotListed := newCacheTestHarness(t)
		require.Equal(t, []uint32{keyK, keyO, keyD}, getTopLevelKeys(t, hNotListed))

		hListed := newCacheTestHarness(t)
		hListed.hoistedAlwaysHoistedKeyTypes = true
		require.Equal(t, []uint32{keyK, keyO, keyD}, getTopLevelKeys(t, hListed))
		require.Equal(t, hNotListed.storage.tags, hListed.storage.tags)
	})
}
