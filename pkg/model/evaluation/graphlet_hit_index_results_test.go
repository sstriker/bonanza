package evaluation_test

import (
	"context"
	"crypto/sha256"
	"testing"

	model_tag "bonanza.build/pkg/model/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// getGraphletHitIndexUpdates returns the current value of the counter
// of graphlet hits that were added to the index of graphlet hits after
// the cache confirmed them, having a given outcome.
func getGraphletHitIndexUpdates(t *testing.T, outcome string) float64 {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, metricFamily := range metricFamilies {
		if metricFamily.GetName() == "bonanza_evaluation_graphlet_hit_index_updates_total" {
			for _, metric := range metricFamily.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "outcome" && label.GetValue() == outcome {
						return metric.GetCounter().GetValue()
					}
				}
			}
		}
	}
	return 0
}

// TestRecursiveComputerGraphletHitIndexWithResults tests the index of
// graphlet hits in initial lookup results if graphlets and values are
// written as results, meaning that the cache keeps the value that was
// written first. Entries may only be added for graphlets that the
// cache confirmed it kept, so that no build follows the index to a
// graphlet containing a value that lost.
func TestRecursiveComputerGraphletHitIndexWithResults(t *testing.T) {
	ctx := context.Background()

	// O is overridden, S is a source whose value is determined by
	// the build, A consumes S and O, and R consumes A. As A and R
	// have variable dependencies, their graphlets are stored under
	// their initial sets of dependencies, and added to the index.
	const keyO, keyS, keyA, keyR = 1, 2, 3, 4
	newFunctions := func(sourceValue uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyS: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				if _, ok := get(keyO); !ok {
					return 0, false
				}
				return sourceValue, true
			},
			keyA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				s, okS := get(keyS)
				o, okO := get(keyO)
				return s + o + 0x10000, okS && okO
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, ok := get(keyA)
				return a + 0x20000, ok
			},
		}
	}
	overrides := map[uint32]uint32{keyO: 1}
	const firstSourceValue, secondSourceValue, thirdSourceValue = 0x61000001, 0x62000001, 0x63000001

	t.Run("IndexedAfterConfirmation", func(t *testing.T) {
		// Graphlets are added to the index once the cache
		// confirmed them. A subsequent build obtains them
		// through the index, without resolving their tags.
		h := newRestartTestHarness()
		storedBefore := getGraphletHitIndexUpdates(t, "Stored")
		firstRootValue, _, _, err := h.buildConcurrently(ctx, newFunctions(firstSourceValue), overrides, keyR)
		require.NoError(t, err)
		require.Greater(t, getGraphletHitIndexUpdates(t, "Stored"), storedBefore)

		hitsBefore := getGraphletHitIndexLookups(t, "Hit")
		rootValue, evaluations, _, err := h.buildConcurrently(ctx, newFunctions(secondSourceValue), overrides, keyR)
		require.NoError(t, err)
		require.Equal(t, firstRootValue, rootValue)
		require.Zero(t, evaluations[keyS])
		require.Greater(t, getGraphletHitIndexLookups(t, "Hit"), hitsBefore)
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(secondSourceValue)))
	})

	t.Run("LosingGraphletIsNotIndexed", func(t *testing.T) {
		// The first build stores its entries, which are then
		// hidden, so that the second build computes S as
		// well. When the second build writes S, the entries of
		// the first build reappear, meaning that the second
		// build loses, and adopts the values of the first
		// build. The second build must not add its graphlets
		// to the index, as lookups following it would observe
		// values that the cache did not keep.
		h := newRestartTestHarness()
		firstRootValue, _, _, err := h.buildConcurrently(ctx, newFunctions(firstSourceValue), overrides, keyR)
		require.NoError(t, err)
		firstTags := h.storage.hideTags()

		//
		// Only tags that the second build has not written are
		// restored. Initial lookup results are written such
		// that the last value is kept, meaning that the ones
		// written by the second build remain.
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok && existing != reference {
				for restoredKeyHash, restoredReference := range firstTags {
					h.storage.restoreTag(restoredKeyHash, restoredReference)
				}
			}
			answer()
		}
		rootValue, _, restartedKeysCount, err := h.buildConcurrently(ctx, newFunctions(secondSourceValue), overrides, keyR)
		require.NoError(t, err)
		require.Equal(t, firstRootValue, rootValue)
		require.NotZero(t, restartedKeysCount)
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(secondSourceValue)))

		// A third build obtains all values from the cache.
		// Lookups that follow the index must observe the
		// graphlets of the first build.
		h.storage.interceptResultTag = nil
		hitsBefore := getGraphletHitIndexLookups(t, "Hit")
		rootValue, evaluations, _, err := h.buildConcurrently(ctx, newFunctions(thirdSourceValue), overrides, keyR)
		require.NoError(t, err)
		require.Equal(t, firstRootValue, rootValue)
		require.Zero(t, evaluations[keyS])
		require.Zero(t, evaluations[keyA])
		require.Greater(t, getGraphletHitIndexLookups(t, "Hit"), hitsBefore)
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(secondSourceValue)))
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(thirdSourceValue)))
	})
}
