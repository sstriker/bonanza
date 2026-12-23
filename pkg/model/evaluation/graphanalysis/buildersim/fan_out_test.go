package buildersim_test

import (
	"math/rand/v2"
	"testing"
	"time"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	"bonanza.build/pkg/model/evaluation/graphanalysis/buildersim"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/stretchr/testify/require"
)

// newRandomBuild creates a random graph of keys, of which keys 1 to 20
// are inputs. Keys divisible by 5 are hoisted, and keys divisible by 7
// are lookups.
func newRandomBuild(seed uint64, keysCount int) *buildersim.Build {
	rng := rand.New(rand.NewPCG(seed, 0))
	keys := map[graphanalysis.Key]graphanalysis.Outcome{}
	var hoisted []uint64
	for i := graphanalysis.Key(1); i <= graphanalysis.Key(keysCount); i++ {
		var dependencies []graphanalysis.Key
		if i > 20 {
			for range rng.IntN(4) + 1 {
				dependencies = append(dependencies, graphanalysis.Key(rng.IntN(int(i)-1)+1))
			}
		}
		keys[i] = newOutcome(uint64(i), dependencies...)
		if i%5 == 0 {
			hoisted = append(hoisted, uint64(i))
		}
	}
	return buildersim.NewBuild(
		newOutcomes(keys),
		model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
			model_evaluation_pb.KeyReferenceType_KEY: hoisted,
		}),
		func(outcomes *graphanalysis.Outcomes, key graphanalysis.Key) bool { return key%7 == 0 },
	)
}

// newFanOutGraph creates a graph in which every key costs one second,
// and keys divisible by 3 are cut points.
func newFanOutGraph(build *buildersim.Build) *buildersim.FanOutGraph {
	return buildersim.NewFanOutGraph(build, func(key graphanalysis.Key) buildersim.FanOutKeyProperties {
		return buildersim.FanOutKeyProperties{Cost: 1, IsCutPoint: key%3 == 0}
	})
}

// TestFanOutBaseline checks that a single builder without fan-out
// performs the same reads, in the same number of rounds, and writes the
// same entries as Replayer does for a cold build.
func TestFanOutBaseline(t *testing.T) {
	policy := buildersim.CachePolicy{MinimumGraphletHeight: 2, Lookups: true, Feedback: true}
	for seed := uint64(0); seed < 20; seed++ {
		build := newRandomBuild(seed, 300)
		expected, _ := (&buildersim.Replayer{Policy: policy}).Replay(&buildersim.Cache{}, build)

		// Let reads take a second, and evaluation no time, so
		// that time is measured in rounds.
		g := buildersim.NewFanOutGraph(build, func(key graphanalysis.Key) buildersim.FanOutKeyProperties {
			return buildersim.FanOutKeyProperties{}
		})
		parameters := buildersim.NewFanOutParameters(policy, 1, 4)
		parameters.FanOut = false
		parameters.LookupConcurrency = 1000
		parameters.RoundTrip = time.Second
		actual := g.Simulate(&parameters)
		require.Equal(t, expected.Resolves, actual.Reads, "seed %d", seed)
		require.Equal(t, expected.Rounds, actual.Rounds, "seed %d", seed)
		require.Equal(t, float64(expected.Rounds), actual.Makespan, "seed %d", seed)
		require.Equal(t, expected.Executed, actual.Computed, "seed %d", seed)
		require.Equal(t, expected.Executed, actual.DistinctComputed, "seed %d", seed)
		require.Equal(t, expected.ValuesWritten, actual.ValuesWritten, "seed %d", seed)
		require.Equal(t, expected.GraphletsWritten, actual.GraphletsWritten, "seed %d", seed)
		require.Zero(t, actual.Stuck)
		require.False(t, actual.Failed)
	}
}

// TestFanOutRandom checks invariants of fan-out on random graphs:
// builds complete, every key is computed at least once, and no key is
// handed out by a builder more often than permitted.
func TestFanOutRandom(t *testing.T) {
	policy := buildersim.CachePolicy{MinimumGraphletHeight: 2, Lookups: true}
	for seed := uint64(0); seed < 20; seed++ {
		g := newFanOutGraph(newRandomBuild(seed, 2000))
		baselineParameters := buildersim.NewFanOutParameters(policy, 1, 1)
		baselineParameters.FanOut = false
		baseline := g.Simulate(&baselineParameters)

		for _, sessions := range []bool{false, true} {
			for _, budget := range []int{0, 500} {
				parameters := buildersim.NewFanOutParameters(policy, 8, 1)
				parameters.RoundTrip = 10 * time.Millisecond
				parameters.TaskLatency = 100 * time.Millisecond
				parameters.Sessions = sessions
				parameters.KeyStateBudget = budget
				result := g.Simulate(&parameters)
				require.False(t, result.Failed, "seed %d", seed)
				require.Zero(t, result.Stuck, "seed %d", seed)
				require.Equal(t, baseline.DistinctComputed, result.DistinctComputed, "seed %d", seed)
				require.GreaterOrEqual(t, result.Computed, result.DistinctComputed, "seed %d", seed)
				require.Positive(t, result.TasksStarted, "seed %d", seed)
				require.LessOrEqual(t, result.MaximumHandOuts, parameters.MaximumLostTasks, "seed %d", seed)
				require.Equal(t, result.TasksStarted, result.TasksCompleted+result.TasksCancelled, "seed %d", seed)
				require.Equal(t, result.TasksSubmitted, result.TasksStarted+result.TasksAbandoned, "seed %d", seed)
				require.True(t, result.CPUAfterMakespan >= 0 && result.CPUAfterMakespan <= result.CPU, "seed %d", seed)
			}
		}
	}
}

// newWideBuild creates a build whose root depends on ten cut points
// (keys 11 to 20), each depending on an input (keys 1 to 10). Cut point
// 11 also depends on key 21, which depends on input 1.
func newWideBuild() *buildersim.Build {
	keys := map[graphanalysis.Key]graphanalysis.Outcome{
		21: newOutcome(21, 1),
	}
	var cutPoints []graphanalysis.Key
	for i := graphanalysis.Key(1); i <= 10; i++ {
		keys[i] = newOutcome(uint64(i))
		keys[i+10] = newOutcome(uint64(i+10), i)
		cutPoints = append(cutPoints, i+10)
	}
	keys[11] = newOutcome(11, 1, 21)
	keys[100] = newOutcome(100, cutPoints...)
	return buildersim.NewBuild(newOutcomes(keys), model_evaluation.NewHoistedKeys(nil), nil)
}

func newWideFanOutGraph() *buildersim.FanOutGraph {
	return buildersim.NewFanOutGraph(newWideBuild(), func(key graphanalysis.Key) buildersim.FanOutKeyProperties {
		return buildersim.FanOutKeyProperties{Cost: 1, IsCutPoint: key > 10 && key <= 20}
	})
}

func TestFanOutWide(t *testing.T) {
	g := newWideFanOutGraph()

	t.Run("Baseline", func(t *testing.T) {
		parameters := buildersim.NewFanOutParameters(buildersim.CachePolicy{}, 1, 1)
		parameters.FanOut = false
		result := g.Simulate(&parameters)
		require.Equal(t, 12.0, result.Makespan)
		require.Equal(t, 12, result.Computed)
	})

	t.Run("FourBuilders", func(t *testing.T) {
		// The first builder evaluates cut point 11, and hands out
		// cut point 12. As discovering dependencies takes no
		// time, it takes cut point 13 as well, and hands out the
		// others in a second task. Other builders write the
		// graphlets of the cut points, which the first builder
		// looks up.
		parameters := buildersim.NewFanOutParameters(buildersim.CachePolicy{}, 4, 1)
		result := g.Simulate(&parameters)
		require.False(t, result.Failed)
		require.Less(t, result.Makespan, 12.0)
		require.Equal(t, 12, result.DistinctComputed)
		require.Equal(t, result.DistinctComputed, result.Computed)
		require.Zero(t, result.KeysEvaluatedTwice)
		require.Equal(t, 2, result.TasksStarted)
		require.Equal(t, 8, result.KeysHandedOut)
		require.Equal(t, 1, result.Depth)
		require.Equal(t, 1, result.Hops)
		require.Zero(t, result.KeysNotFound)
	})

	t.Run("NoOtherBuilders", func(t *testing.T) {
		// With a key state budget that is exceeded right away
		// and no other builders, the builder hands out all cut
		// points. Once the task is abandoned, it evaluates them
		// itself instead of waiting for a builder.
		parameters := buildersim.NewFanOutParameters(buildersim.CachePolicy{}, 1, 1)
		parameters.KeyStateBudget = 1
		result := g.Simulate(&parameters)
		require.False(t, result.Failed)
		require.Zero(t, result.Stuck)
		require.Equal(t, 12, result.Computed)
		require.Zero(t, result.TasksStarted)
		require.Equal(t, result.TasksSubmitted, result.TasksAbandoned)
		require.Positive(t, result.TasksAbandoned)
		// The builder waits for the first task to be abandoned.
		require.Equal(t, 5.0+12.0, result.Makespan)
	})

	t.Run("IdleTakesQueuedKey", func(t *testing.T) {
		// The first builder hands out cut point 12 once cut
		// point 11 occupies its goroutine. The other cut points
		// do not fill a task, so they are not handed out while
		// that task has not started. After 10 s the first
		// builder has evaluated all of them, and takes cut point
		// 12 as well. The task still starts, so cut point 12 is
		// evaluated twice.
		parameters := buildersim.NewFanOutParameters(buildersim.CachePolicy{}, 2, 1)
		parameters.TaskLatency = 10500 * time.Millisecond
		parameters.ProbeTime = time.Minute
		result := g.Simulate(&parameters)
		require.False(t, result.Failed)
		require.Equal(t, 12.0, result.Makespan)
		require.Equal(t, 1, result.TasksSubmitted)
		require.Equal(t, 1, result.KeysHandedOut)
		require.Equal(t, 1, result.KeysEvaluatedTwice)
		require.Equal(t, 13, result.Computed)
	})

	t.Run("QueuedTasks", func(t *testing.T) {
		// Over budget with tasks of a single key that take a
		// second to start, the first builder may have one more
		// task waiting to be started for every task that
		// started: tasks start after 1 s (cut point 11), 2 s (two
		// tasks), 3 s (four tasks) and 4 s (three tasks). The
		// results of the last tasks arrive at 6 s.
		parameters := buildersim.NewFanOutParameters(buildersim.CachePolicy{}, 16, 1)
		parameters.KeyStateBudget = 1
		parameters.MaximumTaskSize = 1
		parameters.TaskLatency = time.Second
		result := g.Simulate(&parameters)
		require.False(t, result.Failed)
		require.Equal(t, 10, result.TasksStarted)
		require.Zero(t, result.TasksAbandoned)
		require.Equal(t, 12, result.Computed)
		require.Equal(t, 7.0, result.Makespan)
	})

	t.Run("OverBudget", func(t *testing.T) {
		// Over budget with another builder available, all cut
		// points are evaluated by the other builder: cut point
		// 11 in the first task, and the others in a second task
		// that it starts once the first one has completed.
		parameters := buildersim.NewFanOutParameters(buildersim.CachePolicy{}, 2, 1)
		parameters.KeyStateBudget = 1
		result := g.Simulate(&parameters)
		require.False(t, result.Failed)
		require.Equal(t, 2, result.TasksStarted)
		require.Equal(t, 10, result.KeysHandedOut)
		require.Equal(t, 12, result.Computed)
		require.Equal(t, 12.0, result.Makespan)
	})

	t.Run("Failure", func(t *testing.T) {
		// Cut point 12 fails. The builder running the second
		// task stops at it, and returns the cut points it did
		// not evaluate yet as not evaluated. The first builder
		// hands these out once more, and evaluates cut point 12
		// itself. As a key is only evaluated again once all of
		// its missing dependencies are known, the build fails
		// once the third task has returned the other cut points.
		parameters := buildersim.NewFanOutParameters(buildersim.CachePolicy{}, 2, 1)
		parameters.KeyStateBudget = 1
		parameters.Failing = map[graphanalysis.Key]struct{}{12: {}}
		result := g.Simulate(&parameters)
		require.True(t, result.Failed)
		require.Zero(t, result.Stuck)
		require.Equal(t, 3, result.TasksStarted)
		require.Equal(t, 3, result.TasksCompleted)
		require.Equal(t, 11.0, result.Makespan)
		require.Zero(t, result.CPUAfterMakespan)
		require.Equal(t, 8, result.KeysTakenBack)
		require.Equal(t, 2, result.MaximumHandOuts)
	})

	t.Run("Tainted", func(t *testing.T) {
		// Under keep_going, cut point 11 is tainted by key 21.
		// The first builder evaluates it itself, instead of
		// handing it out again.
		parameters := buildersim.NewFanOutParameters(buildersim.CachePolicy{}, 2, 1)
		parameters.KeyStateBudget = 1
		parameters.KeepGoing = true
		parameters.Failing = map[graphanalysis.Key]struct{}{21: {}}
		result := g.Simulate(&parameters)
		require.True(t, result.Failed)
		require.Zero(t, result.Stuck)
		require.Equal(t, 2, result.TasksStarted)
		require.Equal(t, 1, result.MaximumHandOuts)
		require.Zero(t, result.KeysTakenBack)
		require.Equal(t, 10, result.KeysHandedOut)
		// The other builder computes keys 12 to 20 and 21. The
		// first builder computes key 21 once more.
		require.Equal(t, 9+1+1, result.Computed)
	})
}
