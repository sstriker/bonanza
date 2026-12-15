package evaluation_test

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_tag "bonanza.build/pkg/model/tag"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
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

// TestRecursiveComputerReplacement checks that cache entries are
// written as replacements in the cases where results that were stored
// first must not be kept.
func TestRecursiveComputerReplacement(t *testing.T) {
	ctx := context.Background()

	// O is overridden. Keys 10 to 29 are sources that yield a
	// different value for every build. Each of them depends on an
	// intermediate key in the range 40 to 59, which depends on O.
	// Depending on the order of the references of the keys, sources
	// either store their graphlets only, or both their graphlets and
	// their values. Key 30 is requested, and depends on all sources.
	const keyO, firstSource, sourcesCount, firstIntermediate = 1, 10, 20, 40
	const root = firstSource + sourcesCount
	sourceValue := func(build, i uint32) uint32 {
		return build<<24 | (firstSource+i)<<8 | (2 + i)
	}
	newFunctions := func(build uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
		for i := uint32(0); i < sourcesCount; i++ {
			functions[firstIntermediate+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				o, ok := get(keyO)
				return o + 1 + i, ok
			}
			functions[firstSource+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				v, ok := get(firstIntermediate + i)
				return build<<24 | (firstSource+i)<<8 | (v & 0xff), ok
			}
		}
		functions[root] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := uint32(0), true
			for i := uint32(0); i < sourcesCount; i++ {
				w, okSource := get(firstSource + i)
				v += w
				ok = ok && okSource
			}
			return v, ok
		}
		return functions
	}
	overrides := map[uint32]uint32{keyO: 1}
	// requireConsistentEntries checks that the cache entries of
	// sources don't contain the values of both builds.
	requireConsistentEntries := func(t *testing.T, h *cacheTestHarness) {
		for i := uint32(0); i < sourcesCount; i++ {
			require.False(
				t,
				h.storage.tagsReachObjectContaining(marshaledCacheTestValue(sourceValue(0x51, i))) &&
					h.storage.tagsReachObjectContaining(marshaledCacheTestValue(sourceValue(0x52, i))),
				"Cache entries contain values of key %d computed by both builds",
				firstSource+i,
			)
		}
	}

	t.Run("ChangeOfKind", func(t *testing.T) {
		// If storage reports that it kept an entry of a
		// different kind (e.g., a list of dependencies, for
		// which the last value written is kept), the result is
		// written once more as a replacement.
		h := newRestartTestHarness()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51), overrides, root)
		require.NoError(t, err)
		var indexEntry object.LocalReference
		for _, reference := range h.storage.hideTags() {
			if getLookupResultCase(t, h, reference) == model_evaluation_cache_pb.LookupResult_Initial_case.String() {
				indexEntry = reference
				break
			}
		}
		require.NotEqual(t, object.LocalReference{}, indexEntry)

		reportedIndexEntry := false
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			h.storage.lock.Lock()
			report := !reportedIndexEntry
			reportedIndexEntry = true
			h.storage.lock.Unlock()
			if report {
				done(model_tag.ResultTagOutcome[object.LocalReference]{
					Kept:     indexEntry,
					Complete: true,
					Reported: true,
				})
				return
			}
			answer()
		}
		metricsBefore := model_evaluation.GetMetricsForTesting()
		_, _, restartedKeysCount, err := h.buildConcurrently(ctx, newFunctions(0x51), overrides, root)
		require.NoError(t, err)
		require.Zero(t, restartedKeysCount)
		require.Empty(t, h.lastCacheConflicts)
		require.Equal(t, 1.0, getMetricsDelta(metricsBefore)["result_updates_replaced"])
		require.Contains(t, h.storage.resultTagModes, model_tag.ResultTagModeReplacement)
	})

	// valueEntrySources returns the sources for which the first
	// build wrote a value entry. Sources whose variable
	// dependencies are all hoisted only write a graphlet, which is
	// then the entry for which builds race.
	valueEntrySources := func(t *testing.T, h *cacheTestHarness, tags map[[sha256.Size]byte]object.LocalReference) map[uint32]bool {
		sources := map[uint32]bool{}
		for _, reference := range tags {
			if getLookupResultCase(t, h, reference) == model_evaluation_cache_pb.LookupResult_HitValue_case.String() {
				for i := uint32(0); i < sourcesCount; i++ {
					if h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(sourceValue(0x51, i))) {
						sources[i] = true
					}
				}
			}
		}
		require.NotEmpty(t, sources)
		require.Less(t, len(sources), sourcesCount)
		return sources
	}

	t.Run("ValueLost", func(t *testing.T) {
		// If the value of a source loses, the second build
		// adopts the value of the first build. As graphlets
		// are only written once the value is confirmed, the
		// second build must never publish a graphlet
		// containing its own value of a source that has a
		// value entry. Sources without a value entry race for
		// their graphlet, which the second build wins.
		h := newRestartTestHarness()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51), overrides, root)
		require.NoError(t, err)
		firstTags := h.storage.hideTags()
		sourcesWithValue := valueEntrySources(t, h, firstTags)

		var graphletsLock sync.Mutex
		var graphlets []object.LocalReference
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if getLookupResultCase(t, h, reference) == model_evaluation_cache_pb.LookupResult_HitGraphlet_case.String() {
				graphletsLock.Lock()
				graphlets = append(graphlets, reference)
				graphletsLock.Unlock()
			} else if existing, ok := firstTags[keyHash]; ok && existing != reference {
				h.storage.restoreTag(keyHash, existing)
			}
			answer()
		}
		metricsBefore := model_evaluation.GetMetricsForTesting()
		_, _, _, err = h.buildConcurrently(ctx, newFunctions(0x52), overrides, root)
		require.NoError(t, err)

		metricsDelta := getMetricsDelta(metricsBefore)
		require.Equal(t, float64(len(sourcesWithValue)), metricsDelta["adoptions_evaluation_cache"])
		require.Zero(t, metricsDelta["result_updates_replaced"])
		require.Zero(t, metricsDelta["restart_aborts_adopted_twice"])
		for _, graphlet := range graphlets {
			for i := range sourcesWithValue {
				require.False(t, h.storage.objectReachesObjectContaining(graphlet, marshaledCacheTestValue(sourceValue(0x52, i))), "Graphlet containing the value of key %d computed by the second build was written", firstSource+i)
			}
		}
		requireConsistentEntries(t, h)
	})

	t.Run("GraphletLost", func(t *testing.T) {
		// If the value of a source wins but its graphlet
		// loses, which can happen if the value entry of the
		// other build expired, the value entry is
		// authoritative, and the graphlet is replaced. Sources
		// without a value entry lose the only entry for which
		// builds race, and adopt the value of the first build.
		h := newRestartTestHarness()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51), overrides, root)
		require.NoError(t, err)
		firstTags := h.storage.hideTags()
		sourcesWithValue := valueEntrySources(t, h, firstTags)

		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok && existing != reference && getLookupResultCase(t, h, reference) == model_evaluation_cache_pb.LookupResult_HitGraphlet_case.String() {
				h.storage.restoreTag(keyHash, existing)
			}
			answer()
		}
		metricsBefore := model_evaluation.GetMetricsForTesting()
		_, _, _, err = h.buildConcurrently(ctx, newFunctions(0x52), overrides, root)
		require.NoError(t, err)

		metricsDelta := getMetricsDelta(metricsBefore)
		require.Equal(t, float64(sourcesCount-len(sourcesWithValue)), metricsDelta["adoptions_evaluation_cache"])
		require.NotZero(t, metricsDelta["result_updates_replaced"])
		requireConsistentEntries(t, h)
	})
}
