package evaluation_test

import (
	"context"
	"fmt"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_tag "bonanza.build/pkg/model/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

const cacheTestNeverCachedKeyType = "google.protobuf.BytesValue"

func newCacheTestNeverCachedKeyTypes(t *testing.T, placement model_evaluation.NeverCachedPlacement) *model_evaluation.NeverCachedKeyTypes {
	neverCached, err := model_evaluation.NewNeverCachedKeyTypes(
		[]string{cacheTestNeverCachedKeyType},
		map[string]string{"google.protobuf.UInt64Value": "executes commands"},
		placement,
	)
	require.NoError(t, err)
	return neverCached
}

// neverCachedTestGraph returns a graph in which keys that are never
// cached (N*) and keys that are cached (C*) alternate:
//
//	R -> C2 -> N3 -> C1 -> N1 -> A
//	R -> N2 -> {N1, B}
//	C2 -> {N1, C1}
//
// A and B are overridden.
func neverCachedTestGraph() (map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), uint32, uint32, []uint32, []uint32) {
	const keyA, keyB = 1, 2
	const keyC1, keyC2, keyR = 10, 11, 12
	keyN1 := uint32(cacheTestNeverCachedKeyBase + 1)
	keyN2 := uint32(cacheTestNeverCachedKeyBase + 2)
	keyN3 := uint32(cacheTestNeverCachedKeyBase + 3)
	sum := func(keys ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			total, allOK := uint32(len(keys)), true
			for _, key := range keys {
				v, ok := get(key)
				total = total*31 + v
				allOK = allOK && ok
			}
			return total, allOK
		}
	}
	return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyN1: sum(keyA),
			keyC1: sum(keyN1),
			keyN3: sum(keyC1),
			keyN2: sum(keyN1, keyB),
			keyC2: sum(keyN3, keyN1, keyC1),
			keyR:  sum(keyC2, keyN2),
		}, keyR, keyA,
		[]uint32{keyN1, keyN2, keyN3},
		[]uint32{keyC1, keyC2, keyR}
}

func isNeverCachedTestKey(key uint32) bool {
	return key >= cacheTestNeverCachedKeyBase
}

var neverCachedTestPlacements = []model_evaluation.NeverCachedPlacement{
	model_evaluation.NeverCachedHoisted,
	model_evaluation.NeverCachedNested,
}

var neverCachedTestResultTagModes = []model_tag.ResultTagMode{
	model_tag.ResultTagModeMutable,
	model_tag.ResultTagModeResult,
}

// TestNeverCachedKeyTypesRefusesImpureFunctions checks that functions
// that are not pure (e.g., ones executing commands) cannot be declared
// never cached, as recomputing them may yield different values.
func TestNeverCachedKeyTypesRefusesImpureFunctions(t *testing.T) {
	_, err := model_evaluation.NewNeverCachedKeyTypes(
		[]string{"bonanza.model.analysis.Target.Key", "bonanza.model.analysis.RawActionResult.Key"},
		map[string]string{"bonanza.model.analysis.RawActionResult.Key": "executes commands"},
		model_evaluation.NeverCachedNested,
	)
	require.EqualError(t, err, "key type bonanza.model.analysis.RawActionResult.Key cannot be never cached, as its function is not pure: executes commands")

	// Without a placement, nothing is never cached, and tag keys
	// remain identical to the ones of builders without this
	// feature.
	neverCached, err := model_evaluation.NewNeverCachedKeyTypes([]string{"bonanza.model.analysis.Target.Key"}, nil, model_evaluation.NeverCachedDisabled)
	require.NoError(t, err)
	require.Nil(t, neverCached)
	require.Nil(t, neverCached.GetHash())

	// The placement is part of the hash, so that builders using
	// different placements don't share cache entries.
	hoisted := newCacheTestNeverCachedKeyTypes(t, model_evaluation.NeverCachedHoisted)
	nested := newCacheTestNeverCachedKeyTypes(t, model_evaluation.NeverCachedNested)
	require.NotEqual(t, hoisted.GetHash(), nested.GetHash())

	// Keys that are never cached cannot be part of the frontier.
	require.Panics(t, func() {
		bothFrontier, err := model_evaluation.NewNeverCachedKeyTypes([]string{"google.protobuf.Int64Value"}, nil, model_evaluation.NeverCachedHoisted)
		require.NoError(t, err)
		h := newCacheTestHarness(t)
		h.frontier = cacheTestFrontier
		h.neverCached = bothFrontier
		h.newRecursiveComputer(t, &cacheTestComputer{}, nil)
	})
}

// TestRecursiveComputerNeverCachedDeterminism builds a graph with all
// keys cached, and records the references of all values. It then
// builds the same graph with keys that are never cached, both from
// scratch and against a warm cache, and requires that every value
// that is recomputed has an identical reference.
func TestRecursiveComputerNeverCachedDeterminism(t *testing.T) {
	ctx := context.Background()
	functions, keyR, keyA, neverCachedKeys, _ := neverCachedTestGraph()
	overrides := map[uint32]uint32{keyA: 3, 2: 5}

	buildAndRecord := func(h *cacheTestHarness) (uint32, map[uint32]int, map[object.LocalReference]object.LocalReference) {
		var references map[object.LocalReference]object.LocalReference
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			var err error
			references, err = model_evaluation.ValueReferencesForTesting(ctx, rc)
			require.NoError(t, err)
		}
		value, evaluations := h.build(ctx, t, functions, overrides, keyR)
		return value, evaluations, references
	}

	// Use the same probe key in every build, so that its value is
	// compared as well.
	hBaseline := newCacheTestHarness(t)
	hBaseline.probeName = "probe"
	expectedValue, _, expectedReferences := buildAndRecord(hBaseline)
	require.Len(t, expectedReferences, len(functions)+1)

	for _, resultTagMode := range neverCachedTestResultTagModes {
		for _, placement := range neverCachedTestPlacements {
			t.Run(fmt.Sprintf("%d/%s", resultTagMode, placement), func(t *testing.T) {
				h := newCacheTestHarness(t)
				h.probeName = "probe"
				h.resultTagMode = resultTagMode
				h.neverCached = newCacheTestNeverCachedKeyTypes(t, placement)
				for _, build := range []string{"cold", "warm"} {
					value, evaluations, references := buildAndRecord(h)
					if build == "cold" {
						// In the warm build, the probe is
						// obtained from the cache as well.
						require.Equal(t, expectedValue, value, build)
					}
					for keyReference, reference := range references {
						expectedReference, ok := expectedReferences[keyReference]
						require.True(t, ok, build)
						require.Equal(t, expectedReference, reference, build)
					}
					if build == "cold" {
						require.Len(t, references, len(expectedReferences))
						for _, key := range neverCachedKeys {
							require.NotZero(t, evaluations[key], "key %d", key)
						}
					}
				}

				// No tags are written for keys that are never
				// cached.
				rc, _ := h.newRecursiveComputer(t, &cacheTestComputer{}, overrides)
				for _, key := range neverCachedKeys {
					_, err := rc.GetOrCreateKeyState(cacheTestKey(key))
					require.NoError(t, err)
					tagKeyHash, ok := model_evaluation.InitialLookupTagKeyHashForTesting(rc, cacheTestKeyReference(key))
					require.True(t, ok)
					h.storage.lock.Lock()
					_, found := h.storage.tags[tagKeyHash]
					h.storage.lock.Unlock()
					require.False(t, found, "key %d", key)
				}
			})
		}
	}
}

// TestRecursiveComputerNeverCachedMixedChain lets two fresh builders
// share one storage. The second builder must obtain every key that is
// cached from the cache. Only keys that are never cached may be
// recomputed, and with nested placement, not even those.
func TestRecursiveComputerNeverCachedMixedChain(t *testing.T) {
	ctx := context.Background()
	functions, keyR, keyA, _, _ := neverCachedTestGraph()
	overrides := map[uint32]uint32{keyA: 3, 2: 5}

	for _, resultTagMode := range neverCachedTestResultTagModes {
		for _, placement := range neverCachedTestPlacements {
			t.Run(fmt.Sprintf("%d/%s", resultTagMode, placement), func(t *testing.T) {
				h1 := newCacheTestHarness(t)
				h1.resultTagMode = resultTagMode
				h1.neverCached = newCacheTestNeverCachedKeyTypes(t, placement)
				value1, evaluations1 := h1.build(ctx, t, functions, overrides, keyR)
				require.Len(t, evaluations1, len(functions))

				h2 := newCacheTestHarnessWithStorage(h1.storage)
				h2.probeName = "second"
				h2.resultTagMode = resultTagMode
				h2.neverCached = newCacheTestNeverCachedKeyTypes(t, placement)
				value2, evaluations2 := h2.build(ctx, t, functions, overrides, keyR)
				require.Equal(t, value1, value2)
				for key := range evaluations2 {
					require.True(t, isNeverCachedTestKey(key), "key %d of a type that is cached was recomputed", key)
				}
				if placement == model_evaluation.NeverCachedNested {
					require.Empty(t, evaluations2)
				}
			})
		}
	}
}

// TestRecursiveComputerNeverCachedInvalidation checks that changing an
// input of a key that is never cached invalidates the cache entries of
// the keys that are cached above it.
func TestRecursiveComputerNeverCachedInvalidation(t *testing.T) {
	ctx := context.Background()
	functions, keyR, keyA, _, cachedKeys := neverCachedTestGraph()

	for _, resultTagMode := range neverCachedTestResultTagModes {
		for _, placement := range neverCachedTestPlacements {
			t.Run(fmt.Sprintf("%d/%s", resultTagMode, placement), func(t *testing.T) {
				// Expected values, computed without a cache.
				expected := func(a uint32) uint32 {
					value, _ := newCacheTestHarness(t).build(ctx, t, functions, map[uint32]uint32{keyA: a, 2: 5}, keyR)
					return value
				}
				value3, value4 := expected(3), expected(4)
				require.NotEqual(t, value3, value4)

				h := newCacheTestHarness(t)
				h.resultTagMode = resultTagMode
				h.neverCached = newCacheTestNeverCachedKeyTypes(t, placement)
				value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyA: 3, 2: 5}, keyR)
				require.Equal(t, value3, value)

				// A only reaches the keys that are cached
				// through N1. All of them are evaluated again.
				value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 4, 2: 5}, keyR)
				require.Equal(t, value4, value)
				for _, key := range cachedKeys {
					require.NotZero(t, evaluations[key], "key %d", key)
				}

				// Going back obtains everything from the cache.
				value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyA: 3, 2: 5}, keyR)
				require.Equal(t, value3, value)
				for _, key := range cachedKeys {
					require.Zero(t, evaluations[key], "key %d", key)
				}
			})
		}
	}
}
