package evaluation_test

import (
	"context"
	"crypto/sha256"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// Tests of the principles of fanout-design-review.md §5 that involve
// fan-out: what is stored does not depend on how a build is scheduled.

// newFanOutPrinciplesHarness creates a test harness using the frontier
// of the fan-out tests and a fixed probe key, so that builds performed
// against different storage write the same tags.
func newFanOutPrinciplesHarness(t *testing.T, storage *cacheTestStorage) *cacheTestHarness {
	h := newCacheTestHarnessWithStorage(storage)
	h.frontier = fanOutTestFrontier
	h.probeName = "probe"
	return h
}

// takeUpdatedTags returns the tags that were written since the last
// call.
func (h *cacheTestHarness) takeUpdatedTags() map[[sha256.Size]byte]struct{} {
	writes := len(h.storage.getWrites())
	updatedTags := h.getWrittenTagsSince(h.takenWrites)
	h.takenWrites = writes
	return updatedTags
}

// TestFanOutStoredTagsEdit (P3) checks that entries depend on content
// when most lookups yield hits: after a cold build, an edit that changes
// one unit of the "low" tier writes the same tags and content results
// with a single builder and with fan-out. The edit writes exactly the
// content results that a cold build of the new inputs has and one of
// the old inputs does not have, so units that did not change write
// nothing. Every unit that did not change, but is visited, costs two
// resolves (its list of keys in the cut and its deep entry), and no
// writes.
func TestFanOutStoredTagsEdit(t *testing.T) {
	ctx := context.Background()
	before := map[uint32]uint32{1: 1, 2: 2}
	after := map[uint32]uint32{1: 1, 2: 3}

	type editOutcome struct {
		written  map[[sha256.Size]byte]storedLookupResult
		resolves int
		writes   int
	}
	edit := func(t *testing.T, extraUnits int, router model_evaluation.FanOutRouter) editOutcome {
		functions := fanOutEditGraph(extraUnits)
		h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
		h.build(ctx, t, functions, before, fanOutEditR)
		h.takeUpdatedTags()
		resolves, writes := h.storage.tagResolves, len(h.storage.getWrites())
		if router == nil {
			h.build(ctx, t, functions, after, fanOutEditR)
		} else {
			h.fanOutBuild(ctx, t, functions, after, fanOutEditR, router, 2, 64)
		}
		return editOutcome{
			written:  h.getStoredLookupResults(ctx, t, h.takeUpdatedTags()),
			resolves: h.storage.tagResolves - resolves,
			writes:   len(h.storage.getWrites()) - writes,
		}
	}
	coldContentResults := func(t *testing.T, overrides map[uint32]uint32) map[[sha256.Size]byte]storedLookupResult {
		h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
		h.build(ctx, t, fanOutEditGraph(0), overrides, fanOutEditR)
		results := h.getStoredLookupResults(ctx, t, nil)
		for keyHash, result := range results {
			if !result.isContentResult() {
				delete(results, keyHash)
			}
		}
		return results
	}

	single := edit(t, 0, nil)
	t.Run("Force", func(t *testing.T) {
		requireIdenticalStoredLookupResults(t, single.written, edit(t, 0, forceRouter()).written, "edit, force against single builder")
	})

	t.Run("WritesOnlyWhatChanged", func(t *testing.T) {
		coldBefore, coldAfter := coldContentResults(t, before), coldContentResults(t, after)
		expected := map[[sha256.Size]byte]storedLookupResult{}
		for keyHash, result := range coldAfter {
			if _, ok := coldBefore[keyHash]; !ok {
				expected[keyHash] = result
			}
		}
		requireIdenticalStoredLookupResults(t, expected, single.written, "edit against content results new to a cold build")
		require.Equal(t, len(expected), single.writes)
	})

	t.Run("VisitedUnitsCostTwoResolves", func(t *testing.T) {
		const extraUnits = 4
		withExtraUnits := edit(t, extraUnits, nil)
		t.Logf("edit: %d resolves and %d writes; with %d more unchanged units: %d resolves and %d writes", single.resolves, single.writes, extraUnits, withExtraUnits.resolves, withExtraUnits.writes)
		require.Equal(t, 2*extraUnits, withExtraUnits.resolves-single.resolves)
		require.Equal(t, single.writes, withExtraUnits.writes)
	})
}

// TestFanOutStoredTagsModes (P2) checks that a single builder, collapsed
// mode and force store the same tags and content results.
func TestFanOutStoredTagsModes(t *testing.T) {
	ctx := context.Background()
	functions, overrides, root := fanOutIdentityGraph()

	hSingle := newFanOutPrinciplesHarness(t, newCacheTestStorage())
	hSingle.build(ctx, t, functions, overrides, root)
	expected := hSingle.getStoredLookupResults(ctx, t, nil)

	for _, mode := range []struct {
		name   string
		router func() model_evaluation.FanOutRouter
	}{
		{"Collapsed", func() model_evaluation.FanOutRouter { return model_evaluation.NewEscalatingFanOutRouter(2) }},
		{"Force", forceRouter},
	} {
		t.Run(mode.name, func(t *testing.T) {
			h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
			h.fanOutBuild(ctx, t, functions, overrides, root, mode.router(), 2, 64)
			requireIdenticalStoredLookupResults(t, expected, h.getStoredLookupResults(ctx, t, nil), "%s against single builder", mode.name)
		})
	}
}

// TestFanOutStoredTagsNoWholeInputEntries (P4) checks that the only
// entries keyed by the values of all overridden keys are the
// whole-build entries of keys of the "top" tier (D1). Deep entries for
// the empty stop set are the only ones without a list of keys in the
// cut.
func TestFanOutStoredTagsNoWholeInputEntries(t *testing.T) {
	ctx := context.Background()
	functions, overrides, root := fanOutIdentityGraph()
	h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
	h.build(ctx, t, functions, overrides, root)

	deepEntries, wholeBuildEntries := 0, 0
	for _, result := range h.getStoredLookupResults(ctx, t, nil) {
		if result.kind != int(model_evaluation_cache_pb.LookupResult_HitDeep_case) {
			continue
		}
		deepEntries++
		lookupResult, ok := h.readLookupResult(ctx, t, result.reference)
		require.True(t, ok)
		if !lookupResult.Message.GetHitDeep().GetCutKeysLookupResultReference().IsSet() {
			wholeBuildEntries++
		}
	}
	t.Logf("%d deep entries, of which %d for the empty stop set", deepEntries, wholeBuildEntries)
	// The root is the only key of the "top" tier.
	require.Equal(t, 1, wholeBuildEntries)
}

// TestFanOutStoredTagsRequestedKeys (P5) checks that a unit requested
// directly by a task stores the same tags and content results as a unit
// that a build reaches as a dependency (D3).
func TestFanOutStoredTagsRequestedKeys(t *testing.T) {
	ctx := context.Background()
	functions := fanOutEditGraph(0)
	overrides := map[uint32]uint32{1: 1, 2: 2}

	hDependency := newFanOutPrinciplesHarness(t, newCacheTestStorage())
	hDependency.build(ctx, t, functions, overrides, fanOutEditR)
	expected := hDependency.getStoredLookupResults(ctx, t, nil)

	// Request H directly, through the path of the executor for
	// tasks. Units it depends on are evaluated by the same task.
	h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
	runner := &model_evaluation.InProcessFanOutBatchRunner[object.LocalReference, model_core.ReferenceMetadata]{
		NewRecursiveComputer: func() (*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata], error) {
			rc, queues := h.newRecursiveComputer(t, &cacheTestComputer{functions: functions, evaluations: map[uint32]int{}}, overrides)
			return rc, queues, nil
		},
		UploadConcurrency: 2,
	}
	localKeys := map[object.LocalReference]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]{}
	for _, key := range []uint32{fanOutEditL1, fanOutEditL2} {
		localKeys[cacheTestKeyReference(key)] = cacheTestKey(key)
	}
	result, err := runner.RunBatch(ctx, model_evaluation.FanOutBatch[object.LocalReference]{
		Keys:      []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]{cacheTestKey(fanOutEditH)},
		LocalKeys: localKeys,
	})
	require.NoError(t, err)
	require.Empty(t, result.NeededKeys)
	require.NoError(t, result.Failure)

	actual := h.getStoredLookupResults(ctx, t, nil)
	require.NotEmpty(t, actual)
	for keyHash, actualResult := range actual {
		expectedResult, ok := expected[keyHash]
		require.True(t, ok, "Requesting a unit stores a tag that reaching it as a dependency does not")
		if expectedResult.isContentResult() {
			require.Equal(t, expectedResult, actualResult)
		}
	}
	t.Logf("unit requested directly: %d tags, all stored identically when reached as a dependency", len(actual))
}

// TestFanOutDelegatedLookup (P10) checks that delegated units are found
// without relying on any particular entry existing (D1, D5). In each
// case, a build by a single builder and a build with every unit
// delegated start from copies of the same storage, and must write the
// same tags and content results.
func TestFanOutDelegatedLookup(t *testing.T) {
	ctx := context.Background()
	before := map[uint32]uint32{1: 1, 2: 2}

	// compare performs the first build, and the second build with a
	// single builder and with fan-out. It returns the coordinator's
	// statistics of the latter.
	compare := func(t *testing.T, functionsBefore, functionsAfter map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), after map[uint32]uint32, prepare func(h *cacheTestHarness)) model_evaluation.FanOutCoordinatorStatistics {
		hBefore := newFanOutPrinciplesHarness(t, newCacheTestStorage())
		if functionsBefore != nil {
			hBefore.build(ctx, t, functionsBefore, before, fanOutEditR)
		}
		if prepare != nil {
			prepare(hBefore)
		}

		hSingle := newFanOutPrinciplesHarness(t, hBefore.storage.clone())
		valueSingle, _ := hSingle.build(ctx, t, functionsAfter, after, fanOutEditR)
		hForce := newFanOutPrinciplesHarness(t, hBefore.storage.clone())
		outcome := hForce.fanOutBuild(ctx, t, functionsAfter, after, fanOutEditR, forceRouter(), 2, 64)
		require.Equal(t, valueSingle, outcome.value)
		requireIdenticalStoredLookupResults(
			t,
			hSingle.getStoredLookupResults(ctx, t, hSingle.takeUpdatedTags()),
			hForce.getStoredLookupResults(ctx, t, hForce.takeUpdatedTags()),
			"force against single builder",
		)
		return outcome.statistics
	}

	t.Run("StaleCutKeys", func(t *testing.T) {
		// H depends on L2 only while override 1 is odd. After
		// override 1 changes, the list of keys in the cut of H
		// still names L2, which a delegated lookup of H
		// evaluates before missing.
		functions := fanOutEditGraph(0)
		functions[fanOutEditH] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v1, ok1 := get(1)
			vM, okM := get(fanOutEditM)
			v := 100 + vM
			if v1%2 == 1 {
				vL2, okL2 := get(fanOutEditL2)
				v += vL2
				okM = okM && okL2
			}
			return v, ok1 && okM
		}
		compare(t, functions, functions, map[uint32]uint32{1: 2, 2: 2}, nil)
	})

	t.Run("WithoutVariableDependencies", func(t *testing.T) {
		// C is a unit whose value is constant. It has no deep
		// entries, but its value is stored in its initial
		// entry, which a delegated lookup uses.
		const keyC = cacheTestDeepFrontierKeyBase + 50
		functions := fanOutEditGraph(0)
		functions[keyC] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return 7, true
		}
		root := functions[fanOutEditR]
		functions[fanOutEditR] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := root(get)
			vC, okC := get(keyC)
			return v + vC, ok && okC
		}
		compare(t, nil, functions, before, nil)
		compare(t, functions, functions, map[uint32]uint32{1: 1, 2: 3}, nil)
	})

	t.Run("CutKeysUnavailable", func(t *testing.T) {
		// The objects containing the lists of keys in cuts have
		// been removed, as if their leases expired, so that no
		// deep entry can be looked up. Delegated units then
		// wait, and are evaluated by tasks.
		functions := fanOutEditGraph(0)
		compare(t, functions, functions, map[uint32]uint32{1: 1, 2: 3}, func(h *cacheTestHarness) {
			removed := 0
			for _, result := range h.getStoredLookupResults(ctx, t, nil) {
				if result.kind == int(model_evaluation_cache_pb.LookupResult_DeepCutKeys_case) {
					h.storage.lock.Lock()
					delete(h.storage.objects, result.reference)
					h.storage.lock.Unlock()
					removed++
				}
			}
			require.NotZero(t, removed)
		})
	})

	t.Run("SourceUnit", func(t *testing.T) {
		// S is a unit of the "source" tier, which has no deep
		// entries. It is not delegated, so the coordinator
		// creates tasks only for the five other units.
		const keyS = cacheTestSourceKeyBase + 1
		functions := fanOutEditGraph(0)
		functions[keyS] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(1)
			return v + 5, ok
		}
		functions[fanOutEditL1] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(keyS)
			return v + 10, ok
		}
		statistics := compare(t, nil, functions, before, nil)
		require.Equal(t, uint64(5), statistics.Tasks)
	})
}
