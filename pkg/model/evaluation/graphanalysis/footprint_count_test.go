package graphanalysis_test

import (
	"testing"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/stretchr/testify/require"
)

// Types of keys in the tests, as references of
// KeyReferenceType_KEY_TYPE.
const (
	treeKeyType   = 9000
	otherKeyType  = 9001
	impureKeyType = 9002
)

var footprintCountKeyTypes = graphanalysis.FootprintKeyTypes{
	Tree:          map[uint64]struct{}{treeKeyType: {}},
	FootprintLeaf: map[uint64]struct{}{},
	Lookup:        map[uint64]struct{}{},
	Impure:        map[uint64]struct{}{impureKeyType: {}},
}

// newFootprintCountOutcomes returns the outcomes of a build of a graph
// in which key 1 is the source of a module whose root is key 10, from
// which files 11 and 12 are narrowed. Keys 20 and 21 read one file
// each, key 20 through impure key 23 if requested. Key 2 is the input
// of repository 40, which key 22 reads through key 41. Key 30 is
// requested.
func newFootprintCountOutcomes(sourceValue, repositoryValue uint64, withImpureKey bool) *graphanalysis.Outcomes {
	keys := map[graphanalysis.Key]graphanalysis.Outcome{}
	add := func(key graphanalysis.Key, keyType, value uint64, dependencies ...graphanalysis.Key) {
		keys[key] = graphanalysis.Outcome{
			KeyReferences:  []uint64{uint64(key), 1000 + uint64(key), keyType},
			ValueReference: value,
			Dependencies:   dependencies,
		}
	}
	add(1, otherKeyType, sourceValue)
	add(10, treeKeyType, 1000+sourceValue, 1)
	add(11, treeKeyType, 1100+sourceValue%10, 10)
	add(12, treeKeyType, 1200+sourceValue/10, 10)
	if withImpureKey {
		add(23, impureKeyType, 2300+sourceValue%10, 11)
		add(20, otherKeyType, 2000+sourceValue%10, 23)
	} else {
		add(20, otherKeyType, 2000+sourceValue%10, 11)
	}
	add(21, otherKeyType, 2100+sourceValue/10, 12)
	add(2, otherKeyType, repositoryValue)
	add(41, otherKeyType, 4100+repositoryValue, 2)
	add(40, treeKeyType, 4000+repositoryValue, 41)
	add(22, otherKeyType, 2200+repositoryValue, 40)
	add(30, otherKeyType, 3000+sourceValue*100+repositoryValue, 20, 21, 22)
	return &graphanalysis.Outcomes{
		KeyReferenceTypes: []model_evaluation_pb.KeyReferenceType{
			model_evaluation_pb.KeyReferenceType_KEY,
			model_evaluation_pb.KeyReferenceType_ERASED_KEY,
			model_evaluation_pb.KeyReferenceType_KEY_TYPE,
		},
		Keys: keys,
	}
}

func TestFootprintCounter(t *testing.T) {
	newOutcomes := func(sourceValue, repositoryValue uint64) *graphanalysis.Outcomes {
		return newFootprintCountOutcomes(sourceValue, repositoryValue, false)
	}
	// All graphlets are written, so that every key that has a
	// footprint has an entry.
	counter := graphanalysis.NewFootprintCounter(
		model_evaluation.NewHoistedKeys(nil),
		footprintCountKeyTypes,
		graphanalysis.FootprintCountParameters{
			MaximumSourceKeys:  2,
			MaximumValueLeaves: 4,
			MaximumImpureKeys:  4,
		},
	)

	// A cold build resolves the same tags with and without
	// footprints.
	without, with := counter.Count(newOutcomes(11, 1))
	require.Equal(t, without.TagResolves, with.TagResolves)
	require.Equal(t, without.Rounds, with.Rounds)
	require.Positive(t, with.TagsWritten)

	// Changing file 12 leaves the footprint of key 20 the same,
	// which is then obtained without looking up anything below it.
	// The footprint of key 21 differs on file 12, and the one of
	// key 22 is the same.
	without, with = counter.Count(newOutcomes(21, 1))
	require.Less(t, with.TagResolves, without.TagResolves)

	// A build without changes looks up the keys of the result, and
	// resolves the same tags in the same rounds.
	without, with = counter.Count(newOutcomes(21, 1))
	require.Equal(t, without.TagResolves, with.TagResolves)
	require.Equal(t, without.Rounds, with.Rounds)
	require.Zero(t, with.TagsWritten)

	// Changing the repository changes the value leaf of key 22.
	// Keys 20 and 21 are obtained by their footprints.
	without, with = counter.Count(newOutcomes(21, 2))
	require.Less(t, with.TagResolves, without.TagResolves)
}

func TestFootprintCounterColdBuild(t *testing.T) {
	// No graphlet is tall enough to be written without a reason.
	counter := graphanalysis.NewFootprintCounter(
		model_evaluation.NewHoistedKeys(nil),
		footprintCountKeyTypes,
		graphanalysis.FootprintCountParameters{
			MaximumSourceKeys:           2,
			MaximumValueLeaves:          4,
			MaximumImpureKeys:           4,
			MinimumCachedGraphletHeight: 100,
		},
	)

	// A cold build resolves the same tags with and without
	// footprints. With footprints, the graphlets of value leaves 40
	// and 41 are written, and their initial lookup results.
	without, with := counter.Count(newFootprintCountOutcomes(11, 1, false))
	require.Equal(t, without.TagResolves, with.TagResolves)
	require.Equal(t, without.Rounds, with.Rounds)
	require.Equal(t, without.ObjectReads, with.ObjectReads)
	require.Equal(t, without.TagsWritten+4, with.TagsWritten)
}

func TestFootprintCounterImpureKeys(t *testing.T) {
	// Key 20 reads file 11 through impure key 23. Without room for
	// any impure key below a footprint, key 20 has no entry, so it
	// is looked up as without footprints after file 12 changes.
	count := func(maximumImpureKeys int) graphanalysis.BuildCost {
		counter := graphanalysis.NewFootprintCounter(
			model_evaluation.NewHoistedKeys(nil),
			footprintCountKeyTypes,
			graphanalysis.FootprintCountParameters{
				MaximumSourceKeys:  2,
				MaximumValueLeaves: 4,
				MaximumImpureKeys:  maximumImpureKeys,
			},
		)
		counter.Count(newFootprintCountOutcomes(11, 1, true))
		_, with := counter.Count(newFootprintCountOutcomes(21, 1, true))
		return with
	}
	require.Greater(t, count(0).TagResolves, count(1).TagResolves)
}

func TestFootprintsPayOff(t *testing.T) {
	cost := func(tagResolves, tagsWritten, rounds int, bytesWritten int64) graphanalysis.BuildCost {
		return graphanalysis.BuildCost{
			TagResolves:  tagResolves,
			TagsWritten:  tagsWritten,
			Rounds:       rounds,
			BytesWritten: bytesWritten,
		}
	}
	// A cold build, followed by an edit.
	replays := func(cold, edit graphanalysis.BuildCost) []graphanalysis.FootprintReplay {
		return []graphanalysis.FootprintReplay{
			{WithoutFootprints: cost(100, 100, 10, 100000), WithFootprints: cold},
			{WithoutFootprints: cost(100, 10, 10, 10000), WithFootprints: edit},
		}
	}

	t.Run("PayOff", func(t *testing.T) {
		require.True(t, graphanalysis.FootprintsPayOff(replays(cost(100, 120, 10, 110000), cost(50, 10, 8, 10000))))
	})

	t.Run("SingleBuild", func(t *testing.T) {
		require.False(t, graphanalysis.FootprintsPayOff(replays(cost(100, 100, 10, 100000), cost(50, 10, 8, 10000))[:1]))
	})

	t.Run("MoreTagResolves", func(t *testing.T) {
		require.False(t, graphanalysis.FootprintsPayOff(replays(cost(100, 100, 10, 100000), cost(101, 10, 8, 10000))))
	})

	t.Run("MoreRounds", func(t *testing.T) {
		require.False(t, graphanalysis.FootprintsPayOff(replays(cost(100, 100, 10, 100000), cost(50, 10, 11, 10000))))
	})

	t.Run("TooManyTagsWritten", func(t *testing.T) {
		// 26 additional tags written against 50 tag resolves
		// saved.
		require.False(t, graphanalysis.FootprintsPayOff(replays(cost(100, 120, 10, 100000), cost(50, 16, 8, 10000))))
	})

	t.Run("TooManyBytesWritten", func(t *testing.T) {
		require.False(t, graphanalysis.FootprintsPayOff(replays(cost(100, 100, 10, 123000), cost(50, 10, 8, 10000))))
	})
}
