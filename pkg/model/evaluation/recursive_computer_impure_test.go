package evaluation_test

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/storage/object"

	"github.com/prometheus/client_golang/prometheus"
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
		hListed.hoistedImpureKeyTypes = true
		require.Equal(t, []uint32{keyK, keyD}, getTopLevelKeys(t, hListed))
		require.Equal(t, hNotListed.storage.tags, hListed.storage.tags)
	})

	t.Run("NoSet", func(t *testing.T) {
		// If no set is provided, all keys should be hoisted, as
		// opposed to only K.
		h := newCacheTestHarness(t)
		h.noHoistedKeys = true
		require.Equal(t, []uint32{keyK, keyY, keyZ, keyD}, getTopLevelKeys(t, h))

		// There should be no need to store graphlets.
		hoistedKeys, graphletGranularityTagKeyReference := h.getHoistedKeys()
		require.Nil(t, hoistedKeys)
		require.Equal(t, object.LocalReference{}, graphletGranularityTagKeyReference)
		for _, key := range []uint32{keyK, keyY, keyZ, keyD} {
			require.Contains(t, h.storage.tags, h.getInitialTagKeyHash(cacheTestValueGranularityTagKeyReference, key))
			require.NotContains(t, h.storage.tags, h.getInitialTagKeyHash(graphletGranularityTagKeyReference, key))
		}
	})
}

// Keys used by tests of keys of functions that are not pure.
const (
	// Keys for which overrides are provided.
	impureTestKeyI = 1
	impureTestKeyJ = 2
	// Key of a function that is not pure. It depends on Y and Z.
	impureTestKeyK = cacheTestImpureKeyBase
	// Pure keys whose graphlets have the same height.
	impureTestKeyY = 1000
	impureTestKeyZ = 1001
	// Pure key depending on K, Y and Z.
	impureTestKeyD = 1002
	// Pure key depending on D and K. Its value encodes the values of
	// K that it observed through both of them.
	impureTestKeyRoot = 1003
)

var impureTestOverrides = map[uint32]uint32{impureTestKeyI: 5, impureTestKeyJ: 6}

// newImpureTestFunctions returns the functions of the keys used by
// tests of keys of functions that are not pure, where K evaluates to a
// given value.
func newImpureTestFunctions(valueOfK uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		impureTestKeyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			_, okY := get(impureTestKeyY)
			_, okZ := get(impureTestKeyZ)
			return valueOfK, okY && okZ
		},
		impureTestKeyY: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(impureTestKeyI)
		},
		impureTestKeyZ: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(impureTestKeyJ)
		},
		impureTestKeyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			k, okK := get(impureTestKeyK)
			_, okY := get(impureTestKeyY)
			_, okZ := get(impureTestKeyZ)
			return 10 * k, okK && okY && okZ
		},
		impureTestKeyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			d, okD := get(impureTestKeyD)
			k, okK := get(impureTestKeyK)
			return 1000*d + k, okD && okK
		},
	}
}

// impureTestRootValue returns the value of the root key if both D and
// the root key itself observed the same value of K.
func impureTestRootValue(k uint32) uint32 {
	return 1000*10*k + k
}

func TestRecursiveComputerImpureKeysValueOnly(t *testing.T) {
	// Only the value of K should be stored. Its graphlet should have
	// height zero, regardless of whether K was computed or obtained
	// from the cache, so that this does not affect the tags of the
	// graphlets of keys depending on it. If its dependencies were
	// nested, its graphlet would have height one when computed.
	ctx := context.Background()

	hComputed := newCacheTestHarness(t)
	_, evaluations := hComputed.build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyK)
	require.Equal(t, 1, evaluations[impureTestKeyY])
	hComputed.storage.evictTags()
	value, evaluations := hComputed.build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyRoot)
	require.Equal(t, impureTestRootValue(3), value)
	require.NotZero(t, evaluations[impureTestKeyK])

	_, graphletGranularityTagKeyReference := hComputed.getHoistedKeys()
	valueTagKeyHashK := hComputed.getInitialTagKeyHash(cacheTestValueGranularityTagKeyReference, impureTestKeyK)
	require.Contains(t, hComputed.storage.tags, valueTagKeyHashK)
	require.NotContains(t, hComputed.storage.tags, hComputed.getInitialTagKeyHash(graphletGranularityTagKeyReference, impureTestKeyK))
	require.Contains(t, hComputed.storage.tags, hComputed.getInitialTagKeyHash(cacheTestValueGranularityTagKeyReference, impureTestKeyD))
	require.Contains(t, hComputed.storage.tags, hComputed.getInitialTagKeyHash(graphletGranularityTagKeyReference, impureTestKeyD))

	hHit := newCacheTestHarness(t)
	hHit.build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyK)
	value, evaluations = hHit.build(ctx, t, newImpureTestFunctions(4), impureTestOverrides, impureTestKeyRoot)
	require.Equal(t, impureTestRootValue(3), value)
	require.Zero(t, evaluations[impureTestKeyK])
	require.Equal(t, hComputed.evaluations.Message.Raw(), hHit.evaluations.Message.Raw())
	require.Subset(t, hHit.storage.tags, hComputed.storage.tags)

	// The dependencies of K should be hoisted from its graphlet, even
	// if its value has been computed, but has not been uploaded yet.
	for _, h := range []*cacheTestHarness{newCacheTestHarness(t), hHit} {
		var topLevelKeys []uint32
		h.inspect = cacheTestGetTopLevelKeys(ctx, t, impureTestKeyK, []uint32{impureTestKeyK, impureTestKeyY, impureTestKeyZ}, &topLevelKeys)
		h.build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyK)
		require.Equal(t, []uint32{impureTestKeyK, impureTestKeyY, impureTestKeyZ}, topLevelKeys)
	}
}

func TestRecursiveComputerImpureKeysDifferentHoistedKeys(t *testing.T) {
	// Two builds using different sets of hoisted keys evaluate K at
	// the same time, obtaining different values. Subsequent builds
	// should agree on the value of K, regardless of which set they
	// use. If graphlets of K were stored, builds would obtain the
	// value written by the build using the same set.
	ctx := context.Background()
	storage := newCacheTestStorage()
	newHarness := func(hoistedKeys ...uint32) *cacheTestHarness {
		h := newCacheTestHarnessWithStorage(storage)
		h.hoistedKeys = hoistedKeys
		return h
	}

	functions := newImpureTestFunctions(1)
	computeK := functions[impureTestKeyK]
	functions[impureTestKeyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		value, ok := computeK(get)
		if ok {
			// Perform the second build in its entirety while
			// the first one is evaluating K.
			if otherValue, _, err := newHarness(impureTestKeyD).tryBuild(ctx, newImpureTestFunctions(2), impureTestOverrides, impureTestKeyRoot); err != nil {
				t.Errorf("Second build failed: %s", err)
			} else if otherValue != impureTestRootValue(2) {
				t.Errorf("Second build yielded %d", otherValue)
			}
		}
		return value, ok
	}
	value, _ := newHarness().build(ctx, t, functions, impureTestOverrides, impureTestKeyRoot)
	require.Equal(t, impureTestRootValue(1), value)

	// The second build wrote its value first.
	value1, evaluations1 := newHarness().build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyRoot)
	require.Equal(t, impureTestRootValue(2), value1)
	require.Empty(t, evaluations1)
	value2, evaluations2 := newHarness(impureTestKeyD).build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyRoot)
	require.Empty(t, evaluations2)
	require.Equal(t, value1, value2)
}

func TestRecursiveComputerImpureKeysConstant(t *testing.T) {
	// Values of keys of functions that are not pure can't be
	// constant, as keys depending on them would otherwise be stored
	// without their tag keys depending on the value.
	functions := newImpureTestFunctions(1)
	functions[impureTestKeyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return 1, true
	}
	_, _, err := newCacheTestHarness(t).tryBuild(context.Background(), functions, impureTestOverrides, impureTestKeyRoot)
	require.ErrorContains(t, err, "Key belongs to a function that is not pure, but does not depend on any keys for which overrides are present")
}

// getImpureResultsCount returns the number of values of keys of
// functions that are not pure that were written to the cache, for which
// storage reported a given outcome.
func getImpureResultsCount(t *testing.T, outcome string) float64 {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, metricFamily := range metricFamilies {
		if metricFamily.GetName() == "bonanza_evaluation_impure_results_total" {
			for _, metric := range metricFamily.GetMetric() {
				if metric.GetLabel()[0].GetValue() == outcome {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func TestRecursiveComputerImpureKeysFirstValueKept(t *testing.T) {
	ctx := context.Background()

	t.Run("OtherBuildWroteFirst", func(t *testing.T) {
		// If another build writes a different value of K while
		// this build is evaluating it, this build continues to
		// use its own value. Subsequent builds should use the
		// value that was written first.
		h := newCacheTestHarness(t)
		functions := newImpureTestFunctions(1)
		computeK := functions[impureTestKeyK]
		functions[impureTestKeyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			value, ok := computeK(get)
			if ok {
				if _, _, err := h.tryBuild(ctx, newImpureTestFunctions(2), impureTestOverrides, impureTestKeyRoot); err != nil {
					t.Errorf("Second build failed: %s", err)
				}
			}
			return value, ok
		}

		sameBefore := getImpureResultsCount(t, "same_reference")
		differentBefore := getImpureResultsCount(t, "different_reference")
		value, _ := h.build(ctx, t, functions, impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(1), value)
		require.Equal(t, sameBefore+1, getImpureResultsCount(t, "same_reference"))
		require.Equal(t, differentBefore+1, getImpureResultsCount(t, "different_reference"))

		value, evaluations := h.build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(2), value)
		require.Empty(t, evaluations)
	})

	t.Run("OnlyHitsOfImpureKeys", func(t *testing.T) {
		// Only the hit of K should be written such that the first
		// value is kept. Neither lists of missing dependencies of
		// K nor lookup results of other keys should be.
		h := newCacheTestHarness(t)
		h.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)
		require.Len(t, h.storage.resultTags, 1)
		require.NotContains(t, h.storage.resultTags, h.getInitialTagKeyHash(cacheTestValueGranularityTagKeyReference, impureTestKeyK))
	})

	t.Run("EntryOfAnotherKind", func(t *testing.T) {
		// The first and third builds evaluate K without depending
		// on Z, while the second one does depend on it. The third
		// build completes first, writing a value. The second one
		// replaces it by a list of missing dependencies, which
		// storage keeps when the first build writes its value.
		h := newCacheTestHarness(t)
		newFunctions := func(valueOfK uint32, dependOnZ bool, duringK func() error) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
			functions := newImpureTestFunctions(valueOfK)
			functions[impureTestKeyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				_, ok := get(impureTestKeyY)
				if dependOnZ {
					_, okZ := get(impureTestKeyZ)
					ok = ok && okZ
				}
				if ok {
					if err := duringK(); err != nil {
						t.Errorf("Nested build failed: %s", err)
					}
				}
				return valueOfK, ok
			}
			return functions
		}

		differentKindBefore := getImpureResultsCount(t, "different_kind")
		value, _ := h.build(ctx, t, newFunctions(1, false, func() error {
			_, _, err := h.tryBuild(ctx, newFunctions(2, true, func() error {
				_, _, err := h.tryBuild(ctx, newFunctions(3, false, func() error { return nil }), impureTestOverrides, impureTestKeyK)
				return err
			}), impureTestOverrides, impureTestKeyK)
			return err
		}), impureTestOverrides, impureTestKeyK)
		require.Equal(t, uint32(1), value)
		require.Equal(t, differentKindBefore+1, getImpureResultsCount(t, "different_kind"))

		// The list of missing dependencies leads to the value
		// written by the second build.
		value, evaluations := h.build(ctx, t, newImpureTestFunctions(4), impureTestOverrides, impureTestKeyK)
		require.Equal(t, uint32(2), value)
		require.Empty(t, evaluations)
	})
}

func TestRecursiveComputerImpureKeysUploadGate(t *testing.T) {
	ctx := context.Background()

	t.Run("HeldWhilePending", func(t *testing.T) {
		// Storage only reports that it kept the value of K some
		// time after it was written. Lookup results of D and the
		// root key are keyed by the value of K, so they should
		// only be written after that.
		h := newCacheTestHarness(t)
		var reportedAt atomic.Int64
		reportedAt.Store(-1)
		h.storage.reportResult = func(report func()) {
			go func() {
				time.Sleep(100 * time.Millisecond)
				reportedAt.Store(int64(h.storage.getUpdatedTagsCount()))
				report()
			}()
		}
		value, _ := h.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(1), value)

		require.NotEqual(t, int64(-1), reportedAt.Load())
		for _, key := range []uint32{impureTestKeyD, impureTestKeyRoot} {
			index := slices.Index(h.storage.updatedTags, h.getInitialTagKeyHash(cacheTestValueGranularityTagKeyReference, key))
			require.GreaterOrEqual(t, int64(index), reportedAt.Load(), "key %d", key)
		}
	})

	t.Run("SkippedIfNotKept", func(t *testing.T) {
		// Another build writes a different value of K while this
		// build is evaluating it. Lookup results keyed by the
		// value of K that this build uses should not be written,
		// as other builds don't obtain it.
		h := newCacheTestHarness(t)
		functions := newImpureTestFunctions(1)
		computeK := functions[impureTestKeyK]
		functions[impureTestKeyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			value, ok := computeK(get)
			if ok {
				if _, _, err := h.tryBuild(ctx, newImpureTestFunctions(2), impureTestOverrides, impureTestKeyRoot); err != nil {
					t.Errorf("Second build failed: %s", err)
				}
			}
			return value, ok
		}
		value, _ := h.build(ctx, t, functions, impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(1), value)

		// If the value of K disappears and a build obtains the
		// value that the first build used, D and the root key
		// need to be evaluated, as no results keyed by it exist.
		h.storage.evictResultTags()
		value, evaluations := h.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(1), value)
		require.NotZero(t, evaluations[impureTestKeyK])
		require.NotZero(t, evaluations[impureTestKeyD])
		require.NotZero(t, evaluations[impureTestKeyRoot])
	})

	t.Run("DependencyNotKept", func(t *testing.T) {
		// K2 belongs to a function that is not pure, and depends
		// on K. As storage did not keep the value of K that this
		// build uses, it should not write the value of K2.
		// Nothing will thus be reported for K2, which should not
		// cause the build to wait for it.
		const keyK2 = cacheTestImpureKeyBase + 1
		h := newCacheTestHarness(t)
		functions := newImpureTestFunctions(1)
		computeK := functions[impureTestKeyK]
		functions[impureTestKeyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			value, ok := computeK(get)
			if ok {
				if _, _, err := h.tryBuild(ctx, newImpureTestFunctions(2), impureTestOverrides, impureTestKeyK); err != nil {
					t.Errorf("Second build failed: %s", err)
				}
			}
			return value, ok
		}
		functions[keyK2] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			k, ok := get(impureTestKeyK)
			return k + 100, ok
		}
		functions[impureTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(keyK2)
		}
		value, _ := h.build(ctx, t, functions, impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, uint32(101), value)
		require.NotContains(t, h.storage.tags, h.getInitialTagKeyHash(cacheTestValueGranularityTagKeyReference, keyK2))
		require.NotContains(t, h.storage.tags, h.getInitialTagKeyHash(cacheTestValueGranularityTagKeyReference, impureTestKeyRoot))
	})
}
