package evaluation_test

import (
	"context"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// Keys of the graph used by the tests of footprints.
const (
	// Key for which an override is provided, like the build
	// specification.
	footprintTestKeyOverridden = 100
	// The root of a module whose source the client uploads, and
	// paths in it. Key 4 is narrowed from key 2, and the other ones
	// from key 1.
	footprintTestKeyModuleRoot = 1
	// Keys that read the overridden key directly.
	footprintTestKeyReadsOverridden1, footprintTestKeyReadsOverridden2 = 200, 201
	// The root of a repository that is fetched, and a path in it.
	footprintTestKeyRepositoryRoot, footprintTestKeyRepositoryPath = 10, 11
	// A key that summarizes the contents of a directory.
	footprintTestKeyFootprintLeaf = 20
	// Impure keys.
	footprintTestKeyImpure1, footprintTestKeyImpure2 = 40, 42
	// A footprint leaf reading an impure key.
	footprintTestKeyImpureFootprintLeaf = 44
	// The root of the graph.
	footprintTestKeyRoot = 99
)

// footprintTestDependencies lists the dependencies of the keys of the
// graph used by the tests of footprints that are not tree keys.
var footprintTestDependencies = map[uint32][]uint32{
	footprintTestKeyReadsOverridden1:    {footprintTestKeyOverridden},
	footprintTestKeyReadsOverridden2:    {footprintTestKeyOverridden},
	footprintTestKeyFootprintLeaf:       {3, footprintTestKeyRepositoryPath},
	30:                                  {2, 4, 3},
	32:                                  {4, 3, 5},
	33:                                  {footprintTestKeyFootprintLeaf, footprintTestKeyRepositoryPath, footprintTestKeyReadsOverridden1, footprintTestKeyReadsOverridden2},
	34:                                  {33},
	footprintTestKeyImpure1:             {3},
	41:                                  {footprintTestKeyImpure1},
	footprintTestKeyImpure2:             {3},
	43:                                  {footprintTestKeyImpure1, footprintTestKeyImpure2},
	footprintTestKeyImpureFootprintLeaf: {footprintTestKeyImpure1, 3},
	45:                                  {footprintTestKeyImpureFootprintLeaf},
	footprintTestKeyRoot:                {30, 32, 34, 41, 43, 45},
}

// footprintTestNarrowedFrom returns whether a key of the graph used by
// the tests of footprints is a tree key, and if so, from which key it
// is narrowed.
func footprintTestNarrowedFrom(key uint32) (uint32, bool, bool) {
	switch key {
	case footprintTestKeyModuleRoot, footprintTestKeyRepositoryRoot:
		return 0, false, true
	case 2, 3, 5, 6:
		return footprintTestKeyModuleRoot, true, true
	case 4:
		return 2, true, true
	case footprintTestKeyRepositoryPath:
		return footprintTestKeyRepositoryRoot, true, true
	default:
		return 0, false, false
	}
}

// footprintTestFunctions returns the functions of the graph used by the
// tests of footprints. If extraFile is set, key 32 also reads key 6.
func footprintTestFunctions(extraFile bool) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	getAll := func(get func(uint32) (uint32, bool), dependencies []uint32) (uint32, bool) {
		sum, allOK := uint32(0), true
		for _, dependency := range dependencies {
			v, ok := get(dependency)
			sum += v
			allOK = allOK && ok
		}
		return sum, allOK
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for key, dependencies := range footprintTestDependencies {
		if key == 32 && extraFile {
			dependencies = append(dependencies, 6)
		}
		functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := getAll(get, dependencies)
			return v + key, ok
		}
	}
	functions[footprintTestKeyModuleRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return get(footprintTestKeyOverridden)
	}
	functions[footprintTestKeyRepositoryRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return get(footprintTestKeyReadsOverridden1)
	}
	for _, key := range []uint32{2, 3, 4, 5, 6, footprintTestKeyRepositoryPath} {
		parent, _, _ := footprintTestNarrowedFrom(key)
		functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(parent)
			return v*10 + key, ok
		}
	}
	return functions
}

func newFootprintTestHarness(t *testing.T, footprintLimits model_evaluation.FootprintLimits) *cacheTestHarness {
	h := newCacheTestHarness(t)
	h.footprintLimits = footprintLimits
	h.narrowedFrom = footprintTestNarrowedFrom
	h.isFootprintLeaf = func(key uint32) bool {
		return key == footprintTestKeyFootprintLeaf || key == footprintTestKeyImpureFootprintLeaf
	}
	h.isImpure = func(key uint32) bool {
		return key == footprintTestKeyImpure1 || key == footprintTestKeyImpure2
	}
	return h
}

// footprintTestKeyReferences returns the references of keys of tests.
func footprintTestKeyReferences(keys ...uint32) []object.LocalReference {
	references := []object.LocalReference{}
	for _, key := range keys {
		references = append(references, cacheTestKeyReference(key))
	}
	return references
}

func TestRecursiveComputerFootprints(t *testing.T) {
	ctx := context.Background()
	footprintLimits := model_evaluation.FootprintLimits{
		MaximumSourceKeys:  2,
		MaximumValueLeaves: 3,
		MaximumImpureKeys:  1,
	}
	overrides := map[uint32]uint32{footprintTestKeyOverridden: 7}

	// inspectBuild performs a build of the graph, and calls a
	// function to inspect the states of keys once all keys have
	// been evaluated.
	inspectBuild := func(t *testing.T, h *cacheTestHarness, extraFile bool, overrides map[uint32]uint32, inspect func(getKeyState func(key uint32) *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata])) {
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			inspect(func(key uint32) *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata] {
				ks, err := rc.GetOrCreateKeyState(cacheTestKey(key))
				require.NoError(t, err)
				return ks
			})
		}
		h.build(ctx, t, footprintTestFunctions(extraFile), overrides, footprintTestKeyRoot)
	}
	requireFootprint := func(t *testing.T, rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], ks *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata], inherited bool, sourceKeys, valueLeaves []uint32) {
		actualSourceKeys, actualValueLeaves, ok := rc.GetFootprintForTesting(ks, inherited)
		require.True(t, ok)
		require.ElementsMatch(t, footprintTestKeyReferences(sourceKeys...), actualSourceKeys)
		require.ElementsMatch(t, footprintTestKeyReferences(valueLeaves...), actualValueLeaves)
	}
	requireNoFootprint := func(t *testing.T, rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], ks *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata], inherited bool) {
		_, _, ok := rc.GetFootprintForTesting(ks, inherited)
		require.False(t, ok)
	}

	t.Run("Rules", func(t *testing.T) {
		h := newFootprintTestHarness(t, footprintLimits)
		inspectBuild(t, h, false, overrides, func(getKeyState func(key uint32) *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]) {
			rc := h.recursiveComputer

			// A tree key that reads an overridden key is a
			// source key, and so are keys narrowed from
			// source keys.
			requireFootprint(t, rc, getKeyState(footprintTestKeyModuleRoot), false, []uint32{footprintTestKeyModuleRoot}, nil)
			requireFootprint(t, rc, getKeyState(4), false, []uint32{4}, nil)
			require.False(t, rc.IsValueLeafForTesting(getKeyState(4)))

			// A key that reads an overridden key directly is a
			// value leaf without a footprint of its own.
			ks := getKeyState(footprintTestKeyReadsOverridden1)
			require.True(t, rc.IsValueLeafForTesting(ks))
			requireNoFootprint(t, rc, ks, false)
			requireFootprint(t, rc, ks, true, nil, []uint32{footprintTestKeyReadsOverridden1})

			// The root of a repository that is fetched is a
			// value leaf, and a path in it counts as that root.
			ks = getKeyState(footprintTestKeyRepositoryRoot)
			require.True(t, rc.IsValueLeafForTesting(ks))
			requireFootprint(t, rc, ks, false, nil, []uint32{footprintTestKeyReadsOverridden1})
			requireFootprint(t, rc, ks, true, nil, []uint32{footprintTestKeyRepositoryRoot})
			requireFootprint(t, rc, getKeyState(footprintTestKeyRepositoryPath), true, nil, []uint32{footprintTestKeyRepositoryRoot})

			// A footprint leaf that reads a source key passes
			// itself upwards, and keeps its own footprint.
			ks = getKeyState(footprintTestKeyFootprintLeaf)
			require.True(t, rc.IsValueLeafForTesting(ks))
			requireFootprint(t, rc, ks, false, []uint32{3}, []uint32{footprintTestKeyRepositoryRoot})
			requireFootprint(t, rc, ks, true, nil, []uint32{footprintTestKeyFootprintLeaf})

			// Source keys narrowed from other source keys are
			// removed, and too many source keys are coarsened
			// to the keys they are narrowed from.
			requireFootprint(t, rc, getKeyState(30), false, []uint32{2, 3}, nil)
			requireFootprint(t, rc, getKeyState(32), false, []uint32{footprintTestKeyModuleRoot}, nil)

			// A key that reads too many value leaves has no
			// footprint, and neither have keys depending on it.
			requireNoFootprint(t, rc, getKeyState(33), false)
			requireNoFootprint(t, rc, getKeyState(34), false)
			requireNoFootprint(t, rc, getKeyState(34), true)

			// Impure keys below a key are those of its
			// dependencies, and its own claim. Keys that
			// have too many have none.
			impureKeys, ok := rc.GetImpureKeysBelowForTesting(getKeyState(41))
			require.True(t, ok)
			require.Equal(t, footprintTestKeyReferences(footprintTestKeyImpure1), impureKeys)
			_, ok = rc.GetImpureKeysBelowForTesting(getKeyState(43))
			require.False(t, ok)

			// Value leaves don't pass their impure keys
			// upwards.
			impureKeys, ok = rc.GetImpureKeysBelowForTesting(getKeyState(footprintTestKeyImpureFootprintLeaf))
			require.True(t, ok)
			require.Equal(t, footprintTestKeyReferences(footprintTestKeyImpure1), impureKeys)
			impureKeys, ok = rc.GetImpureKeysBelowForTesting(getKeyState(45))
			require.True(t, ok)
			require.Empty(t, impureKeys)
			requireFootprint(t, rc, getKeyState(45), false, nil, []uint32{footprintTestKeyImpureFootprintLeaf})
		})
	})

	t.Run("CoarseningAddedFile", func(t *testing.T) {
		// Coarsening is a function of the set of source keys.
		// Adding a file that is narrowed from the same key
		// yields the same footprint. The value of the
		// overridden key differs, so that key 32 is computed
		// again.
		h := newFootprintTestHarness(t, footprintLimits)
		for i, extraFile := range []bool{false, true} {
			inspectBuild(t, h, extraFile, map[uint32]uint32{footprintTestKeyOverridden: 7 + uint32(i)}, func(getKeyState func(key uint32) *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]) {
				requireFootprint(t, h.recursiveComputer, getKeyState(32), false, []uint32{footprintTestKeyModuleRoot}, nil)
			})
		}
	})

	t.Run("Disabled", func(t *testing.T) {
		// Without a maximum number of source keys, no value
		// state describes the role of keys in footprints.
		h := newFootprintTestHarness(t, model_evaluation.FootprintLimits{})
		inspectBuild(t, h, false, overrides, func(getKeyState func(key uint32) *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]) {
			for key := range footprintTestDependencies {
				require.False(t, h.recursiveComputer.HasKeyFootprintForTesting(getKeyState(key)))
			}
		})
	})
}

func TestRecursiveComputerFootprintKeys(t *testing.T) {
	// Key R requests keys A one at a time, each of which reads two
	// keys B that are shared with adjacent keys A. Keys B read
	// overridden key I directly, which makes them value leaves.
	// Keys A and B are lookups. Only keys B are part of
	// footprints, and the footprint of key R would have too many
	// value leaves.
	ctx := context.Background()
	const keyI, keyR, firstKeyA, firstKeyB, keysACount = 1, 1000, 2000, 3000, 40
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum := uint32(0)
			for keyA := uint32(firstKeyA); keyA < firstKeyA+keysACount; keyA++ {
				a, ok := get(keyA)
				if !ok {
					return 0, false
				}
				sum += a
			}
			return sum, true
		},
	}
	for i := uint32(0); i < keysACount; i++ {
		functions[firstKeyA+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			b1, ok1 := get(firstKeyB + i)
			b2, ok2 := get(firstKeyB + i + 1)
			return b1 + b2, ok1 && ok2
		}
	}
	for i := uint32(0); i <= keysACount; i++ {
		functions[firstKeyB+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(keyI)
			return v + i, ok
		}
	}
	newHarness := func(maximumResidentKeys uint64) *cacheTestHarness {
		h := newCacheTestHarness(t)
		h.isLookup = func(key uint32) bool { return key >= firstKeyA }
		h.maximumResidentKeys = maximumResidentKeys
		h.footprintLimits = model_evaluation.FootprintLimits{
			MaximumSourceKeys:  2,
			MaximumValueLeaves: 3,
			MaximumImpureKeys:  1,
		}
		return h
	}

	t.Run("Unbounded", func(t *testing.T) {
		// Without a bound on resident keys, all keys B remain
		// interned, and no other keys.
		h := newHarness(0)
		_, _, _, err := h.buildRestarting(ctx, t, functions, map[uint32]uint32{keyI: 10}, keyR)
		require.NoError(t, err)
		require.Equal(t, keysACount+1, h.recursiveComputer.GetFootprintKeysCountForTesting())
	})

	t.Run("Bounded", func(t *testing.T) {
		// With a bound, keys B, whose graphlets are written as
		// they are value leaves, are forgotten once uploaded if
		// no resident key refers to them, and so are the keys
		// of footprints.
		h := newHarness(4)
		_, _, _, err := h.buildRestarting(ctx, t, functions, map[uint32]uint32{keyI: 10}, keyR)
		require.NoError(t, err)
		require.Less(t, h.recursiveComputer.GetFootprintKeysCountForTesting(), keysACount/2)
	})
}

func TestRecursiveComputerFootprintEntries(t *testing.T) {
	ctx := context.Background()
	footprintLimits := model_evaluation.FootprintLimits{
		MaximumSourceKeys:  2,
		MaximumValueLeaves: 3,
		MaximumImpureKeys:  1,
	}
	overrides := map[uint32]uint32{footprintTestKeyOverridden: 7}
	getEntry := func(t *testing.T, h *cacheTestHarness, key uint32) (model_evaluation.FootprintEntryForTesting, bool) {
		ks, err := h.recursiveComputer.GetOrCreateKeyState(cacheTestKey(key))
		require.NoError(t, err)
		entry, ok, err := h.recursiveComputer.GetFootprintEntryForTesting(ctx, ks)
		require.NoError(t, err)
		return entry, ok
	}

	t.Run("WrittenWithGraphlet", func(t *testing.T) {
		// Keys whose graphlets are written store their footprint
		// in the initial lookup result of the graphlet. The
		// footprint hit lists the hoisted dependencies by
		// whether the footprint determines their values: key 3
		// is a source key of the footprint of key 30, while key
		// 1 is the directory containing its source keys.
		h := newFootprintTestHarness(t, footprintLimits)
		h.hoistedKeys = []uint32{footprintTestKeyModuleRoot, 3, 30}
		h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)

		entry, ok := getEntry(t, h, 30)
		require.True(t, ok)
		require.True(t, entry.GraphletIsWritten)
		require.ElementsMatch(t, footprintTestKeyReferences(2, 3), entry.SourceKeys)
		require.Empty(t, entry.ValueLeaves)
		require.Contains(t, entry.PinnedKeys, cacheTestKeyReference(3))
		require.Equal(t, footprintTestKeyReferences(footprintTestKeyModuleRoot), entry.UnpinnedKeys)
		require.Empty(t, entry.OverriddenKeys)

		// Source keys have no entry, as it would compare the
		// value of the key with itself.
		_, ok = getEntry(t, h, footprintTestKeyModuleRoot)
		require.False(t, ok)

		// Keys whose graphlets are not written have no entry.
		_, ok = getEntry(t, h, 32)
		require.False(t, ok)

		// A build without changes obtains the graphlets of the
		// keys, and writes no entries.
		h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)
		entryAgain, ok := getEntry(t, h, 30)
		require.True(t, ok)
		entry, _ = getEntry(t, h, 30)
		require.Equal(t, entry.HitReference, entryAgain.HitReference)
	})

	t.Run("ValueLeaves", func(t *testing.T) {
		// The graphlets of value leaves are written, so that
		// builds that compare footprints can look them up. A
		// value leaf of a lookup function writes its graphlet
		// and entry, and no value.
		h := newFootprintTestHarness(t, footprintLimits)
		h.isLookup = func(key uint32) bool { return key == footprintTestKeyFootprintLeaf }
		h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)

		entry, ok := getEntry(t, h, footprintTestKeyFootprintLeaf)
		require.True(t, ok)
		require.True(t, entry.GraphletIsWritten)
		require.Equal(t, footprintTestKeyReferences(3), entry.SourceKeys)
		require.Equal(t, footprintTestKeyReferences(footprintTestKeyRepositoryRoot), entry.ValueLeaves)
		ks, err := h.recursiveComputer.GetOrCreateKeyState(cacheTestKey(footprintTestKeyFootprintLeaf))
		require.NoError(t, err)
		hasValue, err := h.recursiveComputer.HasValueForTesting(ctx, ks)
		require.NoError(t, err)
		require.False(t, hasValue)

		entry, ok = getEntry(t, h, footprintTestKeyRepositoryRoot)
		require.True(t, ok)
		require.Equal(t, footprintTestKeyReferences(footprintTestKeyReadsOverridden1), entry.ValueLeaves)
	})

	t.Run("ImpureKeysBelow", func(t *testing.T) {
		// The footprint hit lists every impure key below the
		// key, down to its value leaves.
		h := newFootprintTestHarness(t, footprintLimits)
		h.hoistedKeys = []uint32{41}
		h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)

		entry, ok := getEntry(t, h, 41)
		require.True(t, ok)
		require.Equal(t, footprintTestKeyReferences(footprintTestKeyImpure1), entry.ImpureKeys)
		require.Equal(t, footprintTestKeyReferences(3), entry.SourceKeys)

		// Keys having more impure keys below them than
		// permitted have no entry.
		h.hoistedKeys = []uint32{43}
		h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)
		_, ok = getEntry(t, h, 43)
		require.False(t, ok)
	})

	t.Run("ColdBuildTags", func(t *testing.T) {
		// A cold build with footprints writes the tags of one
		// without them, and those of the graphlets of value
		// leaves and what they hoist.
		hWithFootprints := newFootprintTestHarness(t, footprintLimits)
		hWithout := newFootprintTestHarness(t, model_evaluation.FootprintLimits{})
		for _, h := range []*cacheTestHarness{hWithFootprints, hWithout} {
			h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)
		}
		for keyHash := range hWithout.storage.tags {
			require.Contains(t, hWithFootprints.storage.tags, keyHash)
		}
		require.Greater(t, len(hWithFootprints.storage.tags), len(hWithout.storage.tags))
		entry, ok := getEntry(t, hWithFootprints, footprintTestKeyRepositoryRoot)
		require.True(t, ok)
		require.True(t, entry.GraphletIsWritten)
	})

	t.Run("Disabled", func(t *testing.T) {
		h := newFootprintTestHarness(t, model_evaluation.FootprintLimits{})
		h.hoistedKeys = []uint32{30}
		h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)
		_, ok := getEntry(t, h, 30)
		require.False(t, ok)
	})
}

func TestRecursiveComputerFootprintRequests(t *testing.T) {
	ctx := context.Background()
	footprintLimits := model_evaluation.FootprintLimits{
		MaximumSourceKeys:  2,
		MaximumValueLeaves: 3,
		MaximumImpureKeys:  1,
	}
	overrides := map[uint32]uint32{footprintTestKeyOverridden: 7}

	t.Run("Narrowed", func(t *testing.T) {
		// A path narrowed from another path that is requested
		// without a lookup is computed without one, and so is
		// the path it is narrowed from. The root of the module
		// is looked up.
		h := newFootprintTestHarness(t, footprintLimits)
		h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)
		h.narrowedKeys = []uint32{4}
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ks, err := rc.GetOrCreateKeyState(cacheTestKey(4))
			require.NoError(t, err)
			require.False(t, rc.IsResultKeyForTesting(ks))
		}
		_, evaluations := h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)
		require.NotZero(t, evaluations[4])
		require.NotZero(t, evaluations[2])
		require.Zero(t, evaluations[footprintTestKeyModuleRoot])

		// The value is the one the key has when looked up.
		h.narrowedKeys = nil
		h.inspect = nil
		value, evaluations := h.build(ctx, t, footprintTestFunctions(false), overrides, 4)
		require.Equal(t, uint32((7*10+2)*10+4), value)
		require.Equal(t, 0, evaluations[4])
	})

	t.Run("KeysOfTheResult", func(t *testing.T) {
		// Keys requested by the client are keys of the result,
		// and so are the hoisted dependencies that their lookups
		// request.
		h := newFootprintTestHarness(t, footprintLimits)
		h.requestedKeys = []uint32{footprintTestKeyRoot}
		h.hoistedKeys = []uint32{30}
		h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			for _, key := range []uint32{footprintTestKeyRoot, 30} {
				require.True(t, rc.HasKeyStateForTesting(cacheTestKeyReference(key)), "Key %d", key)
				ks, err := rc.GetOrCreateKeyState(cacheTestKey(key))
				require.NoError(t, err)
				require.True(t, rc.IsResultKeyForTesting(ks), "Key %d", key)
			}
		}
		h.build(ctx, t, footprintTestFunctions(false), overrides, footprintTestKeyRoot)
	})
}
