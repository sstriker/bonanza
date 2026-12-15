package evaluation_test

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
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

	t.Run("ValueLost", func(t *testing.T) {
		// If the value of a source loses, the second build
		// adopts the value of the first build. As graphlets
		// are only written once the value is confirmed, the
		// second build must never publish a graphlet
		// containing its own value of a source.
		h := newRestartTestHarness()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51), overrides, root)
		require.NoError(t, err)
		firstTags := h.storage.hideTags()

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
		require.Equal(t, float64(sourcesCount), metricsDelta["adoptions_evaluation_cache"])
		require.Zero(t, metricsDelta["result_updates_replaced"])
		require.Zero(t, metricsDelta["restart_aborts_adopted_twice"])
		for _, graphlet := range graphlets {
			for i := uint32(0); i < sourcesCount; i++ {
				require.False(t, h.storage.objectReachesObjectContaining(graphlet, marshaledCacheTestValue(sourceValue(0x52, i))), "Graphlet containing the value of key %d computed by the second build was written", firstSource+i)
			}
		}
		requireConsistentEntries(t, h)
	})

	t.Run("GraphletLost", func(t *testing.T) {
		// If the value of a source wins but its graphlet
		// loses, which can happen if the value entry of the
		// other build expired, the value entry is
		// authoritative, and the graphlet is replaced.
		h := newRestartTestHarness()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51), overrides, root)
		require.NoError(t, err)
		firstTags := h.storage.hideTags()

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
		require.Zero(t, metricsDelta["adoptions_evaluation_cache"])
		require.NotZero(t, metricsDelta["result_updates_replaced"])
		requireConsistentEntries(t, h)
	})
}

// cacheTestFailureBit is set in values of keys that record a failure,
// as determined by classifyCacheTestValue().
const cacheTestFailureBit = 0x80000000

// classifyCacheTestValue is a ValueClassifier for values of keys of the
// test harness. Values having the highest bit set record failures.
func classifyCacheTestValue(keyTypeName string, value model_core.TopLevelMessage[[]byte, object.LocalReference]) (model_evaluation.ValueClass, error) {
	message, err := uint32ValueUnmarshaler.Unmarshal(value.Message, value.OutgoingReferences.GetDegree())
	if err != nil {
		return model_evaluation.ValueClassUnknown, nil
	}
	uint32Value, ok := message.(wellknown.UInt32ValueView)
	if !ok {
		return model_evaluation.ValueClassUnknown, nil
	}
	if uint32Value.GetValue()&cacheTestFailureBit != 0 {
		return model_evaluation.ValueClassFailure, nil
	}
	return model_evaluation.ValueClassSuccess, nil
}

// TestRecursiveComputerFailurePolicy checks that successes are
// preferred over failures stored in the cache by other builds, and
// that both directions are reported as flakes.
func TestRecursiveComputerFailurePolicy(t *testing.T) {
	ctx := context.Background()

	// O is overridden. S is the result of an action, and A
	// depends on it.
	const keyO, keyS, keyA = 1, 2, 3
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
				return s &^ cacheTestFailureBit, okS
			},
		}
	}
	overrides := map[uint32]uint32{keyO: 1}

	// runBuilds performs a build that stores the first value of S
	// in the cache. It then performs a build that computes the
	// second value of S, while the first build's cache entries
	// reappear right before writes are answered.
	runBuilds := func(t *testing.T, first, second uint32) (*cacheTestHarness, uint32, uint64) {
		h := newRestartTestHarness()
		h.valueClassifier = classifyCacheTestValue
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(first), overrides, keyA)
		require.NoError(t, err)
		require.Empty(t, h.lastFlakes)
		firstTags := h.storage.hideTags()
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok {
				h.storage.restoreTag(keyHash, existing)
			}
			answer()
		}
		rootValue, _, restartedKeysCount, err := h.buildConcurrently(ctx, newFunctions(second), overrides, keyA)
		require.NoError(t, err)
		return h, rootValue, restartedKeysCount
	}

	t.Run("StoredFailureNewSuccess", func(t *testing.T) {
		// The success replaces the failure in the cache.
		h, rootValue, restartedKeysCount := runBuilds(t, cacheTestFailureBit|0x51, 0x52)
		require.Equal(t, uint32(0x52), rootValue)
		require.Zero(t, restartedKeysCount)
		require.Empty(t, h.lastCacheConflicts)
		require.Len(t, h.lastFlakes, 1)
		require.True(t, h.lastFlakes[0].FailureThenSuccess)
		require.Contains(t, h.storage.resultTagModes, model_tag.ResultTagModeReplacement)
		require.True(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(0x52)))
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(cacheTestFailureBit|0x51)))
	})

	t.Run("StoredSuccessNewFailure", func(t *testing.T) {
		// The build adopts the success stored in the cache,
		// instead of its own failure.
		h, rootValue, restartedKeysCount := runBuilds(t, 0x51, cacheTestFailureBit|0x52)
		require.Equal(t, uint32(0x51), rootValue)
		require.NotZero(t, restartedKeysCount)
		require.Empty(t, h.lastCacheConflicts)
		require.Len(t, h.lastFlakes, 1)
		require.False(t, h.lastFlakes[0].FailureThenSuccess)
		require.NotContains(t, h.storage.resultTagModes, model_tag.ResultTagModeReplacement)
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(cacheTestFailureBit|0x52)))
	})

	t.Run("StoredFailureNewFailure", func(t *testing.T) {
		// Different failures are treated like any other
		// difference: the value stored first is adopted.
		h, rootValue, _ := runBuilds(t, cacheTestFailureBit|0x51, cacheTestFailureBit|0x52)
		require.Equal(t, uint32(0x51), rootValue)
		require.Len(t, h.lastCacheConflicts, 1)
		require.Empty(t, h.lastFlakes)
	})

	t.Run("DifferentHoistedSets", func(t *testing.T) {
		// Test 14 of the review of FVW on #92: a failure is
		// stored, followed by a success whose hoisted
		// dependencies differ, as the hoisted dependencies of
		// a key depend on its value. The success replaces the
		// value entry of the failure. A third build must not
		// obtain the failure.
		const keyX, keyK = 3, 5
		const failure, success = cacheTestFailureBit | orderingLargeValue, orderingSmallValue + 1
		functions := func(valueK uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
				keyX: constantFunction(orderingMediumValue, keyO),
				keyK: constantFunction(valueK, keyX),
			}
		}
		overrides := map[uint32]uint32{keyO: orderingSmallValue}
		h := newRestartTestHarness()
		h.valueClassifier = classifyCacheTestValue
		first := h.runBuild(ctx, functions(failure), overrides, keyK)
		require.NoError(t, first.err)
		h.storage.interceptResultTag = restoringIntercept(h, h.storage.hideTags())
		second := h.runBuild(ctx, functions(success), overrides, keyK)
		require.NoError(t, second.err)
		require.Equal(t, uint32(success), second.rootValue)
		require.Len(t, second.flakes, 1)
		require.True(t, second.flakes[0].FailureThenSuccess)

		h.storage.interceptResultTag = nil
		third := h.runBuild(ctx, functions(failure), overrides, keyK)
		require.NoError(t, third.err)
		require.Equal(t, uint32(success), third.rootValue)
	})

	t.Run("StoredSuccessNewSuccess", func(t *testing.T) {
		// Different successes are treated like any other
		// difference: the value stored first is adopted.
		h, rootValue, _ := runBuilds(t, 0x51, 0x52)
		require.Equal(t, uint32(0x51), rootValue)
		require.Len(t, h.lastCacheConflicts, 1)
		require.Empty(t, h.lastFlakes)
	})
}

func TestRecursiveComputerReportedFlakes(t *testing.T) {
	// Evaluation functions may observe both a success and a failure
	// for the key they evaluate in ways that are not visible to the
	// evaluation cache (e.g., an action cache containing a failure,
	// while executing the action again succeeds). These should be
	// reported as flakes of the key, like those observed through
	// the evaluation cache.
	ctx := context.Background()
	const keyO, keyS, keyA = 1, 2, 3
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyS: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return 0x51, true
		},
		keyA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			s, okS := get(keyS)
			o, okO := get(keyO)
			return s + o, okS && okO
		},
	}
	overrides := map[uint32]uint32{keyO: 1}

	h := newRestartTestHarness()
	rootValue, _, _, err := h.buildConcurrently(ctx, functions, overrides, keyA)
	require.NoError(t, err)
	require.Equal(t, uint32(0x52), rootValue)
	require.Empty(t, h.lastFlakes)

	h = newRestartTestHarness()
	h.reportFlakes = map[uint32]bool{keyS: true}
	rootValue, _, _, err = h.buildConcurrently(ctx, functions, overrides, keyA)
	require.NoError(t, err)
	require.Equal(t, uint32(0x52), rootValue)
	require.Len(t, h.lastFlakes, 1)
	require.True(t, h.lastFlakes[0].FailureThenSuccess)
	require.Empty(t, h.lastCacheConflicts)
}
