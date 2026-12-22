package evaluation_test

import (
	"context"
	"maps"
	"sync"
	"testing"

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

func TestRecursiveComputerOutcomeKeysRace(t *testing.T) {
	// Keys K1 and K2 belong to a function that is not pure, and O1
	// and O2 describe their outcomes. Their values are 10 times the
	// value of an overridden key, plus a number identifying the
	// build that evaluated them. The outcomes leave out the latter.
	// Key P depends on O1 and O2, and the root key depends on P.
	//
	// Three builds evaluate K1 and K2 at the same time, obtaining
	// the same outcomes. Build C writes K1 first, and build B writes
	// K2 first. Each build continues to use its own values, so no
	// build derived P from the values that storage kept. As P is
	// keyed by the values of O1 and O2, as opposed to the ones of
	// K1 and K2, the graphlets written by the builds should still
	// be usable. The next build should thus perform the same cache
	// lookups and writes as the build after it, which has nothing
	// left to do.
	ctx := context.Background()
	const keyI, keyJ, keyP, keyRoot = 1, 2, 1000, 1001
	const keyK1, keyK2 = cacheTestImpureKeyBase, cacheTestImpureKeyBase + 1
	const keyO1, keyO2 = cacheTestOutcomeKeyBase, cacheTestOutcomeKeyBase + 1
	overrides := map[uint32]uint32{keyI: 1, keyJ: 2}
	newFunctions := func(build uint32, duringK1, duringK2 func()) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		newK := func(keyOverride uint32, during func()) func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return func(get func(uint32) (uint32, bool)) (uint32, bool) {
				v, ok := get(keyOverride)
				if ok && during != nil {
					during()
				}
				return 10*v + build, ok
			}
		}
		newO := func(keyK uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return func(get func(uint32) (uint32, bool)) (uint32, bool) {
				k, ok := get(keyK)
				return k / 10, ok
			}
		}
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyK1: newK(keyI, duringK1),
			keyK2: newK(keyJ, duringK2),
			keyO1: newO(keyK1),
			keyO2: newO(keyK2),
			keyP: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				o1, ok1 := get(keyO1)
				o2, ok2 := get(keyO2)
				return 10*o1 + o2, ok1 && ok2
			},
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(keyP)
			},
		}
	}

	h := newCacheTestHarness(t)
	runBuild := func(functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), root uint32) {
		if _, _, err := h.tryBuild(ctx, functions, overrides, root); err != nil {
			t.Errorf("Nested build failed: %s", err)
		}
	}

	// Build A evaluates K1, and runs build B while evaluating K2.
	// Build B runs build C while evaluating K1. Build C only
	// requests O1. Builds only write their results once they
	// complete, meaning that C writes first, followed by B and A.
	var onceK1A sync.Once
	evaluatedK1A := make(chan struct{})
	functionsA := newFunctions(
		1,
		func() { onceK1A.Do(func() { close(evaluatedK1A) }) },
		func() {
			<-evaluatedK1A
			runBuild(newFunctions(
				2,
				func() { runBuild(newFunctions(3, nil, nil), keyO1) },
				nil,
			), keyRoot)
		},
	)
	differentBefore := getImpureResultsCount(t, "different_reference")
	value, _ := h.build(ctx, t, functionsA, overrides, keyRoot)
	require.Equal(t, uint32(12), value)
	// B lost K1, and A lost K1 and K2.
	require.Equal(t, differentBefore+3, getImpureResultsCount(t, "different_reference"))

	// buildCounting performs a build, returning the number of tags
	// that were resolved, and the number of tags that were written.
	buildCounting := func(build uint32) (int, int) {
		resolvedBefore := h.storage.resolvedTagsCount
		tagsBefore := maps.Clone(h.storage.tags)
		value, evaluations := h.build(ctx, t, newFunctions(build, nil, nil), overrides, keyRoot)
		require.Equal(t, uint32(12), value)
		require.Empty(t, evaluations)
		written := 0
		for keyHash, reference := range h.storage.tags {
			if referenceBefore, ok := tagsBefore[keyHash]; !ok || referenceBefore != reference {
				written++
			}
		}
		return h.storage.resolvedTagsCount - resolvedBefore, written
	}
	resolvedAfterRace, writtenAfterRace := buildCounting(4)
	resolvedNoop, writtenNoop := buildCounting(5)
	require.Equal(t, resolvedNoop, resolvedAfterRace)
	require.Equal(t, writtenNoop, writtenAfterRace)
}
