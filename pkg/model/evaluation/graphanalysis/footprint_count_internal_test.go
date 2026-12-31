package graphanalysis

import (
	"testing"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/stretchr/testify/require"
)

func TestFootprintCounterMissRounds(t *testing.T) {
	// Key 30 is read through keys 31 and 32, and is known at round
	// 6. Key 41 nests keys 42 and 43, so that its graphlet is
	// looked up by the value of overridden key 2 alone. Key 40 is
	// requested, and nests key 41. The second build also requests
	// key 50, which is new and depends on key 41.
	newOutcomes := func(withKey50 bool) *Outcomes {
		keys := map[Key]Outcome{}
		add := func(key Key, value uint64, dependencies ...Key) {
			keys[key] = Outcome{
				KeyReferences:  []uint64{uint64(key), 9001},
				ValueReference: value,
				Dependencies:   dependencies,
			}
		}
		add(2, 2)
		add(32, 32, 2)
		add(31, 31, 32)
		add(30, 30, 31)
		add(42, 42, 2)
		add(43, 43, 2)
		add(41, 41, 42, 43)
		add(45, 45, 2)
		add(46, 46, 2)
		add(44, 44, 45, 46)
		add(40, 40, 41, 44)
		if withKey50 {
			add(50, 50, 41)
		}
		return &Outcomes{
			KeyReferenceTypes: []model_evaluation_pb.KeyReferenceType{
				model_evaluation_pb.KeyReferenceType_KEY,
				model_evaluation_pb.KeyReferenceType_KEY_TYPE,
			},
			Keys: keys,
		}
	}
	counter := NewFootprintCounter(
		model_evaluation.NewHoistedKeys(nil),
		FootprintKeyTypes{},
		FootprintCountParameters{
			MaximumSourceKeys:  2,
			MaximumValueLeaves: 4,
			MaximumImpureKeys:  4,
		},
	)
	counter.Count(newOutcomes(false))

	// Let the entry of key 41 list key 30 as a value leaf, with a
	// value that differs. Key 41 then waits for key 30 before
	// looking up its graphlet as without footprints, so that the
	// build takes one round more than key 30 needs.
	counter.entries[41] = &footprintCountEntry{
		valueLeaves:               []Key{30},
		values:                    map[Key]uint64{30: 1},
		pinnedHoistedDependencies: map[Key]bool{},
	}
	without, with := counter.Count(newOutcomes(true))
	require.Equal(t, 6, without.Rounds)
	require.Equal(t, 7, with.Rounds)
	require.Equal(t, without.TagResolves, with.TagResolves)
	require.Equal(t, without.ObjectReads+1, with.ObjectReads)
}
