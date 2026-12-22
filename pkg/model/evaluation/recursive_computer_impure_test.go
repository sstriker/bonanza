package evaluation_test

import (
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
		differentBefore := getImpureResultsCount(t, "different_outcome")
		value, _ := h.build(ctx, t, functions, impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(1), value)
		require.Equal(t, sameBefore+1, getImpureResultsCount(t, "same_reference"))
		require.Equal(t, differentBefore+1, getImpureResultsCount(t, "different_outcome"))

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

func TestRecursiveComputerImpureKeysAdoption(t *testing.T) {
	ctx := context.Background()

	// Values of K are 10 times the value of an overridden key, plus
	// a number identifying the build that evaluated them. O describes
	// the outcome of K, leaving out the latter. P depends on O, and
	// is the root key.
	const keyI, keyO, keyP = 1, 1000, 1001
	overrides := map[uint32]uint32{keyI: 4}
	newFunctions := func(build uint32, duringK func()) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			impureTestKeyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				v, ok := get(keyI)
				if ok && duringK != nil {
					duringK()
				}
				return 10*v + build, ok
			},
			keyO: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				k, ok := get(impureTestKeyK)
				return k / 10, ok
			},
			keyP: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				o, ok := get(keyO)
				return o + 100, ok
			},
		}
	}
	compareOutcomes := func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
		if own/10 == kept/10 {
			return model_evaluation.OutcomeSame, nil
		}
		return model_evaluation.OutcomeDifferent, nil
	}

	// buildCounting performs a build, returning the number of tags
	// that were resolved, and the number of tags that were written.
	buildCounting := func(t *testing.T, h *cacheTestHarness, build uint32) (int, int) {
		resolvedBefore := h.storage.resolvedTagsCount
		tagsBefore := maps.Clone(h.storage.tags)
		value, evaluations := h.build(ctx, t, newFunctions(build, nil), overrides, keyP)
		require.Equal(t, uint32(104), value)
		require.Empty(t, evaluations)
		written := 0
		for keyHash, reference := range h.storage.tags {
			if referenceBefore, ok := tagsBefore[keyHash]; !ok || referenceBefore != reference {
				written++
			}
		}
		return h.storage.resolvedTagsCount - resolvedBefore, written
	}

	// raceAndCheck lets a build evaluate K, while another build that
	// only requests K writes a value of K first. As both describe the
	// same outcome, the first build should adopt the value that was
	// kept. Only the first build writes results of O and P, which
	// should be keyed by the value that was kept. The next build
	// should thus perform the same cache lookups and writes as the
	// build after it, which has nothing left to do.
	//
	// Once the other build completes, reportResult is used to report
	// which value storage kept.
	raceAndCheck := func(t *testing.T, reportResult func(report func())) {
		h := newCacheTestHarness(t)
		h.compareOutcomes = compareOutcomes
		sameOutcomeBefore := getImpureResultsCount(t, "same_outcome")
		value, _ := h.build(ctx, t, newFunctions(1, func() {
			if _, _, err := newCacheTestHarnessWithStorage(h.storage).tryBuild(ctx, newFunctions(2, nil), overrides, impureTestKeyK); err != nil {
				t.Errorf("Other build failed: %s", err)
			}
			h.storage.setReportResult(reportResult)
		}), overrides, keyP)
		require.Equal(t, uint32(104), value)
		require.Equal(t, sameOutcomeBefore+1, getImpureResultsCount(t, "same_outcome"))

		h.storage.setReportResult(nil)
		resolvedAfterRace, writtenAfterRace := buildCounting(t, h, 3)
		resolvedNoop, writtenNoop := buildCounting(t, h, 4)
		require.Equal(t, resolvedNoop, resolvedAfterRace)
		require.Equal(t, writtenNoop, writtenAfterRace)
	}

	t.Run("AnswerBeforeUploadCompletes", func(t *testing.T) {
		// Storage reports the value that it kept while K is still
		// being uploaded, and the outcomes are compared before the
		// upload of K completes. Completing the upload should not
		// cause the evaluation to revert to its own value.
		raceAndCheck(t, func(report func()) {
			comparedBefore := getImpureResultsCount(t, "same_outcome")
			report()
			for deadline := time.Now().Add(10 * time.Second); getImpureResultsCount(t, "same_outcome") == comparedBefore; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Error("Outcomes were not compared")
					return
				}
			}
			time.Sleep(50 * time.Millisecond)
		})
	})

	t.Run("AnswerAfterUploadCompletes", func(t *testing.T) {
		// Storage reports the value that it kept some time after
		// the upload of K completed. Uploads of O and P should be
		// held until then.
		raceAndCheck(t, func(report func()) {
			go func() {
				time.Sleep(100 * time.Millisecond)
				report()
			}()
		})
	})

	t.Run("DifferentOutcome", func(t *testing.T) {
		// If the values describe different outcomes, the build
		// should continue to use its own value, and not write
		// results keyed by it.
		h := newCacheTestHarness(t)
		h.compareOutcomes = func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
			return model_evaluation.OutcomeDifferent, nil
		}
		differentOutcomeBefore := getImpureResultsCount(t, "different_outcome")
		value, _ := h.build(ctx, t, newFunctions(1, func() {
			if _, _, err := newCacheTestHarnessWithStorage(h.storage).tryBuild(ctx, newFunctions(2, nil), overrides, impureTestKeyK); err != nil {
				t.Errorf("Other build failed: %s", err)
			}
		}), overrides, keyP)
		require.Equal(t, uint32(104), value)
		require.Equal(t, differentOutcomeBefore+1, getImpureResultsCount(t, "different_outcome"))

		// The next build obtains the value that was kept, but no
		// results of O, as these are keyed by the value of K. The
		// result of P is keyed by the value of O, which is the
		// same.
		value, evaluations := h.build(ctx, t, newFunctions(3, nil), overrides, keyP)
		require.Equal(t, uint32(104), value)
		require.Zero(t, evaluations[impureTestKeyK])
		require.NotZero(t, evaluations[keyO])
		require.Zero(t, evaluations[keyP])
	})

	t.Run("ComparisonFailure", func(t *testing.T) {
		// If the values can't be compared, the build should
		// continue to use its own value.
		h := newCacheTestHarness(t)
		h.compareOutcomes = func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
			return model_evaluation.OutcomeSame, status.Error(codes.Internal, "Failed to read results")
		}
		comparisonFailedBefore := getImpureResultsCount(t, "comparison_failed")
		value, _ := h.build(ctx, t, newFunctions(1, func() {
			if _, _, err := newCacheTestHarnessWithStorage(h.storage).tryBuild(ctx, newFunctions(2, nil), overrides, impureTestKeyK); err != nil {
				t.Errorf("Other build failed: %s", err)
			}
		}), overrides, keyP)
		require.Equal(t, uint32(104), value)
		require.Equal(t, comparisonFailedBefore+1, getImpureResultsCount(t, "comparison_failed"))
		value, evaluations := h.build(ctx, t, newFunctions(3, nil), overrides, keyP)
		require.Equal(t, uint32(104), value)
		require.NotZero(t, evaluations[keyO])
	})

	t.Run("SameValue", func(t *testing.T) {
		// Both builds obtain the same value, as is the case for
		// HTTPFileContents if both builds download the same file.
		// Storage keeps a value having the same reference, so the
		// results of both builds are keyed by it.
		h := newCacheTestHarness(t)
		sameReferenceBefore := getImpureResultsCount(t, "same_reference")
		value, _ := h.build(ctx, t, newFunctions(1, func() {
			if _, _, err := newCacheTestHarnessWithStorage(h.storage).tryBuild(ctx, newFunctions(1, nil), overrides, impureTestKeyK); err != nil {
				t.Errorf("Other build failed: %s", err)
			}
		}), overrides, keyP)
		require.Equal(t, uint32(104), value)
		require.Equal(t, sameReferenceBefore+2, getImpureResultsCount(t, "same_reference"))
		resolvedAfterRace, writtenAfterRace := buildCounting(t, h, 3)
		resolvedNoop, writtenNoop := buildCounting(t, h, 4)
		require.Equal(t, resolvedNoop, resolvedAfterRace)
		require.Equal(t, writtenNoop, writtenAfterRace)
	})

	t.Run("DependentsInFlight", func(t *testing.T) {
		// K is uploaded while O is being evaluated, and O only
		// completes once the outcomes have been compared. O thus
		// uses the value of K that this build computed. Q also
		// depends on K, but is only requested by P once O
		// completes, so it uses the value that was adopted.
		// Results of O, Q and P should be keyed by the value that
		// was kept.
		const keyQ = 1002
		newFunctionsWithQ := func(build uint32, duringK, duringO func()) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
			functions := newFunctions(build, duringK)
			computeO := functions[keyO]
			functions[keyO] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				o, ok := computeO(get)
				if ok && duringO != nil {
					duringO()
				}
				return o, ok
			}
			functions[keyQ] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				k, ok := get(impureTestKeyK)
				return k / 10, ok
			}
			functions[keyP] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				o, ok := get(keyO)
				if !ok {
					return 0, false
				}
				q, ok := get(keyQ)
				return o + q + 100, ok
			}
			return functions
		}

		h := newCacheTestHarness(t)
		h.compareOutcomes = compareOutcomes
		sameOutcomeBefore := getImpureResultsCount(t, "same_outcome")
		reported := make(chan struct{})
		uploadCompleted := make(chan error, 1)
		value, _ := h.build(ctx, t, newFunctionsWithQ(
			1,
			func() {
				if _, _, err := newCacheTestHarnessWithStorage(h.storage).tryBuild(ctx, newFunctions(2, nil), overrides, impureTestKeyK); err != nil {
					t.Errorf("Other build failed: %s", err)
				}
				h.storage.setReportResult(func(report func()) {
					report()
					close(reported)
				})
			},
			func() {
				// Upload the keys that have been evaluated
				// so far, up to and including K.
				go func() {
					for {
						if _, err := h.recursiveComputer.ProcessNextUploadableKey(ctx); err != nil {
							uploadCompleted <- err
							return
						}
						select {
						case <-reported:
							uploadCompleted <- nil
							return
						default:
						}
					}
				}()
				for deadline := time.Now().Add(10 * time.Second); getImpureResultsCount(t, "same_outcome") == sameOutcomeBefore; time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Error("Outcomes were not compared")
						return
					}
				}
			},
		), overrides, keyP)
		require.NoError(t, <-uploadCompleted)
		require.Equal(t, uint32(108), value)
		require.Equal(t, sameOutcomeBefore+1, getImpureResultsCount(t, "same_outcome"))

		h.storage.setReportResult(nil)
		buildCountingWithQ := func(build uint32) (int, int) {
			resolvedBefore := h.storage.resolvedTagsCount
			tagsBefore := maps.Clone(h.storage.tags)
			value, evaluations := h.build(ctx, t, newFunctionsWithQ(build, nil, nil), overrides, keyP)
			require.Equal(t, uint32(108), value)
			require.Empty(t, evaluations)
			written := 0
			for keyHash, reference := range h.storage.tags {
				if referenceBefore, ok := tagsBefore[keyHash]; !ok || referenceBefore != reference {
					written++
				}
			}
			return h.storage.resolvedTagsCount - resolvedBefore, written
		}
		resolvedAfterRace, writtenAfterRace := buildCountingWithQ(3)
		resolvedNoop, writtenNoop := buildCountingWithQ(4)
		require.Equal(t, resolvedNoop, resolvedAfterRace)
		require.Equal(t, writtenNoop, writtenAfterRace)
	})

	t.Run("ThreeBuilds", func(t *testing.T) {
		// K1 and K2 belong to a function that is not pure, and O1
		// and O2 describe their outcomes. P depends on O1 and O2.
		//
		// Three builds evaluate K1 and K2 at the same time,
		// obtaining the same outcomes. Build C writes K1 first,
		// and build B writes K2 first. No build thus obtained
		// both values that storage kept. As builds adopt values
		// that storage kept, B and A should still write results
		// of P that are keyed by them. The next build should thus
		// perform the same cache lookups and writes as the build
		// after it, which has nothing left to do.
		const keyJ, keyO1, keyO2, keyP, keyRoot = 2, 2000, 2001, 2002, 2003
		const keyK1, keyK2 = cacheTestImpureKeyBase, cacheTestImpureKeyBase + 1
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
		h.compareOutcomes = compareOutcomes
		runBuild := func(functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), root uint32) {
			hNested := newCacheTestHarnessWithStorage(h.storage)
			hNested.compareOutcomes = compareOutcomes
			if _, _, err := hNested.tryBuild(ctx, functions, overrides, root); err != nil {
				t.Errorf("Nested build failed: %s", err)
			}
		}

		// Build A evaluates K1, and runs build B while evaluating
		// K2. Build B runs build C while evaluating K1. Build C
		// only requests O1. Builds only write their results once
		// they complete, meaning that C writes first, followed by
		// B and A.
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
		sameOutcomeBefore := getImpureResultsCount(t, "same_outcome")
		value, _ := h.build(ctx, t, functionsA, overrides, keyRoot)
		require.Equal(t, uint32(12), value)
		// B lost K1, and A lost K1 and K2.
		require.Equal(t, sameOutcomeBefore+3, getImpureResultsCount(t, "same_outcome"))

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
	})
}

// impureRestartTest is used to test what happens if the value of K is
// superseded while evaluation is in progress. L depends on K, and is
// evaluated until storage has reported which value of K it kept. The
// root key depends on L and K.
type impureRestartTest struct {
	*cacheTestHarness
	recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]
	attempts          int
	// If set, storage holds back reports of which values it kept
	// once buildOther() completes.
	holdReceiversAfterOtherBuild bool
}

const (
	impureRestartTestKeyL    = 1004
	impureRestartTestKeyRoot = 1005
)

func newImpureRestartTest(t *testing.T) *impureRestartTest {
	rt := &impureRestartTest{cacheTestHarness: newCacheTestHarness(t)}
	rt.startAttempt = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		rt.recursiveComputer = recursiveComputer
		rt.attempts++
	}
	return rt
}

// supersedeDuringL lets storage hold back reports of which values it
// kept. It returns a function that can be provided to newFunctions(),
// which releases these reports while L is being evaluated, and waits for
// the evaluation to be superseded. If storage reported the value of K
// right away, L might not be evaluated at all.
func (rt *impureRestartTest) supersedeDuringL(ctx context.Context, t *testing.T) func() bool {
	rt.holdReceiversAfterOtherBuild = true
	return func() bool {
		if rt.attempts > 1 {
			return true
		}
		if err := rt.storage.FlushTags(ctx); err != nil {
			t.Errorf("Failed to flush tags: %s", err)
		}
		return model_evaluation.IsSupersededForTesting(rt.recursiveComputer)
	}
}

// newFunctions returns the functions of all keys. duringK is called
// while evaluating K, while waitForL is called while evaluating L until
// it returns true.
func (*impureRestartTest) newFunctions(t *testing.T, valueOfK uint32, duringK func(), waitForL func() bool) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	functions := newImpureTestFunctions(valueOfK)
	computeK := functions[impureTestKeyK]
	functions[impureTestKeyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		value, ok := computeK(get)
		if ok {
			duringK()
		}
		return value, ok
	}
	functions[impureRestartTestKeyL] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		k, ok := get(impureTestKeyK)
		if ok {
			for deadline := time.Now().Add(10 * time.Second); !waitForL(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Error("Storage did not report which value of K it kept")
					break
				}
			}
		}
		return 10 * k, ok
	}
	functions[impureRestartTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		l, okL := get(impureRestartTestKeyL)
		k, okK := get(impureTestKeyK)
		return 1000*l + k, okL && okK
	}
	return functions
}

// buildOther performs another build that uses the same storage and
// evaluates K to a given value.
//
// The other build waits for storage to report which value of K it kept
// before it completes, as its results depend on it. Reports are thus
// only held back once it completes.
func (rt *impureRestartTest) buildOther(ctx context.Context, t *testing.T, valueOfK uint32) {
	if _, _, err := newCacheTestHarnessWithStorage(rt.storage).tryBuild(ctx, newImpureTestFunctions(valueOfK), impureTestOverrides, impureTestKeyK); err != nil {
		t.Errorf("Other build failed: %s", err)
	}
	if rt.holdReceiversAfterOtherBuild {
		rt.storage.lock.Lock()
		rt.storage.holdReceivers = true
		rt.storage.lock.Unlock()
	}
}

// pausingTestQueues evaluates all keys using a single worker, which can
// be paused before evaluating a key.
type pausingTestQueues struct {
	queue *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]
	pause func(ctx context.Context, recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata])
}

func (q *pausingTestQueues) PickQueue(keyTypeName string, isCacheLookup bool) *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata] {
	return q.queue
}

func (q *pausingTestQueues) ProcessAllEvaluatableKeys(group program.Group, recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
	group.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		for {
			q.pause(ctx, recursiveComputer)
			if !recursiveComputer.ProcessNextEvaluatableKey(ctx, q.queue) {
				return nil
			}
		}
	})
}

func TestRecursiveComputerImpureKeysRestart(t *testing.T) {
	ctx := context.Background()
	newCountIncreased := func(t *testing.T, outcome string) func() bool {
		before := getImpureResultsCount(t, outcome)
		return func() bool { return getImpureResultsCount(t, outcome) > before }
	}

	t.Run("DifferentOutcome", func(t *testing.T) {
		// Another build writes a different value of K first. The
		// evaluation of L, which is already in progress, should
		// complete. It should not be uploaded, as it is keyed by
		// a value of K that storage did not keep. The root key
		// should not be evaluated until the evaluation is
		// restarted, so that it only observes the value of K that
		// was kept.
		rt := newImpureRestartTest(t)
		rootValues := []uint32{}
		functions := rt.newFunctions(
			t,
			/* valueOfK = */ 1,
			func() { rt.buildOther(ctx, t, 2) },
			rt.supersedeDuringL(ctx, t),
		)
		computeRoot := functions[impureRestartTestKeyRoot]
		functions[impureRestartTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			value, ok := computeRoot(get)
			if ok {
				rootValues = append(rootValues, value)
			}
			return value, ok
		}
		// Comparing outcomes may require values of dependencies.
		var comparisons [][2]uint32
		rt.compareOutcomes = func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
			if y, ok := get(impureTestKeyY); !ok || y != 5 {
				t.Error("Failed to obtain the value of Y")
			}
			comparisons = append(comparisons, [2]uint32{own, kept})
			return model_evaluation.OutcomeDifferent, nil
		}
		value, _ := rt.build(ctx, t, functions, impureTestOverrides, impureRestartTestKeyRoot)
		require.Equal(t, impureTestRootValue(2), value)
		require.Equal(t, []uint32{impureTestRootValue(2)}, rootValues)
		require.Equal(t, 2, rt.attempts)
		require.Equal(t, [][2]uint32{{1, 2}}, comparisons)

		// Restarting should not affect how results are cached, when
		// compared to a build that merely obtains the value of K
		// from the cache. Let probe keys be numbered in the same
		// way, even though the other build is performed first.
		rtHit := newImpureRestartTest(t)
		rtHit.storage.buildsCount.Store(1)
		rtHit.buildOther(ctx, t, 2)
		rtHit.storage.buildsCount.Store(0)
		hHit := newCacheTestHarnessWithStorage(rtHit.storage)
		value, _ = hHit.build(
			ctx,
			t,
			rt.newFunctions(t, 3, func() { t.Error("Value of K was not cached") }, func() bool { return true }),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		require.Equal(t, impureTestRootValue(2), value)
		_, graphletGranularityTagKeyReference := hHit.getHoistedKeys()
		require.Contains(t, rtHit.storage.tags, hHit.getInitialTagKeyHash(graphletGranularityTagKeyReference, impureRestartTestKeyRoot))
		require.Subset(t, rt.storage.tags, rtHit.storage.tags)

		// If K yields its first value once more, L needs to be
		// evaluated, as no results keyed by that value exist.
		h := newCacheTestHarnessWithStorage(rt.storage)
		rt.storage.holdReceivers = false
		rt.storage.evictResultTags()
		value, evaluations := h.build(
			ctx,
			t,
			rt.newFunctions(t, 1, func() {}, func() bool { return true }),
			impureTestOverrides,
			impureRestartTestKeyL,
		)
		require.Equal(t, uint32(10), value)
		require.NotZero(t, evaluations[impureTestKeyK])
		require.NotZero(t, evaluations[impureRestartTestKeyL])
	})

	t.Run("SameOutcome", func(t *testing.T) {
		// If the values describe the same outcome, evaluation
		// should continue, adopting the value that was kept. L is
		// being evaluated while this happens, and the root key is
		// evaluated afterwards. Both only depend on the outcome of
		// K, which is its value divided by ten. Results of both
		// should be keyed by the value that was kept, so that the
		// next build has nothing left to do.
		rt := newImpureRestartTest(t)
		rt.compareOutcomes = func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
			if own/10 == kept/10 {
				return model_evaluation.OutcomeSame, nil
			}
			return model_evaluation.OutcomeDifferent, nil
		}
		newFunctions := func(valueOfK uint32, duringK func(), waitForL func() bool) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
			functions := rt.newFunctions(t, valueOfK, duringK, waitForL)
			computeL := functions[impureRestartTestKeyL]
			functions[impureRestartTestKeyL] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				l, ok := computeL(get)
				return l / 100, ok
			}
			functions[impureRestartTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				l, okL := get(impureRestartTestKeyL)
				k, okK := get(impureTestKeyK)
				return 1000*l + k/10, okL && okK
			}
			return functions
		}
		value, _ := rt.build(
			ctx,
			t,
			newFunctions(11, func() { rt.buildOther(ctx, t, 12) }, newCountIncreased(t, "same_outcome")),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		require.Equal(t, uint32(1001), value)
		require.Equal(t, 1, rt.attempts)

		buildCounting := func(valueOfK uint32) (int, int) {
			h := newCacheTestHarnessWithStorage(rt.storage)
			resolvedBefore := rt.storage.resolvedTagsCount
			tagsBefore := maps.Clone(rt.storage.tags)
			value, evaluations := h.build(ctx, t, newFunctions(valueOfK, func() {}, func() bool { return true }), impureTestOverrides, impureRestartTestKeyRoot)
			require.Equal(t, uint32(1001), value)
			require.Empty(t, evaluations)
			written := 0
			for keyHash, reference := range rt.storage.tags {
				if referenceBefore, ok := tagsBefore[keyHash]; !ok || referenceBefore != reference {
					written++
				}
			}
			return rt.storage.resolvedTagsCount - resolvedBefore, written
		}
		resolvedAfterRace, writtenAfterRace := buildCounting(13)
		resolvedNoop, writtenNoop := buildCounting(14)
		require.Equal(t, resolvedNoop, resolvedAfterRace)
		require.Equal(t, writtenNoop, writtenAfterRace)
	})

	// Let values of at least 100 describe failures.
	compareFailures := func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
		if own < 100 && kept >= 100 {
			return model_evaluation.OutcomeKeptFailure, nil
		}
		return model_evaluation.OutcomeDifferent, nil
	}

	t.Run("KeptFailure", func(t *testing.T) {
		// If this build obtained a successful outcome, while
		// storage kept a failure, evaluation should continue
		// using its own value. Subsequent builds still obtain
		// the failure.
		rt := newImpureRestartTest(t)
		rt.compareOutcomes = compareFailures
		value, _ := rt.build(
			ctx,
			t,
			rt.newFunctions(t, 1, func() { rt.buildOther(ctx, t, 101) }, newCountIncreased(t, "kept_failure")),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		require.Equal(t, impureTestRootValue(1), value)
		require.Equal(t, 1, rt.attempts)

		value, evaluations := newCacheTestHarnessWithStorage(rt.storage).build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(101), value)
		require.Zero(t, evaluations[impureTestKeyK])
	})

	t.Run("KeptSuccess", func(t *testing.T) {
		// In the opposite case evaluation should be restarted, so
		// that it uses the successful outcome.
		rt := newImpureRestartTest(t)
		rt.compareOutcomes = compareFailures
		value, _ := rt.build(
			ctx,
			t,
			rt.newFunctions(t, 101, func() { rt.buildOther(ctx, t, 2) }, rt.supersedeDuringL(ctx, t)),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		require.Equal(t, impureTestRootValue(2), value)
		require.Equal(t, 2, rt.attempts)
	})

	t.Run("KeptFailureAndDifferentOutcome", func(t *testing.T) {
		// If evaluation is restarted because of the value of
		// another key, it should not pick up the failure either.
		const keyK2 = impureTestKeyK + 1
		rt := newImpureRestartTest(t)
		rt.compareOutcomes = compareFailures
		keptFailure := newCountIncreased(t, "kept_failure")
		var attemptsEvaluatingK []int
		evaluatingK := make(chan struct{})
		functions := rt.newFunctions(
			t,
			/* valueOfK = */ 1,
			func() {
				if attemptsEvaluatingK = append(attemptsEvaluatingK, rt.attempts); len(attemptsEvaluatingK) == 1 {
					close(evaluatingK)
				}
				rt.buildOther(ctx, t, 101)
			},
			func() bool {
				return rt.attempts > 1 || (keptFailure() && model_evaluation.IsSupersededForTesting(rt.recursiveComputer))
			},
		)
		newK2 := func(value uint32, during func()) func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return func(get func(uint32) (uint32, bool)) (uint32, bool) {
				_, ok := get(impureTestKeyY)
				if ok {
					during()
				}
				return value, ok
			}
		}
		functions[keyK2] = newK2(3, func() {
			// Ensure that K is evaluated before evaluation is
			// superseded.
			select {
			case <-evaluatingK:
			case <-time.After(10 * time.Second):
				t.Error("K was not evaluated")
			}
			otherFunctions := newImpureTestFunctions(101)
			otherFunctions[keyK2] = newK2(4, func() {})
			if _, _, err := newCacheTestHarnessWithStorage(rt.storage).tryBuild(ctx, otherFunctions, impureTestOverrides, keyK2); err != nil {
				t.Errorf("Other build failed: %s", err)
			}
		})
		computeL := functions[impureRestartTestKeyL]
		functions[impureRestartTestKeyL] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			// Only wait for storage if both values are known.
			if _, ok := get(keyK2); !ok {
				get(impureTestKeyK)
				return 0, false
			}
			return computeL(get)
		}
		functions[impureRestartTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			l, okL := get(impureRestartTestKeyL)
			k2, okK2 := get(keyK2)
			return 1000*l + k2, okL && okK2
		}
		value, _ := rt.build(ctx, t, functions, impureTestOverrides, impureRestartTestKeyRoot)
		require.Equal(t, uint32(1000*10*1+4), value)
		require.Equal(t, 2, rt.attempts)
		require.Equal(t, []int{1}, attemptsEvaluatingK)
	})

	t.Run("Rejected", func(t *testing.T) {
		// If storage doesn't accept the value of K, evaluation
		// should continue using it.
		rt := newImpureRestartTest(t)
		rt.storage.rejectResults = true
		value, _ := rt.build(
			ctx,
			t,
			rt.newFunctions(t, 1, func() {}, newCountIncreased(t, "rejected")),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		require.Equal(t, impureTestRootValue(1), value)
		require.Equal(t, 1, rt.attempts)
	})

	t.Run("NoKeysEvaluating", func(t *testing.T) {
		// Storage reports which value of K it kept while no keys
		// are being evaluated.
		rt := newImpureRestartTest(t)
		evaluatedK := false
		rt.newQueues = func() model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata] {
			return &pausingTestQueues{
				queue: model_evaluation.NewRecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata](),
				pause: func(ctx context.Context, recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
					for evaluatedK && rt.attempts == 1 && ctx.Err() == nil && !model_evaluation.IsSupersededForTesting(recursiveComputer) {
						time.Sleep(time.Millisecond)
					}
				},
			}
		}
		value, _ := rt.build(
			ctx,
			t,
			rt.newFunctions(t, 1, func() {
				rt.buildOther(ctx, t, 2)
				evaluatedK = true
			}, func() bool { return true }),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		require.Equal(t, impureTestRootValue(2), value)
		require.Equal(t, 2, rt.attempts)
	})

	t.Run("DependencyFailure", func(t *testing.T) {
		// Failures of keys that were not requested should not
		// prevent the evaluation from being restarted, as they
		// may be caused by the value that was superseded.
		rt := newImpureRestartTest(t)
		rt.getFailure = func(key uint32) error {
			if key == impureRestartTestKeyL && rt.attempts == 1 {
				return status.Error(codes.Internal, "Compiler crashed")
			}
			return nil
		}
		value, _ := rt.build(
			ctx,
			t,
			rt.newFunctions(t, 1, func() { rt.buildOther(ctx, t, 2) }, rt.supersedeDuringL(ctx, t)),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		require.Equal(t, impureTestRootValue(2), value)
		require.Equal(t, 2, rt.attempts)
	})

	t.Run("AfterCompletion", func(t *testing.T) {
		// If the evaluation is superseded after all requested
		// keys have been evaluated, there is no point in
		// restarting it. Storage only reports which value of K it
		// kept once uploading is being stopped. Uploads of L and
		// the root key are held until then.
		rt := newImpureRestartTest(t)
		reportWhenStopping := func(report func()) {
			recursiveComputer := rt.recursiveComputer
			go func() {
				for !model_evaluation.IsStoppingUploadsForTesting(recursiveComputer) {
					time.Sleep(time.Millisecond)
				}
				report()
			}()
		}
		differentOutcome := newCountIncreased(t, "different_outcome")
		value, _ := rt.build(
			ctx,
			t,
			rt.newFunctions(t, 1, func() {
				rt.buildOther(ctx, t, 2)
				rt.storage.setReportResult(reportWhenStopping)
			}, func() bool { return true }),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		require.Equal(t, impureTestRootValue(1), value)
		require.Equal(t, 1, rt.attempts)
		require.True(t, differentOutcome())
	})

	// Perform a build in which every attempt loses against another
	// build, by evicting the value that was kept before every attempt.
	repeatedLosses := func(t *testing.T, rt *impureRestartTest, attemptsWithLoss int, getOtherValue func() uint32) uint32 {
		startAttempt := rt.startAttempt
		var differentOutcome func() bool
		rt.startAttempt = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			startAttempt(recursiveComputer)
			rt.storage.evictTags()
			differentOutcome = newCountIncreased(t, "different_outcome")
		}
		value, _ := rt.build(
			ctx,
			t,
			rt.newFunctions(
				t,
				1,
				func() {
					if rt.attempts <= attemptsWithLoss {
						rt.buildOther(ctx, t, getOtherValue())
					}
				},
				func() bool {
					return rt.attempts > attemptsWithLoss || differentOutcome()
				},
			),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		return value
	}

	t.Run("RepeatedLosses", func(t *testing.T) {
		// By default the number of restarts is not limited.
		rt := newImpureRestartTest(t)
		require.Equal(t, impureTestRootValue(1), repeatedLosses(t, rt, 5, func() uint32 { return uint32(10 + rt.attempts) }))
		require.Equal(t, 6, rt.attempts)
	})

	t.Run("MaximumRestarts", func(t *testing.T) {
		rt := newImpureRestartTest(t)
		rt.maximumRestarts = 2
		require.Equal(t, impureTestRootValue(1), repeatedLosses(t, rt, 5, func() uint32 { return uint32(10 + rt.attempts) }))
		require.Equal(t, 3, rt.attempts)
	})

	t.Run("SameValueTwice", func(t *testing.T) {
		// If a restarted evaluation is unable to obtain the value
		// that was kept, restarting once more doesn't help.
		rt := newImpureRestartTest(t)
		require.Equal(t, impureTestRootValue(1), repeatedLosses(t, rt, 5, func() uint32 { return 2 }))
		require.Equal(t, 2, rt.attempts)
	})

	t.Run("ComparisonFailure", func(t *testing.T) {
		// If outcomes can't be compared, evaluation should
		// continue using its own value.
		rt := newImpureRestartTest(t)
		rt.compareOutcomes = func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
			return model_evaluation.OutcomeDifferent, status.Error(codes.Unavailable, "Storage offline")
		}
		value, _ := rt.build(
			ctx,
			t,
			rt.newFunctions(t, 1, func() { rt.buildOther(ctx, t, 2) }, newCountIncreased(t, "comparison_failed")),
			impureTestOverrides,
			impureRestartTestKeyRoot,
		)
		require.Equal(t, impureTestRootValue(1), value)
		require.Equal(t, 1, rt.attempts)
	})
}
