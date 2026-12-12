package evaluation_test

import (
	"context"
	"sync"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_tag_pb "bonanza.build/pkg/proto/model/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// fanOutIdentityGraph returns a graph of 111 keys: 30 units in the
// "low" tier depending on eight overridden keys and each other, 60
// keys that are not units, 20 units in the "high" tier depending on
// all of these, and a root depending on every unit in the "high" tier.
func fanOutIdentityGraph() (map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), map[uint32]uint32, uint32) {
	const (
		lowCount, plainCount, highCount = 30, 60, 20
		firstLow                        = cacheTestFrontierKeyBase + 100
		firstPlain                      = 1000
		firstHigh                       = cacheTestDeepFrontierKeyBase + 100
		root                            = 100
	)
	sum := func(offset uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := offset, true
			for _, dependency := range dependencies {
				vDependency, okDependency := get(dependency)
				v = (v*31 + vDependency) % 1000003
				ok = ok && okDependency
			}
			return v, ok
		}
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for i := uint32(0); i < lowCount; i++ {
		dependencies := []uint32{i%8 + 1}
		if i >= 3 {
			dependencies = append(dependencies, firstLow+i-3)
		}
		functions[firstLow+i] = sum(i, dependencies...)
	}
	for j := uint32(0); j < plainCount; j++ {
		dependencies := []uint32{firstLow + j%lowCount, firstLow + (j*7)%lowCount}
		if j >= 5 {
			dependencies = append(dependencies, firstPlain+j-5)
		}
		functions[firstPlain+j] = sum(j, dependencies...)
	}
	var rootDependencies []uint32
	for k := uint32(0); k < highCount; k++ {
		dependencies := []uint32{firstPlain + 3*k, firstPlain + 3*k + 1, firstLow + k}
		if k >= 2 {
			dependencies = append(dependencies, firstHigh+k-2)
		}
		functions[firstHigh+k] = sum(k, dependencies...)
		rootDependencies = append(rootDependencies, firstHigh+k)
	}
	functions[root] = sum(0, rootDependencies...)
	overrides := map[uint32]uint32{}
	for i := uint32(1); i <= 8; i++ {
		overrides[i] = i * 3
	}
	return functions, overrides, root
}

// fanOutBuildOutcome summarizes a build performed by
// fanOutBuild().
type fanOutBuildOutcome struct {
	value uint32
	// What every RecursiveComputer involved in the build stored.
	storedResults []map[object.LocalReference]model_evaluation.StoredResult
	// The number of calls into the evaluation function, summed over
	// all RecursiveComputers, and the number of those that yielded
	// a value.
	computeCalls       int
	computeCompletions int
	// The number of keys of the coordinator's RecursiveComputer.
	keys       uint64
	statistics model_evaluation.FanOutCoordinatorStatistics
}

// fanOutBuild performs a build with a coordinator, whose
// RecursiveComputer uses the provided router. Tasks are evaluated in
// the same process, with the given number of tasks running
// concurrently.
func (h *cacheTestHarness) fanOutBuild(
	ctx context.Context,
	t *testing.T,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
	router model_evaluation.FanOutRouter,
	concurrency int,
) fanOutBuildOutcome {
	var outcome fanOutBuildOutcome
	var lock sync.Mutex
	var computers []*cacheTestComputer
	runner := &model_evaluation.InProcessFanOutBatchRunner[object.LocalReference, model_core.ReferenceMetadata]{
		NewRecursiveComputer: func() (*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata], error) {
			computer := &cacheTestComputer{
				functions:   functions,
				evaluations: map[uint32]int{},
			}
			lock.Lock()
			computers = append(computers, computer)
			lock.Unlock()
			rc, queues := h.newRecursiveComputer(t, computer, overrides)
			return rc, queues, nil
		},
		UploadConcurrency: 2,
		OnCompletion: func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			lock.Lock()
			outcome.storedResults = append(outcome.storedResults, rc.GetStoredResults())
			lock.Unlock()
		},
	}

	h.fanOutRouter = router
	b := h.startBuild(t, functions, overrides, root)
	h.fanOutRouter = nil
	coordinator := model_evaluation.NewFanOutCoordinator(b.recursiveComputer, runner, concurrency)
	require.NoError(t, program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		b.queues.ProcessAllEvaluatableKeys(dependenciesGroup, b.recursiveComputer)
		return coordinator.WaitForEvaluation(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{b.probeKeyState})
	}))
	h.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		outcome.storedResults = append(outcome.storedResults, rc.GetStoredResults())
		outcome.keys = rc.GetStatistics().Keys
	}
	value, evaluations := b.finish(ctx, t)
	h.afterUpload = nil

	outcome.value = value
	for _, count := range evaluations {
		outcome.computeCalls += count
	}
	for _, count := range b.computer.completions {
		outcome.computeCompletions += count
	}
	for _, computer := range computers {
		for _, count := range computer.evaluations {
			outcome.computeCalls += count
		}
		for _, count := range computer.completions {
			outcome.computeCompletions += count
		}
	}
	outcome.statistics = coordinator.GetStatistics()
	return outcome
}

// countStoredResultMismatches compares what was stored by a build
// whose evaluation was fanned out against what a single
// RecursiveComputer stored. It returns the number of keys of the
// latter for which any RecursiveComputer of the former stored a
// different result, or none stored a result.
func countStoredResultMismatches(expected map[object.LocalReference]model_evaluation.StoredResult, actual []map[object.LocalReference]model_evaluation.StoredResult) (int, int) {
	mismatches, missing := 0, 0
	for keyReference, expectedResult := range expected {
		found, mismatch := false, false
		for _, results := range actual {
			if result, ok := results[keyReference]; ok {
				found = true
				if result != expectedResult {
					mismatch = true
				}
			}
		}
		if mismatch {
			mismatches++
		}
		if !found {
			missing++
		}
	}
	for _, results := range actual {
		for keyReference := range results {
			if _, ok := expected[keyReference]; !ok {
				mismatches++
			}
		}
	}
	return mismatches, missing
}

// TestFanOutIdentity checks that a build whose evaluation is fanned out
// across several evaluators stores the same results as a build
// evaluated by a single RecursiveComputer: for every key, the same
// value fingerprint and the same LookupResult (fanout-design.md §10).
// It also reports the duplication factor and the number of task runs
// per 1,000 keys, and checks that collapsed mode performs the same
// work as a single RecursiveComputer.
func TestFanOutIdentity(t *testing.T) {
	ctx := context.Background()
	functions, overrides, root := fanOutIdentityGraph()

	// Baseline: a single RecursiveComputer.
	hSingle := newCacheTestHarness(t)
	hSingle.frontier = newFanOutTestFrontier(true)
	var single fanOutBuildOutcome
	hSingle.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		single.storedResults = append(single.storedResults, rc.GetStoredResults())
		single.keys = rc.GetStatistics().Keys
	}
	b := hSingle.startBuild(t, functions, overrides, root)
	require.NoError(t, b.evaluate(ctx))
	value, evaluations := b.finish(ctx, t)
	single.value = value
	for _, count := range evaluations {
		single.computeCalls += count
	}
	for _, count := range b.computer.completions {
		single.computeCompletions += count
	}
	expected := single.storedResults[0]
	require.Equal(t, int(single.keys)-len(overrides), len(expected))

	t.Run("Force", func(t *testing.T) {
		// Every unit is delegated, with one task per unit.
		for _, concurrency := range []int{2, 4} {
			h := newCacheTestHarness(t)
			h.frontier = newFanOutTestFrontier(true)
			router := model_evaluation.NewEscalatingFanOutRouter(1)
			router.Escalate("test")
			outcome := h.fanOutBuild(ctx, t, functions, overrides, root, router, concurrency)
			require.Equal(t, single.value, outcome.value)

			mismatches, missing := countStoredResultMismatches(expected, outcome.storedResults)
			require.Zero(t, mismatches)
			require.Zero(t, missing)
			require.Equal(t, uint64(50), outcome.statistics.Tasks)
			t.Logf(
				"force, %d evaluators: %d mismatches, duplication factor %.2f (%d/%d evaluations yielding a value; %.2f counting calls that returned missing dependencies, %d/%d), %d task runs for %d units, %.0f task runs per 1,000 keys, %d tags stored against %d",
				concurrency,
				mismatches,
				float64(outcome.computeCompletions)/float64(single.computeCompletions),
				outcome.computeCompletions,
				single.computeCompletions,
				float64(outcome.computeCalls)/float64(single.computeCalls),
				outcome.computeCalls,
				single.computeCalls,
				outcome.statistics.TaskRuns,
				outcome.statistics.Tasks,
				float64(outcome.statistics.TaskRuns)*1000/float64(single.keys),
				len(h.storage.tags),
				len(hSingle.storage.tags),
			)
		}
	})

	t.Run("Escalated", func(t *testing.T) {
		// After escalating, the coordinator keeps half of the
		// units, and delegates the others.
		h := newCacheTestHarness(t)
		h.frontier = newFanOutTestFrontier(true)
		router := model_evaluation.NewEscalatingFanOutRouter(2)
		router.Escalate("test")
		outcome := h.fanOutBuild(ctx, t, functions, overrides, root, router, 2)
		require.Equal(t, single.value, outcome.value)
		mismatches, missing := countStoredResultMismatches(expected, outcome.storedResults)
		require.Zero(t, mismatches)
		require.Zero(t, missing)
		require.Less(t, outcome.statistics.Tasks, uint64(50))
		t.Logf("escalated, keeping half: %d tasks, %d task runs, duplication factor %.2f (%.2f counting calls)", outcome.statistics.Tasks, outcome.statistics.TaskRuns, float64(outcome.computeCompletions)/float64(single.computeCompletions), float64(outcome.computeCalls)/float64(single.computeCalls))
	})

	t.Run("Collapsed", func(t *testing.T) {
		// Without escalating, the coordinator is the only
		// evaluator, and performs exactly the work of a single
		// RecursiveComputer.
		h := newCacheTestHarness(t)
		h.frontier = newFanOutTestFrontier(true)
		outcome := h.fanOutBuild(ctx, t, functions, overrides, root, model_evaluation.NewEscalatingFanOutRouter(2), 2)
		require.Equal(t, single.value, outcome.value)
		mismatches, missing := countStoredResultMismatches(expected, outcome.storedResults)
		require.Zero(t, mismatches)
		require.Zero(t, missing)
		require.Zero(t, outcome.statistics.TaskRuns)
		// The number of calls that return missing dependencies
		// depends on timing, even for a single
		// RecursiveComputer. Only compare evaluations that
		// yielded a value.
		require.Equal(t, single.computeCompletions, outcome.computeCompletions)
		require.Equal(t, hSingle.storage.tagResolves, h.storage.tagResolves)
		require.Equal(t, hSingle.storage.tagUpdates, h.storage.tagUpdates)
		t.Logf("collapsed: evaluations %d against %d, resolves %d against %d, tags written %d against %d", outcome.computeCompletions, single.computeCompletions, h.storage.tagResolves, hSingle.storage.tagResolves, h.storage.tagUpdates, hSingle.storage.tagUpdates)
	})
}

// TestFanOutNotInTagKey checks that Action.fan_out does not affect the
// tag keys under which results are stored, as it only contains
// scheduling data.
func TestFanOutNotInTagKey(t *testing.T) {
	withoutFanOut := protorecord.ToView((&model_evaluation_pb.ActionBuilder{}).Build())
	withFanOut := protorecord.ToView((&model_evaluation_pb.ActionBuilder{}).
		SetFanOut((&model_evaluation_pb.FanOutBuilder{}).Build()).
		Build())
	require.False(t, withoutFanOut.GetFanOut().IsSet())
	require.True(t, withFanOut.GetFanOut().IsSet())

	frontier := newFanOutTestFrontier(true)
	commonTagKeyData := (&model_tag_pb.CommonKeyDataBuilder{}).Build()
	require.Equal(
		t,
		util.Must(protorecord.Marshal(model_evaluation.NewActionTagKeyData(commonTagKeyData, withoutFanOut, []byte("overrides"), 64, frontier).Build())),
		util.Must(protorecord.Marshal(model_evaluation.NewActionTagKeyData(commonTagKeyData, withFanOut, []byte("overrides"), 64, frontier).Build())),
	)
}
