package buildersim_test

import (
	"math/rand/v2"
	"testing"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	"bonanza.build/pkg/model/evaluation/graphanalysis/buildersim"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/stretchr/testify/require"
)

func newOutcomes(keys map[graphanalysis.Key]graphanalysis.Outcome) *graphanalysis.Outcomes {
	for key, outcome := range keys {
		outcome.KeyReferences = []uint64{uint64(key)}
		keys[key] = outcome
	}
	return &graphanalysis.Outcomes{
		KeyReferenceTypes: []model_evaluation_pb.KeyReferenceType{
			model_evaluation_pb.KeyReferenceType_KEY,
		},
		Keys: keys,
	}
}

func newOutcome(value uint64, dependencies ...graphanalysis.Key) graphanalysis.Outcome {
	return graphanalysis.Outcome{
		ValueReference: value,
		Dependencies:   dependencies,
	}
}

// replaySequence replays a sequence of builds, starting with an empty
// cache, and returns the results of all builds.
func replaySequence(replayer *buildersim.Replayer, builds ...*buildersim.Build) []buildersim.Result {
	cache := &buildersim.Cache{}
	results := make([]buildersim.Result, 0, len(builds))
	for _, build := range builds {
		var result buildersim.Result
		result, cache = replayer.Replay(cache, build)
		results = append(results, result)
	}
	return results
}

func TestReplayer(t *testing.T) {
	// Keys 1 to 4 are inputs, and keys 5 to 8 each depend on one of
	// them. Keys 9 and 10 each depend on two of these, and key 11
	// on keys 9 and 10. As the graphlets of the dependencies of keys
	// 9, 10 and 11 have the same height, they are nested if no keys
	// are hoisted. Key 11 thus has a graphlet of height 2, from
	// which keys 1 to 4 are hoisted.
	newGraph := func(value1 uint64) *graphanalysis.Outcomes {
		return newOutcomes(map[graphanalysis.Key]graphanalysis.Outcome{
			1:  newOutcome(value1),
			2:  newOutcome(200),
			3:  newOutcome(300),
			4:  newOutcome(400),
			5:  newOutcome(500+value1, 1),
			6:  newOutcome(600, 2),
			7:  newOutcome(700, 3),
			8:  newOutcome(800, 4),
			9:  newOutcome(900+value1, 5, 6),
			10: newOutcome(1000, 7, 8),
			11: newOutcome(1100+value1, 9, 10),
		})
	}
	hoistNone := model_evaluation.NewHoistedKeys(nil)
	isKey10 := func(outcomes *graphanalysis.Outcomes, key graphanalysis.Key) bool { return key == 10 }
	newBuild := func(value1 uint64, hoistedKeys *model_evaluation.HoistedKeys) *buildersim.Build {
		return buildersim.NewBuild(newGraph(value1), hoistedKeys, isKey10)
	}

	t.Run("NoChanges", func(t *testing.T) {
		// Only the graphlet of key 11 is looked up. Its
		// initial lookup yields keys 1 to 4, after which the
		// subsequent lookup yields a hit.
		results := replaySequence(&buildersim.Replayer{}, newBuild(1, hoistNone), newBuild(1, hoistNone))
		require.Equal(t, buildersim.Result{
			Lookups:      1,
			Resolves:     2,
			Rounds:       2,
			GraphletHits: 1,
		}, results[1])
	})

	t.Run("ColdBuild", func(t *testing.T) {
		// All keys having dependencies are computed. Under the
		// abstract policy, all values and graphlets are written.
		results := replaySequence(&buildersim.Replayer{}, newBuild(1, hoistNone))
		require.Equal(t, buildersim.Result{
			Lookups:          7,
			Resolves:         14,
			Rounds:           6,
			Executed:         7,
			ValuesWritten:    7,
			GraphletsWritten: 7,
		}, results[0])

		// With a minimum height of 2, only the graphlet of key
		// 11 is written. Key 10 is a lookup, meaning that its
		// value is not written, and not looked up.
		results = replaySequence(&buildersim.Replayer{
			Policy: buildersim.CachePolicy{MinimumGraphletHeight: 2, Lookups: true},
		}, newBuild(1, hoistNone))
		require.Equal(t, buildersim.Result{
			Lookups:          7,
			Resolves:         13,
			Rounds:           6,
			Executed:         7,
			ExecutedLookups:  1,
			ValuesWritten:    6,
			GraphletsWritten: 1,
		}, results[0])
	})

	t.Run("WithoutHoistedKeys", func(t *testing.T) {
		// Without a set of hoisted keys, only values are looked
		// up. Lookups are computed, which requires the values of
		// their dependencies.
		results := replaySequence(&buildersim.Replayer{
			Policy: buildersim.CachePolicy{Lookups: true},
		}, newBuild(1, nil), newBuild(2, nil))
		require.Equal(t, buildersim.Result{
			Lookups:         6,
			Resolves:        12,
			Rounds:          6,
			ValueHits:       3,
			Executed:        4,
			ExecutedLookups: 1,
			ValuesWritten:   3,
		}, results[1])
	})

	t.Run("Feedback", func(t *testing.T) {
		// With a minimum height of 2, changing key 1 causes keys
		// 5 to 10 to be looked up individually, as the graphlet
		// of key 11 can't be reused, and those of the others
		// were never written.
		builds := []*buildersim.Build{newBuild(1, hoistNone), newBuild(2, hoistNone), newBuild(3, hoistNone)}
		withoutFeedback := replaySequence(&buildersim.Replayer{
			Policy: buildersim.CachePolicy{MinimumGraphletHeight: 2},
		}, builds...)
		require.Equal(t, buildersim.Result{
			Lookups:          7,
			Resolves:         22,
			Rounds:           10,
			CertainMisses:    6,
			ValueHits:        4,
			Executed:         3,
			ValuesWritten:    3,
			GraphletsWritten: 1,
		}, withoutFeedback[1])
		require.Equal(t, withoutFeedback[1], withoutFeedback[2])

		// With the feedback mechanism, the graphlets of keys 9
		// and 10 are written, as they are direct dependencies
		// of key 11. When key 1 changes once more, the graphlet
		// of key 10 can be reused, meaning that keys 7 and 8
		// no longer need to be looked up. The graphlet of key 9
		// can't be reused, causing the graphlets of keys 5 and 6
		// to be written as well. Looking it up takes two more
		// rounds.
		withFeedback := replaySequence(&buildersim.Replayer{
			Policy: buildersim.CachePolicy{MinimumGraphletHeight: 2, Feedback: true},
		}, builds...)
		require.Equal(t, buildersim.Result{
			Lookups:                  7,
			Resolves:                 22,
			Rounds:                   10,
			CertainMisses:            6,
			ValueHits:                4,
			Executed:                 3,
			ValuesWritten:            3,
			GraphletsWritten:         3,
			FeedbackGraphletsWritten: 2,
		}, withFeedback[1])
		require.Equal(t, buildersim.Result{
			Lookups:                  5,
			Resolves:                 16,
			Rounds:                   11,
			CertainMisses:            2,
			GraphletHits:             1,
			ValueHits:                1,
			Executed:                 3,
			ValuesWritten:            3,
			GraphletsWritten:         4,
			FeedbackGraphletsWritten: 3,
		}, withFeedback[2])
	})
}

// TestReplayerAbstractPolicy checks that under the abstract policy the
// number of lookups is the same as the one computed by
// graphanalysis.BuildReplayer, on random graphs.
func TestReplayerAbstractPolicy(t *testing.T) {
	for seed := uint64(0); seed < 50; seed++ {
		rng := rand.New(rand.NewPCG(seed, 0))
		const keysCount = 200
		oldKeys := map[graphanalysis.Key]graphanalysis.Outcome{}
		newKeys := map[graphanalysis.Key]graphanalysis.Outcome{}
		var hoisted []uint64
		for i := graphanalysis.Key(1); i <= keysCount; i++ {
			var dependencies []graphanalysis.Key
			if i > 20 {
				for range rng.IntN(4) + 1 {
					dependencies = append(dependencies, graphanalysis.Key(rng.IntN(int(i)-1)+1))
				}
			}
			oldValue := uint64(i)
			newValue := oldValue
			if len(dependencies) == 0 {
				if rng.IntN(10) == 0 {
					newValue++
				}
			} else {
				for _, dependency := range dependencies {
					if newKeys[dependency].ValueReference != oldKeys[dependency].ValueReference && rng.IntN(3) > 0 {
						newValue++
						break
					}
				}
			}
			oldKeys[i] = newOutcome(oldValue, dependencies...)
			newKeys[i] = newOutcome(newValue, dependencies...)
			if rng.IntN(5) == 0 {
				hoisted = append(hoisted, uint64(i))
			}
		}
		// Add a key to the new build, and remove one from it.
		newKeys[keysCount+1] = newOutcome(1, 50, 150)
		delete(newKeys, keysCount)

		oldOutcomes, newOutcomes := newOutcomes(oldKeys), newOutcomes(newKeys)
		hoistedKeys := model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
			model_evaluation_pb.KeyReferenceType_KEY: hoisted,
		})
		results := replaySequence(
			&buildersim.Replayer{},
			buildersim.NewBuild(oldOutcomes, hoistedKeys, nil),
			buildersim.NewBuild(newOutcomes, hoistedKeys, nil),
		)
		require.Equal(
			t,
			graphanalysis.NewBuildReplayer(oldOutcomes, hoistedKeys).CountLookups(newOutcomes),
			results[1].Lookups,
			"seed %d", seed,
		)
		require.Zero(t, results[1].Stuck)
	}
}
