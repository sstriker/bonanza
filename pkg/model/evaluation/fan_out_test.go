package evaluation_test

import (
	"context"
	"errors"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// Keys used by tests of fan-out. Keys having "CutPoint" in their name
// are potential fan-out cut points, meaning that builders may let other
// builders evaluate them.
const (
	// Key for which an override is provided.
	fanOutTestKeyI = 1
	// Key that is not a potential cut point.
	fanOutTestKeyP = 1000

	fanOutTestKeyCutPointA = cacheTestCutPointKeyBase + iota
	fanOutTestKeyCutPointB
	fanOutTestKeyCutPointC
	fanOutTestKeyCutPointD
)

type fanOutTestFunctions = map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool)

var fanOutTestOverrides = map[uint32]uint32{fanOutTestKeyI: 5}

// fanOutTestSum returns a function that computes the sum of the values of
// its dependencies.
func fanOutTestSum(dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
	return func(get func(uint32) (uint32, bool)) (uint32, bool) {
		sum, allOK := uint32(0), true
		for _, dependency := range dependencies {
			value, ok := get(dependency)
			sum += value
			allOK = allOK && ok
		}
		return sum, allOK
	}
}

// fanOutTestTask is the outcome of evaluating keys as part of a task.
type fanOutTestTask struct {
	evaluations map[uint32]int
	result      model_evaluation.TaskResultForTesting
	err         error
}

// runTask evaluates a set of keys in the same way as a builder does on
// behalf of another builder.
func (h *cacheTestHarness) runTask(ctx context.Context, t *testing.T, functions fanOutTestFunctions, requestedKeys ...uint32) fanOutTestTask {
	computer := &cacheTestComputer{
		functions:   functions,
		getFailure:  h.getFailure,
		evaluations: map[uint32]int{},
	}
	queues := model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](4).NewQueues()
	recursiveComputer, err := h.newRecursiveComputer(computer, queues, fanOutTestOverrides)
	require.NoError(t, err)
	var keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]
	for _, key := range requestedKeys {
		keys = append(keys, cacheTestKey(key))
	}
	keyStates, err := model_evaluation.StartTaskForTesting(recursiveComputer, keys)
	require.NoError(t, err)
	err = model_evaluation.EvaluateAndUploadForTesting(ctx, recursiveComputer, queues, keyStates /* uploadConcurrency = */, 2)
	result, decodedResult, errResult := model_evaluation.GetTaskResultForTesting(ctx, recursiveComputer, keyStates, err, h.storage)
	require.NoError(t, errResult)
	require.Equal(t, result, decodedResult)
	return fanOutTestTask{
		evaluations: computer.evaluations,
		result:      result,
		err:         err,
	}
}

func TestTaskNeededCutPoints(t *testing.T) {
	ctx := context.Background()

	t.Run("Dependencies", func(t *testing.T) {
		// A depends on B and C, both directly and through P.
		// B is evaluated in advance. A task that requests A
		// should not evaluate C, but report that it is needed.
		h := newCacheTestHarness(t)
		functions := fanOutTestFunctions{
			fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyCutPointB, fanOutTestKeyP),
			fanOutTestKeyP:         fanOutTestSum(fanOutTestKeyI, fanOutTestKeyCutPointC),
			fanOutTestKeyCutPointB: fanOutTestSum(fanOutTestKeyI),
			fanOutTestKeyCutPointC: fanOutTestSum(fanOutTestKeyI),
			fanOutTestKeyCutPointD: fanOutTestSum(fanOutTestKeyI),
		}
		task := h.runTask(ctx, t, functions, fanOutTestKeyCutPointB)
		require.NoError(t, task.err)
		require.Equal(t, map[uint32]int{fanOutTestKeyCutPointB: 1}, task.evaluations)

		// Results of keys that don't need C should be stored.
		task = h.runTask(ctx, t, functions, fanOutTestKeyCutPointA, fanOutTestKeyCutPointD)
		require.Equal(t, model_evaluation.ErrStalledForTesting, task.err)
		require.Equal(t, map[object.LocalReference][]object.LocalReference{
			cacheTestKeyReference(fanOutTestKeyCutPointA): {cacheTestKeyReference(fanOutTestKeyCutPointC)},
		}, task.result.WaitingKeys)
		require.NotContains(t, task.evaluations, uint32(fanOutTestKeyCutPointB))
		require.NotContains(t, task.evaluations, uint32(fanOutTestKeyCutPointC))
		task = h.runTask(ctx, t, functions, fanOutTestKeyCutPointD)
		require.NoError(t, task.err)
		require.Empty(t, task.evaluations)

		require.NoError(t, h.runTask(ctx, t, functions, fanOutTestKeyCutPointC).err)
		task = h.runTask(ctx, t, functions, fanOutTestKeyCutPointA)
		require.NoError(t, task.err)
		require.NotContains(t, task.evaluations, uint32(fanOutTestKeyCutPointB))
		require.NotContains(t, task.evaluations, uint32(fanOutTestKeyCutPointC))
	})

	t.Run("Cycle", func(t *testing.T) {
		// A and B depend on each other. This should only be
		// reported as a failure if there are no cut points that
		// need to be evaluated by others, as those may be the
		// reason why there is a cycle.
		h := newCacheTestHarness(t)
		functions := fanOutTestFunctions{
			fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyCutPointB),
			fanOutTestKeyCutPointB: fanOutTestSum(fanOutTestKeyCutPointA),
			fanOutTestKeyCutPointC: fanOutTestSum(fanOutTestKeyCutPointD),
			fanOutTestKeyCutPointD: fanOutTestSum(fanOutTestKeyI),
		}
		require.ErrorContains(t, h.runTask(ctx, t, functions, fanOutTestKeyCutPointA, fanOutTestKeyCutPointB).err, "cyclic dependency detected")

		task := h.runTask(ctx, t, functions, fanOutTestKeyCutPointA, fanOutTestKeyCutPointB, fanOutTestKeyCutPointC)
		require.Equal(t, model_evaluation.ErrStalledForTesting, task.err)
		require.Equal(t, map[object.LocalReference][]object.LocalReference{
			cacheTestKeyReference(fanOutTestKeyCutPointA): {},
			cacheTestKeyReference(fanOutTestKeyCutPointB): {},
			cacheTestKeyReference(fanOutTestKeyCutPointC): {cacheTestKeyReference(fanOutTestKeyCutPointD)},
		}, task.result.WaitingKeys)

		// If only A is requested, B should not be evaluated.
		task = h.runTask(ctx, t, functions, fanOutTestKeyCutPointA)
		require.Equal(t, model_evaluation.ErrStalledForTesting, task.err)
		require.Equal(t, map[object.LocalReference][]object.LocalReference{
			cacheTestKeyReference(fanOutTestKeyCutPointA): {cacheTestKeyReference(fanOutTestKeyCutPointB)},
		}, task.result.WaitingKeys)
	})

	t.Run("Failure", func(t *testing.T) {
		// If one of the keys fails, results of other keys that
		// were evaluated should still be stored.
		h := newCacheTestHarness(t)
		evaluatedB := make(chan struct{})
		h.getFailure = func(key uint32) error {
			switch key {
			case fanOutTestKeyCutPointA:
				return errors.New("A is broken")
			case fanOutTestKeyP:
				close(evaluatedB)
			}
			return nil
		}
		functions := fanOutTestFunctions{
			fanOutTestKeyCutPointA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				<-evaluatedB
				return fanOutTestSum(fanOutTestKeyI)(get)
			},
			fanOutTestKeyCutPointB: fanOutTestSum(fanOutTestKeyI),
			fanOutTestKeyP:         fanOutTestSum(fanOutTestKeyCutPointB),
		}
		task := h.runTask(ctx, t, functions, fanOutTestKeyCutPointA, fanOutTestKeyCutPointB, fanOutTestKeyP)
		require.Contains(t, task.result.Err, "A is broken")
		require.Equal(t, []object.LocalReference{cacheTestKeyReference(fanOutTestKeyCutPointA)}, task.result.StackTrace)
		task = h.runTask(ctx, t, functions, fanOutTestKeyCutPointB)
		require.NoError(t, task.err)
		require.Empty(t, task.evaluations)
	})

	t.Run("ImpureResults", func(t *testing.T) {
		// The value of K that was used should be reported,
		// regardless of whether it was computed by the task.
		h := newCacheTestHarness(t)
		functions := fanOutTestFunctions{
			fanOutTestKeyCutPointA: fanOutTestSum(cacheTestImpureKeyBase, fanOutTestKeyCutPointC),
			fanOutTestKeyCutPointB: fanOutTestSum(cacheTestImpureKeyBase),
			cacheTestImpureKeyBase: fanOutTestSum(fanOutTestKeyI),
			fanOutTestKeyCutPointC: fanOutTestSum(fanOutTestKeyI),
		}
		task := h.runTask(ctx, t, functions, fanOutTestKeyCutPointA, fanOutTestKeyCutPointB)
		require.Equal(t, model_evaluation.ErrStalledForTesting, task.err)
		require.Equal(t, []object.LocalReference{cacheTestKeyReference(fanOutTestKeyCutPointC)}, task.result.NeededKeys)
		impureResults := task.result.ImpureResults
		require.Len(t, impureResults, 1)
		require.Equal(t, cacheTestKeyReference(cacheTestImpureKeyBase), impureResults[0].KeyReference)
		require.Equal(t, h.storage.tags[impureResults[0].TagKeyHash], impureResults[0].Reference)

		task = h.runTask(ctx, t, functions, fanOutTestKeyCutPointA)
		require.NotContains(t, task.evaluations, uint32(cacheTestImpureKeyBase))
		require.Equal(t, impureResults, task.result.ImpureResults)
	})
}
