package evaluation_test

import (
	"context"
	"crypto/sha256"
	"maps"
	"slices"
	"sync/atomic"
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

// Keys of the graph used by the tests of lookups by footprints. Key 1 is
// the root of a module whose source the client uploads, whose files
// are the bits of the value of overridden key 100. Key 2 is a
// directory containing file 4, keys 3 and 5 are files. Overridden key
// 101 is read by the root of repository 10, which contains path 11.
// Overridden key 102 is read by the root of the graph, causing it to be
// computed again whenever it changes.
const (
	footprintLookupTestKeySourceBits  = 100
	footprintLookupTestKeyRepository  = 101
	footprintLookupTestKeyRootTrigger = 102
)

var footprintLookupTestDependencies = map[uint32][]uint32{
	footprintTestKeyReadsOverridden1: {footprintLookupTestKeyRepository},
	footprintTestKeyFootprintLeaf:    {3, footprintTestKeyRepositoryPath},
	30:                               {2, 4, 3},
	31:                               {30, 3},
	32:                               {4, 3, 5},
	footprintTestKeyImpure1:          {3},
	41:                               {footprintTestKeyImpure1},
}

// footprintLookupTestFunctions returns the functions of the graph used
// by the tests of lookups by footprints. The root of the graph obtains
// the value of impure key 40 before the values of the other keys, and
// reports both its value and that of key 41.
func footprintLookupTestFunctions(observe func(v40, v41 uint32)) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for key, dependencies := range footprintLookupTestDependencies {
		functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum, allOK := key, true
			for _, dependency := range dependencies {
				v, ok := get(dependency)
				sum += v
				allOK = allOK && ok
			}
			return sum, allOK
		}
	}
	functions[footprintTestKeyModuleRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return get(footprintLookupTestKeySourceBits)
	}
	files := map[uint32]uint32{2: 1<<2 | 1<<4, 3: 1 << 3, 4: 1 << 4, 5: 1 << 5}
	for key, bits := range files {
		parent, _, _ := footprintTestNarrowedFrom(key)
		functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(parent)
			return v&bits | key<<20, ok
		}
	}
	functions[footprintTestKeyRepositoryRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return get(footprintTestKeyReadsOverridden1)
	}
	functions[footprintTestKeyRepositoryPath] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		v, ok := get(footprintTestKeyRepositoryRoot)
		return v + footprintTestKeyRepositoryPath, ok
	}
	functions[footprintTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		trigger, okTrigger := get(footprintLookupTestKeyRootTrigger)
		v40, ok40 := get(footprintTestKeyImpure1)
		if !okTrigger || !ok40 {
			return 0, false
		}
		sum, allOK := trigger+v40, true
		var v41 uint32
		for _, dependency := range []uint32{footprintTestKeyFootprintLeaf, 31, 32, 41} {
			v, ok := get(dependency)
			sum += v
			allOK = allOK && ok
			if dependency == 41 {
				v41 = v
			}
		}
		if allOK && observe != nil {
			observe(v40, v41)
		}
		return sum, allOK
	}
	return functions
}

func TestRecursiveComputerFootprintLookups(t *testing.T) {
	ctx := context.Background()
	footprintLimits := model_evaluation.FootprintLimits{
		MaximumSourceKeys:  2,
		MaximumValueLeaves: 3,
		MaximumImpureKeys:  2,
	}
	newHarness := func(t *testing.T, storage *cacheTestStorage, footprintLimits model_evaluation.FootprintLimits) *cacheTestHarness {
		h := newCacheTestHarnessWithStorage(storage)
		h.footprintLimits = footprintLimits
		h.narrowedFrom = footprintTestNarrowedFrom
		h.isFootprintLeaf = func(key uint32) bool { return key == footprintTestKeyFootprintLeaf }
		h.isImpure = func(key uint32) bool { return key == footprintTestKeyImpure1 }
		h.hoistedKeys = []uint32{footprintTestKeyFootprintLeaf, 30, 31, 32, 41}
		return h
	}
	allFiles := uint32(1<<2 | 1<<3 | 1<<4 | 1<<5)
	overrides := func(sourceBits, repository, trigger uint32) map[uint32]uint32 {
		return map[uint32]uint32{
			footprintLookupTestKeySourceBits:  sourceBits,
			footprintLookupTestKeyRepository:  repository,
			footprintLookupTestKeyRootTrigger: trigger,
		}
	}
	// buildBoth performs the same build with and without footprints,
	// against separate storage, and checks that the values of the
	// root key are the same.
	type harnesses struct{ withFootprints, without *cacheTestHarness }
	newHarnesses := func(t *testing.T) harnesses {
		hs := harnesses{
			withFootprints: newHarness(t, newCacheTestStorage(), footprintLimits),
			without:        newHarness(t, newCacheTestStorage(), model_evaluation.FootprintLimits{}),
		}
		hs.without.build(ctx, t, footprintLookupTestFunctions(nil), overrides(allFiles, 1, 1), footprintTestKeyRoot)
		hs.withFootprints.build(ctx, t, footprintLookupTestFunctions(nil), overrides(allFiles, 1, 1), footprintTestKeyRoot)
		return hs
	}
	buildBoth := func(t *testing.T, hs harnesses, o map[uint32]uint32) map[uint32]int {
		expectedValue, _ := hs.without.build(ctx, t, footprintLookupTestFunctions(nil), o, footprintTestKeyRoot)
		value, evaluations := hs.withFootprints.build(ctx, t, footprintLookupTestFunctions(nil), o, footprintTestKeyRoot)
		require.Equal(t, expectedValue, value)
		return evaluations
	}

	t.Run("Hit", func(t *testing.T) {
		// Changing file 5 leaves the footprints of keys that
		// don't read it the same. Their graphlets are obtained
		// by their footprints, without computing them or
		// anything below them. The source keys of these
		// footprints are narrowed from the root of the module.
		hs := newHarnesses(t)
		pinnedState := func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			// Key 30 is a hoisted dependency of the graphlet
			// of key 31, whose footprint determines its value.
			// It is obtained through its own footprint hit,
			// without comparing its footprint.
			ks, err := rc.GetOrCreateKeyState(cacheTestKey(30))
			require.NoError(t, err)
			_, _, hasOwnFootprint := rc.GetFootprintForTesting(ks, false)
			require.False(t, hasOwnFootprint)
			require.True(t, rc.IsValueLeafForTesting(ks))
		}
		hs.withFootprints.inspect = pinnedState
		storage := hs.withFootprints.storage
		readObjectsCounts := maps.Clone(storage.readObjectsCounts)
		evaluations := buildBoth(t, hs, overrides(allFiles&^(1<<5), 1, 2))
		readObjectsCountsAfterBuild := maps.Clone(storage.readObjectsCounts)
		for _, key := range []uint32{footprintTestKeyFootprintLeaf, 30, 31, 41, 4} {
			require.Equal(t, 0, evaluations[key], "Key %d", key)
		}
		for _, key := range []uint32{2, 3, 5, 32} {
			require.NotZero(t, evaluations[key], "Key %d", key)
		}

		// The graphlet written above the hits, that of the root,
		// has the tags it would have without footprints, so that
		// a build without footprints obtains it.
		_, evaluations = newHarness(t, storage, model_evaluation.FootprintLimits{}).build(ctx, t, footprintLookupTestFunctions(nil), overrides(allFiles&^(1<<5), 1, 2), footprintTestKeyRoot)
		require.Equal(t, 0, evaluations[footprintTestKeyRoot])

		// The footprints of keys 20 and 41 have the same source
		// keys, whose list is read once.
		var entries [2]model_evaluation.FootprintEntryForTesting
		for i, key := range []uint32{footprintTestKeyFootprintLeaf, 41} {
			ks, err := hs.withFootprints.recursiveComputer.GetOrCreateKeyState(cacheTestKey(key))
			require.NoError(t, err)
			var ok bool
			entries[i], ok, err = hs.withFootprints.recursiveComputer.GetFootprintEntryForTesting(ctx, ks)
			require.NoError(t, err)
			require.True(t, ok)
		}
		require.Equal(t, entries[0].SourceKeysReference, entries[1].SourceKeysReference)
		require.Equal(t, 1, readObjectsCountsAfterBuild[entries[0].SourceKeysReference]-readObjectsCounts[entries[0].SourceKeysReference])
	})

	t.Run("SourceKeyDiffers", func(t *testing.T) {
		// Changing file 3 changes the footprints of all keys
		// reading it. They are computed again.
		hs := newHarnesses(t)
		evaluations := buildBoth(t, hs, overrides(allFiles&^(1<<3), 1, 2))
		for _, key := range []uint32{footprintTestKeyFootprintLeaf, 30, 31, 32, 41} {
			require.NotZero(t, evaluations[key], "Key %d", key)
		}
	})

	t.Run("ValueLeafDiffers", func(t *testing.T) {
		// Changing the repository changes the value leaf in
		// the footprint of key 20, which is computed again.
		// Other keys are obtained by their footprints.
		hs := newHarnesses(t)
		evaluations := buildBoth(t, hs, overrides(allFiles, 2, 2))
		require.NotZero(t, evaluations[footprintTestKeyFootprintLeaf])
		for _, key := range []uint32{30, 31, 32, 41} {
			require.Equal(t, 0, evaluations[key], "Key %d", key)
		}
	})

	t.Run("TagsOnSourceKeyDiffers", func(t *testing.T) {
		// A key whose source keys differ continues as it would
		// without footprints, without requesting its value
		// leaves. Source keys that are narrowed are computed
		// without a lookup. The build therefore resolves no more
		// tags than one without footprints.
		hs := newHarnesses(t)
		resolvedWithout := hs.without.storage.resolvedTagsCount
		resolvedWith := hs.withFootprints.storage.resolvedTagsCount
		buildBoth(t, hs, overrides(allFiles&^(1<<3), 1, 2))
		require.LessOrEqual(t, hs.withFootprints.storage.resolvedTagsCount-resolvedWith, hs.without.storage.resolvedTagsCount-resolvedWithout)
	})

	t.Run("OverriddenHoistedDependency", func(t *testing.T) {
		// Key 30 is overridden with the value it had when the
		// graphlet of key 31 was written. The footprint of key
		// 31 and the value of key 30 are the same, but the keys
		// that are overridden differ from the ones that the
		// footprint hit names. The hit is not used, and key 31
		// is looked up as it would be without footprints.
		o := overrides(allFiles, 1, 2)
		functions := footprintLookupTestFunctions(nil)
		var get func(key uint32) (uint32, bool)
		get = func(key uint32) (uint32, bool) {
			if v, ok := o[key]; ok {
				return v, true
			}
			return functions[key](get)
		}
		o[30], _ = get(30)

		hs := newHarnesses(t)
		hs.withFootprints.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ks, err := rc.GetOrCreateKeyState(cacheTestKey(31))
			require.NoError(t, err)
			_, _, hasOwnFootprint := rc.GetFootprintForTesting(ks, false)
			require.False(t, hasOwnFootprint)
		}
		buildBoth(t, hs, o)
	})

	t.Run("ListedClaim", func(t *testing.T) {
		// The footprint hit of key 41 lists the claim of impure
		// key 40. Taking the hit resolves no claim tag: the build
		// resolves the claim tag of key 40 as often as one
		// without footprints, in which only the lookup of key 40
		// itself does. Neither key is computed.
		functions := footprintLookupTestFunctions(nil)
		functions[footprintTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum, allOK := uint32(0), true
			for _, dependency := range []uint32{footprintLookupTestKeyRootTrigger, footprintTestKeyFootprintLeaf, 31, 32, 41} {
				v, ok := get(dependency)
				sum += v
				allOK = allOK && ok
			}
			return sum, allOK
		}
		var values [2]uint32
		var resolvedClaimTagsCounts [2]int32
		for i, limits := range []model_evaluation.FootprintLimits{{}, footprintLimits} {
			storage := newCacheTestStorage()
			var claimTagKeyHashes [][sha256.Size]byte
			storage.onClaimTag = func(keyHash [sha256.Size]byte, reference object.LocalReference) {
				claimTagKeyHashes = append(claimTagKeyHashes, keyHash)
			}
			h := newHarness(t, storage, limits)
			h.build(ctx, t, functions, overrides(allFiles, 1, 1), footprintTestKeyRoot)
			require.NotEmpty(t, claimTagKeyHashes)
			storage.onClaimTag = nil
			var resolvedClaimTagsCount atomic.Int32
			storage.onResolveTag = func(keyHash [sha256.Size]byte) error {
				if slices.Contains(claimTagKeyHashes, keyHash) {
					resolvedClaimTagsCount.Add(1)
				}
				return nil
			}
			var evaluations map[uint32]int
			values[i], evaluations = h.build(ctx, t, functions, overrides(allFiles, 1, 2), footprintTestKeyRoot)
			require.Equal(t, 0, evaluations[41])
			require.Equal(t, 0, evaluations[footprintTestKeyImpure1])
			resolvedClaimTagsCounts[i] = resolvedClaimTagsCount.Load()
		}
		require.Equal(t, values[0], values[1])
		require.Equal(t, resolvedClaimTagsCounts[0], resolvedClaimTagsCounts[1])
	})

	t.Run("SecondAttempt", func(t *testing.T) {
		// The second attempt of a build binds impure keys to the
		// claims that storage keeps, instead of to the ones that
		// graphlets list. Footprint hits are taken in it as in
		// the first attempt, as long as the claims they list are
		// the ones that storage keeps.
		hs := newHarnesses(t)
		hs.withFootprints.verifyListedClaims = true
		evaluations := buildBoth(t, hs, overrides(allFiles&^(1<<5), 1, 2))
		for _, key := range []uint32{footprintTestKeyFootprintLeaf, 30, 31, 41} {
			require.Equal(t, 0, evaluations[key], "Key %d", key)
		}
		require.Equal(t, 0, evaluations[footprintTestKeyImpure1])
	})

	t.Run("ClaimWithOtherIdentity", func(t *testing.T) {
		// If storage no longer holds the claim of impure key
		// 40, and the build computes another value for it, the
		// claim that the footprint hit of key 41 lists has
		// another identity than the one the build is bound to.
		// The hit is not used, and key 41 is computed again
		// with the value the build has for key 40. The listed
		// claim is compared without resolving the claim tag.
		storage := newCacheTestStorage()
		var claimTagKeyHashes [][sha256.Size]byte
		storage.onClaimTag = func(keyHash [sha256.Size]byte, reference object.LocalReference) {
			claimTagKeyHashes = append(claimTagKeyHashes, keyHash)
		}
		h := newHarness(t, storage, footprintLimits)
		h.build(ctx, t, footprintLookupTestFunctions(nil), overrides(allFiles, 1, 1), footprintTestKeyRoot)
		storage.lock.Lock()
		for _, keyHash := range claimTagKeyHashes {
			delete(storage.tags, keyHash)
			delete(storage.claimTimestamps, keyHash)
		}
		storage.lock.Unlock()
		storage.onClaimTag = nil
		var resolvedClaimTagsCount atomic.Int32
		storage.onResolveTag = func(keyHash [sha256.Size]byte) error {
			if slices.Contains(claimTagKeyHashes, keyHash) {
				resolvedClaimTagsCount.Add(1)
			}
			return nil
		}

		var observed40, observed41 uint32
		functions := footprintLookupTestFunctions(func(v40, v41 uint32) {
			observed40, observed41 = v40, v41
		})
		computeImpure := functions[footprintTestKeyImpure1]
		functions[footprintTestKeyImpure1] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := computeImpure(get)
			return v + 1000, ok
		}
		_, evaluations := h.build(ctx, t, functions, overrides(allFiles, 1, 2), footprintTestKeyRoot)
		require.Equal(t, observed40+41, observed41)
		require.Equal(t, 1, evaluations[footprintTestKeyImpure1])
		require.Equal(t, 1, evaluations[41])
		// Only the lookup of key 40 itself resolves its claim
		// tag.
		require.Equal(t, int32(1), resolvedClaimTagsCount.Load())
	})

	t.Run("ImpureKeyBelowValueLeaf", func(t *testing.T) {
		// Key 46 nests footprint leaf 44, which nests impure key
		// 40. The impure keys below key 46, down to its value
		// leaves, are therefore none, while its graphlet lists
		// key 40. A footprint hit on key 46 has the graphlet's
		// list as its impure keys, so that the graphlet of the
		// root, which nests key 46, lists key 40 as well.
		dependencies := map[uint32][]uint32{
			footprintTestKeyImpure1: {3},
			44:                      {footprintTestKeyImpure1, 3},
			47:                      {4, 5},
			46:                      {44, 47},
			51:                      {4, 5},
			52:                      {2, 3},
			50:                      {51, 52},
		}
		functions := footprintLookupTestFunctions(nil)
		for key, keyDependencies := range dependencies {
			functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				sum, allOK := key, true
				for _, dependency := range keyDependencies {
					v, ok := get(dependency)
					sum += v
					allOK = allOK && ok
				}
				return sum, allOK
			}
		}
		functions[footprintTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum, allOK := uint32(0), true
			for _, dependency := range []uint32{footprintLookupTestKeyRootTrigger, 46, 50} {
				v, ok := get(dependency)
				sum += v
				allOK = allOK && ok
			}
			return sum, allOK
		}
		h := newHarness(t, newCacheTestStorage(), footprintLimits)
		h.isFootprintLeaf = func(key uint32) bool { return key == 44 }
		h.hoistedKeys = nil
		// The second build obtains the value of key 46, and
		// writes its graphlet with its entry, as the root was
		// computed again. The third obtains key 46 by its
		// footprint.
		for trigger := uint32(1); trigger <= 2; trigger++ {
			h.build(ctx, t, functions, overrides(allFiles, 1, trigger), footprintTestKeyRoot)
		}
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ks, err := rc.GetOrCreateKeyState(cacheTestKey(46))
			require.NoError(t, err)
			impureKeysBelow, ok := rc.GetImpureKeysBelowForTesting(ks)
			require.True(t, ok)
			require.Empty(t, impureKeysBelow)
			require.Equal(t, footprintTestKeyReferences(footprintTestKeyImpure1), rc.GetImpureKeysForTesting(ks))

			ks, err = rc.GetOrCreateKeyState(cacheTestKey(footprintTestKeyRoot))
			require.NoError(t, err)
			require.Contains(t, rc.GetImpureKeysForTesting(ks), cacheTestKeyReference(footprintTestKeyImpure1))
		}
		_, evaluations := h.build(ctx, t, functions, overrides(allFiles, 1, 3), footprintTestKeyRoot)
		require.Equal(t, 0, evaluations[46])
		require.Equal(t, 0, evaluations[44])
		require.Equal(t, 1, evaluations[footprintTestKeyRoot])
	})

	t.Run("NoOp", func(t *testing.T) {
		// A build without changes looks up the keys of the
		// result as it would without footprints, resolving the
		// same tags and reading the same objects.
		storageWithFootprints, storageWithout := newCacheTestStorage(), newCacheTestStorage()
		hWithFootprints := newHarness(t, storageWithFootprints, footprintLimits)
		hWithout := newHarness(t, storageWithout, model_evaluation.FootprintLimits{})
		for _, h := range []*cacheTestHarness{hWithFootprints, hWithout} {
			// The second build writes the graphlet of the
			// requested key, which the first one only wrote
			// the value of.
			h.requestedKeys = []uint32{footprintTestKeyRoot}
			for range 2 {
				h.build(ctx, t, footprintLookupTestFunctions(nil), overrides(allFiles, 1, 1), footprintTestKeyRoot)
			}
		}
		// The number of tags resolved, objects read, and objects
		// and tags written.
		type counts struct{ resolvedTags, readObjects, writtenObjects, tags int }
		getCounts := func(storage *cacheTestStorage) counts {
			c := counts{
				resolvedTags: storage.resolvedTagsCount,
				tags:         len(storage.tags),
			}
			for _, count := range storage.readObjectsCounts {
				c.readObjects += count
			}
			for _, count := range storage.capturedObjectsCounts {
				c.writtenObjects += count
			}
			return c
		}
		var noOpCounts [2]counts
		for i, h := range []*cacheTestHarness{hWithFootprints, hWithout} {
			before := getCounts(h.storage)

			_, evaluations := h.build(ctx, t, footprintLookupTestFunctions(nil), overrides(allFiles, 1, 1), footprintTestKeyRoot)
			require.Equal(t, 0, evaluations[footprintTestKeyRoot])
			after := getCounts(h.storage)
			noOpCounts[i] = counts{
				resolvedTags:   after.resolvedTags - before.resolvedTags,
				readObjects:    after.readObjects - before.readObjects,
				writtenObjects: after.writtenObjects - before.writtenObjects,
				tags:           after.tags - before.tags,
			}
		}
		// The harness requests the root through a key that is new
		// in every build, which writes its value and graphlet.
		// With footprints its graphlet has an entry, for which a
		// FootprintHit object and the list of its value leaf are
		// written. Nothing else differs.
		require.Equal(t, noOpCounts[1].resolvedTags, noOpCounts[0].resolvedTags)
		require.Equal(t, noOpCounts[1].readObjects, noOpCounts[0].readObjects)
		require.Equal(t, noOpCounts[1].tags, noOpCounts[0].tags)
		require.Equal(t, noOpCounts[1].writtenObjects+2, noOpCounts[0].writtenObjects)
	})
}
