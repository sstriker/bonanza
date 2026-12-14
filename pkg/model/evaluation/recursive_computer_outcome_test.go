package evaluation_test

import (
	"context"
	"crypto/sha256"
	"testing"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_tag "bonanza.build/pkg/model/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// getMetricsDelta returns by how much the counters maintained by
// RecursiveComputer increased since the provided values were obtained.
func getMetricsDelta(before map[string]float64) map[string]float64 {
	delta := map[string]float64{}
	for name, value := range model_evaluation.GetMetricsForTesting() {
		delta[name] = value - before[name]
	}
	return delta
}

// TestRecursiveComputerResultTagOutcomes checks that the outcomes of
// writing graphlets and values of keys to the cache are counted, and
// that keys whose values differ from the ones stored by other builds
// are reported as conflicts.
func TestRecursiveComputerResultTagOutcomes(t *testing.T) {
	ctx := context.Background()

	// O is overridden, S is a source and A depends on S and O.
	const keyO, keyS, keyA = 1, 2, 3
	newFunctions := func(sourceValue uint32, sourceDependsOnO bool) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyS: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				if sourceDependsOnO {
					if _, ok := get(keyO); !ok {
						return 0, false
					}
				}
				return sourceValue, true
			},
			keyA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				s, okS := get(keyS)
				o, okO := get(keyO)
				return s + o, okS && okO
			},
		}
	}
	overrides := map[uint32]uint32{keyO: 1}

	// restoreBeforeAnswering causes the first build's cache
	// entries to reappear right before a write of the second build
	// to the same tag is answered, as if the first build wrote them
	// concurrently.
	restoreBeforeAnswering := func(h *cacheTestHarness, firstTags map[[sha256.Size]byte]object.LocalReference) {
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok {
				h.storage.restoreTag(keyHash, existing)
			}
			answer()
		}
	}

	t.Run("Stored", func(t *testing.T) {
		// Writing to an empty cache stores all values. Only
		// graphlets and values are written as results. Other
		// entries (e.g., lists of dependencies) are written as
		// mutable values.
		h := newRestartTestHarness()
		metricsBefore := model_evaluation.GetMetricsForTesting()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51, true), overrides, keyA)
		require.NoError(t, err)

		metricsDelta := getMetricsDelta(metricsBefore)
		require.Equal(t, float64(len(h.storage.resultTagModes)), metricsDelta["result_updates_stored"])
		require.Zero(t, metricsDelta["result_updates_kept_same_reference"])
		require.Zero(t, metricsDelta["result_updates_kept_different_reference"])
		require.Zero(t, metricsDelta["result_updates_not_reported"])
		require.Zero(t, metricsDelta["adoptions_evaluation_cache"])
		require.Empty(t, h.lastCacheConflicts)

		require.NotEmpty(t, h.storage.resultTagModes)
		for _, mode := range h.storage.resultTagModes {
			require.Equal(t, model_tag.ResultTagModeResult, mode)
		}
		require.NotZero(t, h.storage.mutableWritesCount)
	})

	t.Run("KeptSameReference", func(t *testing.T) {
		// If another build wrote identical values first, they
		// are kept. This is not a conflict.
		h := newRestartTestHarness()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51, true), overrides, keyA)
		require.NoError(t, err)
		restoreBeforeAnswering(h, h.storage.hideTags())

		metricsBefore := model_evaluation.GetMetricsForTesting()
		_, _, restartedKeysCount, err := h.buildConcurrently(ctx, newFunctions(0x51, true), overrides, keyA)
		require.NoError(t, err)
		require.Zero(t, restartedKeysCount)

		metricsDelta := getMetricsDelta(metricsBefore)
		require.NotZero(t, metricsDelta["result_updates_kept_same_reference"])
		require.Zero(t, metricsDelta["result_updates_kept_different_reference"])
		require.Zero(t, metricsDelta["adoptions_evaluation_cache"])
		require.Empty(t, h.lastCacheConflicts)
	})

	for _, sourceDependsOnO := range []bool{false, true} {
		name := "KeptDifferentReferenceConstant"
		if sourceDependsOnO {
			name = "KeptDifferentReferenceVariable"
		}
		t.Run(name, func(t *testing.T) {
			// If another build wrote a different value for
			// S first, it is adopted and S is reported as a
			// conflict.
			h := newRestartTestHarness()
			firstRootValue, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51, sourceDependsOnO), overrides, keyA)
			require.NoError(t, err)
			restoreBeforeAnswering(h, h.storage.hideTags())

			metricsBefore := model_evaluation.GetMetricsForTesting()
			rootValue, _, restartedKeysCount, err := h.buildConcurrently(ctx, newFunctions(0x52, sourceDependsOnO), overrides, keyA)
			require.NoError(t, err)
			require.Equal(t, firstRootValue, rootValue)
			require.NotZero(t, restartedKeysCount)

			metricsDelta := getMetricsDelta(metricsBefore)
			require.NotZero(t, metricsDelta["result_updates_kept_different_reference"])
			require.Equal(t, 1.0, metricsDelta["adoptions_evaluation_cache"])
			require.Equal(t, float64(restartedKeysCount), metricsDelta["restarted_keys"])
			require.Zero(t, metricsDelta["restart_aborts_adopted_twice"])
			require.Zero(t, metricsDelta["restart_aborts_restart_limit"])
			require.Len(t, h.lastCacheConflicts, 1)
			require.Equal(t, sourceDependsOnO, h.lastCacheConflicts[0].HasVariableDependencies)
		})
	}

	t.Run("NotReported", func(t *testing.T) {
		// Writing results requires storage that reports which
		// value it kept.
		h := newRestartTestHarness()
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			done(model_tag.ResultTagOutcome[object.LocalReference]{})
		}
		metricsBefore := model_evaluation.GetMetricsForTesting()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51, true), overrides, keyA)
		require.Equal(t, codes.FailedPrecondition, status.Code(unwrapNestedErrors(err)))
		require.NotZero(t, getMetricsDelta(metricsBefore)["result_updates_not_reported"])
	})
}
