package evaluation_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fanOutTestRunner runs tasks of a build in place of another builder.
type fanOutTestRunner func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error)

type fanOutTestRunnerTask struct {
	harness         *fanOutTestHarness
	keys            []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]
	reportExecuting func()
}

func (task *fanOutTestRunnerTask) contains(key uint32) bool {
	return slices.ContainsFunc(task.keys, func(k model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]) bool {
		return fanOutTestKeyNumber(k) == key
	})
}

// evaluate the keys of the task in a separate RecursiveComputer that uses
// the same storage. Evaluation is not restarted if storage kept another
// value of a key of a function that is not pure.
func (task *fanOutTestRunnerTask) evaluate(ctx context.Context) (*model_evaluation.FanOutTaskResultForTesting, error) {
	h := task.harness
	computer := &cacheTestComputer{
		functions:       h.taskFunctions,
		compareOutcomes: h.compareOutcomes,
		getFailure:      h.getFailure,
		evaluations:     map[uint32]int{},
	}
	queues := model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](2).NewQueues()
	var recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]
	var err error
	if h.sessions == nil {
		recursiveComputer, err = h.newRecursiveComputer(computer, queues, h.taskOverrides)
		if err != nil {
			return nil, err
		}
	} else {
		// Reuse the RecursiveComputer that was used by a previous
		// task. The number of evaluations is tracked by the one
		// that was created first.
		session, ok := h.sessions.Acquire("build", 0)
		if ok {
			h.lock.Lock()
			h.sessionsReusedCount++
			h.lock.Unlock()
		} else {
			recursiveComputer, err = h.newRecursiveComputer(computer, queues, h.taskOverrides)
			if err != nil {
				return nil, err
			}
			session = &model_evaluation.SessionForTesting{
				RecursiveComputer: recursiveComputer,
				Closed:            func() {},
			}
		}
		recursiveComputer = session.RecursiveComputer
		if !model_evaluation.BeginRunForTesting(recursiveComputer, queues) {
			return nil, errors.New("session was superseded")
		}
		defer h.sessions.Release("build", 0, session)
	}
	result, err := model_evaluation.EvaluateTaskForTesting(ctx, recursiveComputer, queues, task.keys, h.storage)
	h.lock.Lock()
	for key, count := range computer.evaluations {
		h.taskEvaluations[key] += count
	}
	h.lock.Unlock()
	return result, err
}

func fanOutTestKeyNumber(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]) uint32 {
	view, err := protorecord.Parse[wellknown.Int32ValueView](key.Message.GetValue(), protorecord.UnknownLinkTableSize)
	if err != nil {
		panic(err)
	}
	return uint32(view.GetValue())
}

// runImmediately is a runner that behaves like an idle builder.
func runImmediately(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
	task.reportExecuting()
	return task.evaluate(ctx)
}

// fanOutTestHarness can be used to perform builds in which other builders
// evaluate cut points.
type fanOutTestHarness struct {
	*cacheTestHarness
	recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]
	runner            fanOutTestRunner
	taskFunctions     fanOutTestFunctions
	taskOverrides     map[uint32]uint32

	// If set, cut points are not evaluated by the build, for as
	// long as other builders are available.
	leaveCutPointsToOthers bool
	heapBudgetBytes        uint64
	maximumTaskSize        uint32
	maximumConcurrentTasks uint32

	// The number of times evaluation was started.
	attempts int

	// If set, tasks reuse keys that were evaluated by previous ones.
	sessions            *model_evaluation.SessionCacheForTesting
	sessionsReusedCount int

	// Closed when builds need to stop waiting for tasks to be started.
	probeTimer chan time.Time

	lock sync.Mutex
	// The keys of all tasks that were created.
	tasks [][]uint32
	// The number of times keys were evaluated by tasks.
	taskEvaluations map[uint32]int
}

func newFanOutTestHarness(t *testing.T, localConcurrency uint32, runner fanOutTestRunner) *fanOutTestHarness {
	h := &fanOutTestHarness{
		cacheTestHarness:       newCacheTestHarness(t),
		runner:                 runner,
		taskOverrides:          fanOutTestOverrides,
		maximumTaskSize:        64,
		maximumConcurrentTasks: 32,
		probeTimer:             make(chan time.Time),
		taskEvaluations:        map[uint32]int{},
	}
	h.newQueues = model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](localConcurrency).NewQueues
	h.clock.newTimer = func(d time.Duration) (clock.Timer, <-chan time.Time) {
		if d == model_evaluation.FanOutProbeTimeForTesting {
			return time.NewTimer(time.Hour), h.probeTimer
		}
		if d == model_evaluation.FanOutHeapPollIntervalForTesting {
			d = time.Millisecond
		}
		return clock.SystemClock.NewTimer(d)
	}
	h.configure = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		h.recursiveComputer = recursiveComputer
		model_evaluation.SetFanOutCoordinatorForTesting(
			recursiveComputer,
			func(ctx context.Context, keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], deadline time.Time, reportExecuting func()) (*model_evaluation.FanOutTaskResultForTesting, error) {
				var keyNumbers []uint32
				for _, key := range keys {
					keyNumbers = append(keyNumbers, fanOutTestKeyNumber(key))
				}
				h.lock.Lock()
				h.tasks = append(h.tasks, keyNumbers)
				h.lock.Unlock()
				return h.runner(ctx, &fanOutTestRunnerTask{
					harness:         h,
					keys:            keys,
					reportExecuting: reportExecuting,
				})
			},
			h.maximumConcurrentTasks,
			h.maximumTaskSize,
			h.heapBudgetBytes,
			h.leaveCutPointsToOthers,
		)
	}
	h.startAttempt = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		h.attempts++
	}
	return h
}

func (h *fanOutTestHarness) buildCutPoints(ctx context.Context, functions fanOutTestFunctions, root uint32) (uint32, map[uint32]int, error) {
	h.taskFunctions = functions
	return h.tryBuild(ctx, functions, h.taskOverrides, root)
}

// getTasksCount returns the number of tasks that contained a given key.
func (h *fanOutTestHarness) getTasksCount(key uint32) int {
	h.lock.Lock()
	defer h.lock.Unlock()
	count := 0
	for _, task := range h.tasks {
		if slices.Contains(task, key) {
			count++
		}
	}
	return count
}

// getTotalTasksCount returns the number of tasks that were created.
func (h *fanOutTestHarness) getTotalTasksCount() int {
	h.lock.Lock()
	defer h.lock.Unlock()
	return len(h.tasks)
}

func getFanOutStackTrace(err error) []object.LocalReference {
	return model_evaluation.GetStackTraceForTesting[object.LocalReference, model_core.ReferenceMetadata](err)
}

func getFanOutCutPointsNotFoundCount(t *testing.T) float64 {
	return getFanOutMetric(t, "cut_points_not_found_total", "")
}

// getFanOutMetric returns the value of a counter. If the counter is
// partitioned by outcome, only a single one is considered.
func getFanOutMetric(t *testing.T, name, outcome string) float64 {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, metricFamily := range metricFamilies {
		if metricFamily.GetName() == "bonanza_evaluation_fan_out_"+name {
			for _, metric := range metricFamily.GetMetric() {
				if outcome == "" || metric.GetLabel()[0].GetValue() == outcome {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// fanOutTestQueues performs cache lookups separately from other work, in
// the same way as bonanza_builder. Both are done using a single goroutine.
type fanOutTestQueues struct {
	model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata]
	cacheLookups model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata]
}

func newFanOutTestQueues() model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata] {
	factory := model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](1)
	return &fanOutTestQueues{
		RecursiveComputerEvaluationQueues: factory.NewQueues(),
		cacheLookups:                      factory.NewQueues(),
	}
}

func (q *fanOutTestQueues) PickQueue(keyTypeName string, isCacheLookup bool) *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata] {
	if isCacheLookup {
		return q.cacheLookups.PickQueue(keyTypeName, isCacheLookup)
	}
	return q.RecursiveComputerEvaluationQueues.PickQueue(keyTypeName, isCacheLookup)
}

func (q *fanOutTestQueues) ProcessAllEvaluatableKeys(group program.Group, computer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
	q.RecursiveComputerEvaluationQueues.ProcessAllEvaluatableKeys(group, computer)
	q.cacheLookups.ProcessAllEvaluatableKeys(group, computer)
}

const fanOutTestKeyRoot = 2000

func TestFanOutCycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("Exists", func(t *testing.T) {
		// A and B depend on each other, while C does not depend
		// on either. As A and B are evaluated by different
		// builders, neither of these is able to observe the
		// cycle. After the last task completes, all keys are
		// blocked. The build should report the same stack trace
		// as when all keys are evaluated by a single builder.
		functions := fanOutTestFunctions{
			fanOutTestKeyRoot:      fanOutTestSum(fanOutTestKeyCutPointA),
			fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyI, fanOutTestKeyP),
			fanOutTestKeyP:         fanOutTestSum(fanOutTestKeyCutPointB),
			fanOutTestKeyCutPointB: fanOutTestSum(fanOutTestKeyCutPointA),
		}
		_, _, errSingle := newCacheTestHarness(t).tryBuild(ctx, functions, fanOutTestOverrides, fanOutTestKeyRoot)
		require.ErrorContains(t, errSingle, "cyclic dependency detected")

		h := newFanOutTestHarness(t, 4, runImmediately)
		h.leaveCutPointsToOthers = true
		_, _, err := h.buildCutPoints(ctx, functions, fanOutTestKeyRoot)
		require.ErrorContains(t, err, "cyclic dependency detected")
		require.Equal(t, 1, h.getTasksCount(fanOutTestKeyCutPointA))
		require.Equal(t, 1, h.getTasksCount(fanOutTestKeyCutPointB))

		// The position at which the cycle is entered depends on
		// the order in which keys got blocked.
		stackTrace := getFanOutStackTrace(err)
		cycle := []object.LocalReference{
			cacheTestKeyReference(fanOutTestKeyCutPointA),
			cacheTestKeyReference(fanOutTestKeyP),
			cacheTestKeyReference(fanOutTestKeyCutPointB),
		}
		getCycle := func(stackTrace []object.LocalReference) []object.LocalReference {
			first := slices.Index(stackTrace, stackTrace[len(stackTrace)-1])
			return stackTrace[first : len(stackTrace)-1]
		}
		for _, trace := range [][]object.LocalReference{getFanOutStackTrace(errSingle), stackTrace} {
			require.ElementsMatch(t, cycle, getCycle(trace))
			for i := range trace[:len(trace)-1] {
				if position := slices.Index(cycle, trace[i]); position >= 0 {
					require.Equal(t, cycle[(position+1)%len(cycle)], trace[i+1])
				}
			}
		}
	})

	t.Run("Stale", func(t *testing.T) {
		// Whether A depends on B or the other way around depends
		// on the value of I. The cache contains the dependencies
		// of A from a previous build, leading to a cycle that
		// doesn't exist.
		functions := fanOutTestFunctions{
			fanOutTestKeyRoot: fanOutTestSum(fanOutTestKeyCutPointA, fanOutTestKeyCutPointB),
			fanOutTestKeyCutPointA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, ok := get(fanOutTestKeyI)
				if ok && i == 1 {
					return get(fanOutTestKeyCutPointB)
				}
				return i, ok
			},
			fanOutTestKeyCutPointB: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, ok := get(fanOutTestKeyI)
				if ok && i == 2 {
					return get(fanOutTestKeyCutPointA)
				}
				return i, ok
			},
		}
		h := newFanOutTestHarness(t, 4, runImmediately)
		h.leaveCutPointsToOthers = true
		for _, i := range []uint32{1, 2, 3} {
			h.taskOverrides = map[uint32]uint32{fanOutTestKeyI: i}
			value, _, err := h.buildCutPoints(ctx, functions, fanOutTestKeyRoot)
			require.NoError(t, err)
			require.Equal(t, 2*i, value)
		}
	})
}

func TestFanOutNeededKeyEvaluatedByBuild(t *testing.T) {
	// A depends on D. D is evaluated by the build, while A is evaluated
	// by another builder. The latter reports that D is needed, but by the
	// time this is received, D has already been evaluated. As other
	// builders may not be able to obtain the value of D from the cache,
	// A should be evaluated by another builder at most once more.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	build := func(t *testing.T, errD error) (uint32, error) {
		taskCompleted := make(chan struct{})
		var taskCompletedOnce sync.Once
		var startedTasksCount atomic.Uint32
		h := newFanOutTestHarness(t, 1, func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			if task.contains(fanOutTestKeyCutPointD) {
				// The build has not started evaluating D
				// yet. Give it some more time to do so.
				return nil, status.Error(codes.Unavailable, "No workers exist")
			}
			startedTasksCount.Add(1)
			task.reportExecuting()
			result, err := task.evaluate(ctx)
			taskCompletedOnce.Do(func() { close(taskCompleted) })
			for !model_evaluation.IsEvaluatedForTesting(task.harness.recursiveComputer, cacheTestKeyReference(fanOutTestKeyCutPointD)) {
				time.Sleep(time.Millisecond)
			}
			return result, err
		})
		// Ensure that the build evaluates D, leaving it unable to
		// evaluate A.
		h.newQueues = newFanOutTestQueues
		h.requestedKeys = []uint32{fanOutTestKeyCutPointD, fanOutTestKeyCutPointA}
		h.getFailure = func(key uint32) error {
			if key == fanOutTestKeyCutPointD {
				return errD
			}
			return nil
		}
		value, _, err := h.buildCutPoints(ctx, fanOutTestFunctions{
			fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyI, fanOutTestKeyP),
			fanOutTestKeyP:         fanOutTestSum(fanOutTestKeyCutPointD),
			fanOutTestKeyCutPointD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				<-taskCompleted
				return get(fanOutTestKeyI)
			},
		}, fanOutTestKeyCutPointA)
		// Tasks that also contained D were not started.
		require.LessOrEqual(t, startedTasksCount.Load(), uint32(2))
		return value, err
	}

	t.Run("Failed", func(t *testing.T) {
		_, err := build(t, errors.New("D is broken"))
		require.ErrorContains(t, err, "D is broken")
		require.Equal(t, []object.LocalReference{
			cacheTestKeyReference(fanOutTestKeyCutPointA),
			cacheTestKeyReference(fanOutTestKeyP),
			cacheTestKeyReference(fanOutTestKeyCutPointD),
		}, getFanOutStackTrace(err)[1:])
	})

	t.Run("Succeeded", func(t *testing.T) {
		value, err := build(t, nil)
		require.NoError(t, err)
		require.Equal(t, uint32(10), value)
	})
}

func TestFanOutDependencyFailsWhileBlocked(t *testing.T) {
	// Another builder reports that A needs D before D is evaluated. D
	// then fails. As failures are not stored in the cache, A should not
	// be evaluated by another builder once more.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := newFanOutTestHarness(t, 4, runImmediately)
	h.leaveCutPointsToOthers = true
	h.getFailure = func(key uint32) error {
		if key == fanOutTestKeyCutPointD {
			return errors.New("D is broken")
		}
		return nil
	}
	_, _, err := h.buildCutPoints(ctx, fanOutTestFunctions{
		fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyI, fanOutTestKeyP),
		fanOutTestKeyP:         fanOutTestSum(fanOutTestKeyCutPointD),
		fanOutTestKeyCutPointD: fanOutTestSum(fanOutTestKeyI),
	}, fanOutTestKeyCutPointA)
	require.ErrorContains(t, err, "D is broken")
	require.Equal(t, []object.LocalReference{
		cacheTestKeyReference(fanOutTestKeyCutPointA),
		cacheTestKeyReference(fanOutTestKeyP),
		cacheTestKeyReference(fanOutTestKeyCutPointD),
	}, getFanOutStackTrace(err)[1:])
	require.Equal(t, 1, h.getTasksCount(fanOutTestKeyCutPointA))
	require.Equal(t, 1, h.getTasksCount(fanOutTestKeyCutPointD))
}

func TestFanOutTaskFailure(t *testing.T) {
	// If a key fails to evaluate as part of a task, the stack trace
	// should be the same as when a single builder is used. The cut
	// point should only be evaluated by a single task.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	functions := fanOutTestFunctions{
		fanOutTestKeyRoot:      fanOutTestSum(fanOutTestKeyCutPointA),
		fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyP),
		fanOutTestKeyP:         fanOutTestSum(fanOutTestKeyI),
	}
	getFailure := func(key uint32) error {
		if key == fanOutTestKeyP {
			return status.Error(codes.NotFound, "P is broken")
		}
		return nil
	}
	hSingle := newCacheTestHarness(t)
	hSingle.getFailure = getFailure
	_, _, errSingle := hSingle.tryBuild(ctx, functions, fanOutTestOverrides, fanOutTestKeyRoot)

	h := newFanOutTestHarness(t, 4, runImmediately)
	h.leaveCutPointsToOthers = true
	h.getFailure = getFailure
	_, evaluations, err := h.buildCutPoints(ctx, functions, fanOutTestKeyRoot)
	require.EqualError(t, err, errSingle.Error())
	// The first element of a stack trace is the key that obtains the
	// value of the root key. It differs between builds.
	require.Equal(t, append([]object.LocalReference{}, getFanOutStackTrace(errSingle)[len(getFanOutStackTrace(errSingle))-3:]...), getFanOutStackTrace(err)[1:])
	require.Equal(t, 1, evaluations[fanOutTestKeyP])
	require.Equal(t, [][]uint32{{fanOutTestKeyCutPointA}}, h.tasks)
}

func TestFanOutProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("Abandoned", func(t *testing.T) {
		// B can't be evaluated by the build, as evaluating A
		// occupies its only goroutine. If no other builder starts
		// evaluating B in time, the build should no longer wait
		// for it.
		abandoned := make(chan struct{})
		h := newFanOutTestHarness(t, 1, nil)
		h.runner = func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			// If B is still not being evaluated after some
			// time, another task may be created for it.
			isFirstTask := h.getTotalTasksCount() == 1
			if isFirstTask {
				close(h.probeTimer)
			}
			<-ctx.Done()
			if isFirstTask {
				close(abandoned)
			}
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		value, evaluations, err := h.buildCutPoints(ctx, fanOutTestFunctions{
			fanOutTestKeyRoot: fanOutTestSum(fanOutTestKeyCutPointA, fanOutTestKeyCutPointB),
			fanOutTestKeyCutPointA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				<-abandoned
				return get(fanOutTestKeyI)
			},
			fanOutTestKeyCutPointB: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				<-abandoned
				return get(fanOutTestKeyI)
			},
		}, fanOutTestKeyRoot)
		require.NoError(t, err)
		require.Equal(t, uint32(10), value)
		require.Equal(t, 1, evaluations[fanOutTestKeyCutPointA])
		require.Equal(t, 1, evaluations[fanOutTestKeyCutPointB])
	})

	t.Run("OverHeapBudget", func(t *testing.T) {
		// Even if the build should leave cut points to others,
		// it should evaluate them if there are no other
		// builders.
		h := newFanOutTestHarness(t, 1, func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			return nil, status.Error(codes.FailedPrecondition, "No workers exist")
		})
		h.leaveCutPointsToOthers = true
		value, evaluations, err := h.buildCutPoints(ctx, fanOutTestFunctions{
			fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyCutPointB),
			fanOutTestKeyCutPointB: fanOutTestSum(fanOutTestKeyI),
		}, fanOutTestKeyCutPointA)
		require.NoError(t, err)
		require.Equal(t, uint32(5), value)
		require.Equal(t, 1, evaluations[fanOutTestKeyCutPointB])
	})

	t.Run("OverHeapBudgetWhileWaiting", func(t *testing.T) {
		// If no builder started the previous task, the build
		// should not stop evaluating cut points while waiting
		// for the next one to be started. Let the second task
		// remain queued until all cut points have been
		// evaluated.
		secondTask := make(chan struct{})
		h := newFanOutTestHarness(t, 1, nil)
		h.leaveCutPointsToOthers = true
		h.runner = func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			if h.getTotalTasksCount() == 1 {
				return nil, status.Error(codes.Unavailable, "No workers exist")
			}
			close(secondTask)
			<-ctx.Done()
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		value, evaluations, err := h.buildCutPoints(ctx, fanOutTestFunctions{
			fanOutTestKeyRoot: fanOutTestSum(fanOutTestKeyCutPointA, fanOutTestKeyCutPointB, fanOutTestKeyCutPointC),
			fanOutTestKeyCutPointA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				<-secondTask
				return get(fanOutTestKeyI)
			},
			fanOutTestKeyCutPointB: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				<-secondTask
				return get(fanOutTestKeyI)
			},
			fanOutTestKeyCutPointC: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				<-secondTask
				return get(fanOutTestKeyI)
			},
		}, fanOutTestKeyRoot)
		require.NoError(t, err)
		require.Equal(t, uint32(15), value)
		for _, cutPoint := range []uint32{fanOutTestKeyCutPointA, fanOutTestKeyCutPointB, fanOutTestKeyCutPointC} {
			require.Equal(t, 1, evaluations[cutPoint])
		}
	})

	t.Run("Deadline", func(t *testing.T) {
		// Builders should not evaluate tasks that they start
		// after the deadline.
		deadline := time.Unix(1700000000, 0)
		fanOut := protorecord.ToView((&model_evaluation_pb.Action_FanOutBuilder{}).
			SetDeadline(wellknown.NewTimestampBuilderFromTime(deadline).Build()).
			Build())
		require.NoError(t, model_evaluation.CheckFanOutDeadlineForTesting(fanOut, deadline))
		require.Equal(t, codes.DeadlineExceeded, status.Code(model_evaluation.CheckFanOutDeadlineForTesting(fanOut, deadline.Add(1))))
		require.Equal(t, codes.InvalidArgument, status.Code(model_evaluation.CheckFanOutDeadlineForTesting(model_evaluation_pb.Action_FanOutView{}, deadline)))
	})
}

func TestFanOutHeapBudget(t *testing.T) {
	// Once the heap exceeds the budget, cut points should only be
	// evaluated by other builders.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := newFanOutTestHarness(t, 4, runImmediately)
	h.heapBudgetBytes = 1
	value, evaluations, err := h.buildCutPoints(ctx, fanOutTestFunctions{
		fanOutTestKeyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			for !model_evaluation.IsOverHeapBudgetForTesting(h.recursiveComputer) {
				runtime.GC()
			}
			return get(fanOutTestKeyCutPointA)
		},
		fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyI),
	}, fanOutTestKeyRoot)
	require.NoError(t, err)
	require.Equal(t, uint32(5), value)
	require.NotContains(t, evaluations, uint32(fanOutTestKeyCutPointA))
	require.Equal(t, 1, h.taskEvaluations[fanOutTestKeyCutPointA])
}

func TestFanOutLocalWorkNotTaken(t *testing.T) {
	// If other builders don't start any tasks, every cut point
	// should be evaluated as early as would have been the case
	// otherwise. Cut points only complete if as many of them are
	// being evaluated as possible, and at least one task has been
	// created.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	const cutPointsCount, localConcurrency = 17, 4
	var lock sync.Mutex
	startedCount := 0
	wakeup := sync.NewCond(&lock)
	taskCreated := make(chan struct{})
	var taskCreatedOnce sync.Once
	functions := fanOutTestFunctions{}
	var cutPoints []uint32
	for i := range uint32(cutPointsCount) {
		cutPoint := cacheTestCutPointKeyBase + 100 + i
		cutPoints = append(cutPoints, cutPoint)
		functions[cutPoint] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			lock.Lock()
			startedCount++
			wakeup.Broadcast()
			for wave := (startedCount + localConcurrency - 1) / localConcurrency; startedCount < min(cutPointsCount, wave*localConcurrency); {
				wakeup.Wait()
			}
			lock.Unlock()
			<-taskCreated
			return get(fanOutTestKeyI)
		}
	}
	functions[fanOutTestKeyRoot] = fanOutTestSum(cutPoints...)

	h := newFanOutTestHarness(t, localConcurrency, func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
		taskCreatedOnce.Do(func() { close(taskCreated) })
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	})
	value, evaluations, err := h.buildCutPoints(ctx, functions, fanOutTestKeyRoot)
	require.NoError(t, err)
	require.Equal(t, uint32(5*cutPointsCount), value)
	for _, cutPoint := range cutPoints {
		require.Equal(t, 1, evaluations[cutPoint])
	}
	require.NotEmpty(t, h.tasks)
}

func TestFanOutTaskNotCompleted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	functions := fanOutTestFunctions{
		fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyI),
	}

	t.Run("Lost", func(t *testing.T) {
		// If a builder that evaluates cut points disappears,
		// let others evaluate the cut points at most once more.
		h := newFanOutTestHarness(t, 4, func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			task.reportExecuting()
			return nil, status.Error(codes.Unavailable, "Worker disappeared")
		})
		h.leaveCutPointsToOthers = true
		value, evaluations, err := h.buildCutPoints(ctx, functions, fanOutTestKeyCutPointA)
		require.NoError(t, err)
		require.Equal(t, uint32(5), value)
		require.Equal(t, 1, evaluations[fanOutTestKeyCutPointA])
		require.Equal(t, 2, h.getTasksCount(fanOutTestKeyCutPointA))
	})

	t.Run("StartedTooLate", func(t *testing.T) {
		// Builders don't evaluate cut points if a task is
		// started after its deadline. If the build still waits
		// for the task, this should be treated in the same way.
		h := newFanOutTestHarness(t, 4, nil)
		h.runner = func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			task.reportExecuting()
			if h.getTotalTasksCount() == 1 {
				return model_evaluation.NewFailedTaskResultForTesting(status.Error(codes.DeadlineExceeded, "Evaluation was started after the deadline")), nil
			}
			return task.evaluate(ctx)
		}
		h.leaveCutPointsToOthers = true
		value, evaluations, err := h.buildCutPoints(ctx, functions, fanOutTestKeyCutPointA)
		require.NoError(t, err)
		require.Equal(t, uint32(5), value)
		require.NotContains(t, evaluations, uint32(fanOutTestKeyCutPointA))
		require.Equal(t, 2, h.getTasksCount(fanOutTestKeyCutPointA))
	})

	t.Run("Refused", func(t *testing.T) {
		// The certificate is only validated after the task has been
		// assigned to a builder.
		h := newFanOutTestHarness(t, 4, func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			task.reportExecuting()
			return nil, status.Error(codes.PermissionDenied, "Certificate not accepted")
		})
		h.leaveCutPointsToOthers = true
		value, _, err := h.buildCutPoints(ctx, fanOutTestFunctions{
			fanOutTestKeyCutPointA: fanOutTestSum(fanOutTestKeyCutPointB),
			fanOutTestKeyCutPointB: fanOutTestSum(fanOutTestKeyI),
		}, fanOutTestKeyCutPointA)
		require.NoError(t, err)
		require.Equal(t, uint32(5), value)
		require.Len(t, h.tasks, 1)
	})

	t.Run("NotFound", func(t *testing.T) {
		// If a cut point is reported as being evaluated, but
		// its value can't be obtained, it should be evaluated
		// by the build.
		h := newFanOutTestHarness(t, 4, func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			return &model_evaluation.FanOutTaskResultForTesting{}, nil
		})
		h.leaveCutPointsToOthers = true
		notFoundBefore := getFanOutCutPointsNotFoundCount(t)
		value, evaluations, err := h.buildCutPoints(ctx, functions, fanOutTestKeyCutPointA)
		require.NoError(t, err)
		require.Equal(t, uint32(5), value)
		require.Equal(t, 1, evaluations[fanOutTestKeyCutPointA])
		require.Equal(t, 1, h.getTasksCount(fanOutTestKeyCutPointA))
		require.Equal(t, notFoundBefore+1, getFanOutCutPointsNotFoundCount(t))
	})
}

func TestFanOutIdenticalResults(t *testing.T) {
	// Results that are stored and returned should not depend on which
	// builders evaluate cut points. Use layers of cut points that
	// depend on cut points in previous layers, both directly and
	// through other keys.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	const layersCount, layerSize = 6, 12
	random := rand.New(rand.NewPCG(1, 2))
	functions := fanOutTestFunctions{}
	var hoistedKeys, previousLayer []uint32
	for layer := range uint32(layersCount) {
		var currentLayer []uint32
		for i := range uint32(layerSize) {
			offset := 10000 + layer*layerSize + i
			cutPoint, intermediate, impure := cacheTestCutPointKeyBase+offset, offset, cacheTestImpureKeyBase+offset
			functions[impure] = fanOutTestSum(fanOutTestKeyI)
			dependencies := []uint32{fanOutTestKeyI}
			if i%4 == 0 {
				dependencies = append(dependencies, impure)
			}
			for range 2 {
				if len(previousLayer) > 0 {
					dependencies = append(dependencies, previousLayer[random.IntN(len(previousLayer))])
				}
			}
			functions[intermediate] = fanOutTestSum(dependencies...)
			functions[cutPoint] = fanOutTestSum(dependencies[len(dependencies)-1], intermediate)
			if i%3 == 0 {
				hoistedKeys = append(hoistedKeys, cutPoint)
			}
			currentLayer = append(currentLayer, cutPoint)
		}
		previousLayer = currentLayer
	}
	functions[fanOutTestKeyRoot] = fanOutTestSum(previousLayer...)

	hSingle := newCacheTestHarness(t)
	hSingle.hoistedKeys = hoistedKeys
	expectedValue, _ := hSingle.build(ctx, t, functions, fanOutTestOverrides, fanOutTestKeyRoot)

	check := func(t *testing.T, h *fanOutTestHarness) {
		h.hoistedKeys = hoistedKeys
		value, _, err := h.buildCutPoints(ctx, functions, fanOutTestKeyRoot)
		require.NoError(t, err)
		require.Equal(t, expectedValue, value)
		require.Equal(t, hSingle.storage.tags, h.storage.tags)
		require.Equal(t, hSingle.evaluations.Message, h.evaluations.Message)
		require.Equal(t, hSingle.evaluations.OutgoingReferences, h.evaluations.OutgoingReferences)
	}
	t.Run("AllCutPoints", func(t *testing.T) {
		h := newFanOutTestHarness(t, 4, runImmediately)
		h.leaveCutPointsToOthers = true
		check(t, h)
		require.NotEmpty(t, h.tasks)
	})
	for _, heapBytes := range []uint64{1000, 3000} {
		t.Run(fmt.Sprintf("SessionsHeapBytes%d", heapBytes), func(t *testing.T) {
			// If the heap exceeds the budget, no sessions
			// should be reused. This should not affect the
			// results.
			h := newFanOutTestHarness(t, 4, runImmediately)
			h.leaveCutPointsToOthers = true
			h.maximumTaskSize = 5
			sessions := model_evaluation.NewSessionCacheForTesting(
				clock.SystemClock,
				time.Hour,
				/* heapBudgetBytes = */ 2000,
				func(collectGarbage bool) uint64 { return heapBytes },
			)
			h.sessions = &sessions
			check(t, h)
			require.Equal(t, heapBytes < 2000, h.sessionsReusedCount > 0)
			sessions.DropAll()
		})
	}
	for i := range uint64(20) {
		t.Run(fmt.Sprintf("Random%d", i), func(t *testing.T) {
			random := rand.New(rand.NewPCG(i, i))
			h := newFanOutTestHarness(t, 1+random.Uint32N(3), runImmediately)
			h.maximumTaskSize = 1 + random.Uint32N(10)
			h.maximumConcurrentTasks = 1 + random.Uint32N(5)
			check(t, h)
		})
	}
}

// waitForFanOutImpureResults blocks until values have been compared with a
// given outcome. If it takes too long, it returns, so that assertions of
// the test fail.
func waitForFanOutImpureResults(t *testing.T, outcome string, before float64) {
	for i := 0; i < 10000 && getFanOutMetric(t, "impure_results_total", outcome) == before; i++ {
		time.Sleep(time.Millisecond)
	}
}

func TestFanOutImpureResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// A and B both depend on K, which yields a different value every
	// time it is evaluated. Let two builders evaluate them at the same
	// time, so that neither of them can use the value of the other. The
	// runner does not restart tasks, meaning that they always complete
	// using their own value.
	const keyK = cacheTestImpureKeyBase + 1
	newHarness := func(t *testing.T) (*fanOutTestHarness, fanOutTestFunctions) {
		var lock sync.Mutex
		evaluationsOfK := uint32(0)
		var bothEvaluatingK sync.WaitGroup
		bothEvaluatingK.Add(2)
		functions := fanOutTestFunctions{
			fanOutTestKeyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, okA := get(fanOutTestKeyCutPointA)
				b, okB := get(fanOutTestKeyCutPointB)
				return 1000*a + b, okA && okB
			},
			fanOutTestKeyCutPointA: fanOutTestSum(keyK),
			fanOutTestKeyCutPointB: fanOutTestSum(keyK),
			keyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				if _, ok := get(fanOutTestKeyI); !ok {
					return 0, false
				}
				lock.Lock()
				evaluationsOfK++
				value := evaluationsOfK
				lock.Unlock()
				if value <= 2 {
					bothEvaluatingK.Done()
					bothEvaluatingK.Wait()
				}
				return value, true
			},
		}
		h := newFanOutTestHarness(t, 4, runImmediately)
		h.leaveCutPointsToOthers = true
		h.maximumTaskSize = 1
		return h, functions
	}

	t.Run("DifferentOutcome", func(t *testing.T) {
		// Evaluation should be restarted once. Afterwards, A and B
		// should have been evaluated using the same value of K.
		h, functions := newHarness(t)
		// Let the build complete after values have been compared.
		// If it completes before that, it doesn't need to be
		// restarted, as it only used a single value of K.
		differentBefore := getFanOutMetric(t, "impure_results_total", "different_outcome")
		computeRoot := functions[fanOutTestKeyRoot]
		functions[fanOutTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			value, ok := computeRoot(get)
			if ok {
				waitForFanOutImpureResults(t, "different_outcome", differentBefore)
			}
			return value, ok
		}
		value, _, err := h.buildCutPoints(ctx, functions, fanOutTestKeyRoot)
		require.NoError(t, err)
		require.Contains(t, []uint32{1001, 2002}, value)
		require.Equal(t, 2, h.attempts)
		// The conflict may also be observed when the build obtains
		// the value of K from the cache.
		require.Greater(t, getFanOutMetric(t, "impure_results_total", "different_outcome"), differentBefore)
		require.Equal(t, 2, h.taskEvaluations[keyK])
	})

	t.Run("SameOutcome", func(t *testing.T) {
		// Evaluation should not be restarted. Whether comparing
		// outcomes requires values of other keys should not matter.
		h, functions := newHarness(t)
		h.compareOutcomes = func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
			if _, ok := get(fanOutTestKeyP); !ok {
				return model_evaluation.OutcomeDifferent, model_evaluation.ErrMissingDependency
			}
			return model_evaluation.OutcomeSame, nil
		}
		functions[fanOutTestKeyP] = fanOutTestSum(fanOutTestKeyI)
		// Let the build complete after values have been compared.
		sameBefore := getFanOutMetric(t, "impure_results_total", "same_outcome")
		computeRoot := functions[fanOutTestKeyRoot]
		functions[fanOutTestKeyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			value, ok := computeRoot(get)
			if ok {
				waitForFanOutImpureResults(t, "same_outcome", sameBefore)
			}
			return value, ok
		}
		_, _, err := h.buildCutPoints(ctx, functions, fanOutTestKeyRoot)
		require.NoError(t, err)
		require.Equal(t, 1, h.attempts)
	})

	// Let the build evaluate K at the same time as a task that evaluates
	// A. The value of the task is the one that storage keeps. Values of
	// at least 100 describe failures.
	buildWithLocalK := func(t *testing.T, valueOfTask, valueOfBuild uint32, outcome string, configure func(h *fanOutTestHarness)) (*fanOutTestHarness, uint32) {
		buildEvaluatingK := make(chan struct{})
		functionsOfTask := fanOutTestFunctions{
			fanOutTestKeyCutPointA: fanOutTestSum(keyK),
			keyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				_, ok := get(fanOutTestKeyI)
				return valueOfTask, ok
			},
		}
		h := newFanOutTestHarness(t, 4, nil)
		h.leaveCutPointsToOthers = true
		h.compareOutcomes = func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
			if own < 100 && kept >= 100 {
				return model_evaluation.OutcomeKeptFailure, nil
			}
			return model_evaluation.OutcomeDifferent, nil
		}
		h.runner = func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			task.reportExecuting()
			<-buildEvaluatingK
			h.taskFunctions = functionsOfTask
			return task.evaluate(ctx)
		}
		var evaluatingOnce sync.Once
		comparedBefore := getFanOutMetric(t, "impure_results_total", outcome)
		if configure != nil {
			configure(h)
		}
		value, _, err := h.buildCutPoints(ctx, fanOutTestFunctions{
			fanOutTestKeyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				// Don't complete until values were compared.
				k, okK := get(keyK)
				a, okA := get(fanOutTestKeyCutPointA)
				if okK && okA {
					waitForFanOutImpureResults(t, outcome, comparedBefore)
				}
				return 1000*a + k, okK && okA
			},
			fanOutTestKeyCutPointA: fanOutTestSum(keyK),
			fanOutTestKeyP:         fanOutTestSum(fanOutTestKeyI),
			keyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				if _, ok := get(fanOutTestKeyI); !ok {
					return 0, false
				}
				evaluatingOnce.Do(func() { close(buildEvaluatingK) })
				for !model_evaluation.IsImpureResultRecordedForTesting(h.recursiveComputer) {
					time.Sleep(time.Millisecond)
				}
				return valueOfBuild, true
			},
		}, fanOutTestKeyRoot)
		require.NoError(t, err)
		require.Greater(t, getFanOutMetric(t, "impure_results_total", outcome), comparedBefore)
		return h, value
	}

	t.Run("SameOutcomeValueOfBuild", func(t *testing.T) {
		// The value of the task is known by the time the build
		// starts to use its own. These should be compared, even
		// though P, which is needed to do so, is not needed for
		// anything else.
		h, value := buildWithLocalK(t, 2, 1, "same_outcome", func(h *fanOutTestHarness) {
			h.compareOutcomes = func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
				if _, ok := get(fanOutTestKeyP); !ok {
					return model_evaluation.OutcomeDifferent, model_evaluation.ErrMissingDependency
				}
				return model_evaluation.OutcomeSame, nil
			}
		})
		require.Equal(t, uint32(1001), value)
		require.Equal(t, 1, h.attempts)
	})

	t.Run("OtherBuilderFailure", func(t *testing.T) {
		// If the build obtained a successful outcome, it should
		// continue to use it, even though storage kept a failure.
		h, value := buildWithLocalK(t, 100, 1, "kept_failure", nil)
		require.Equal(t, uint32(1001), value)
		require.Equal(t, 1, h.attempts)
	})

	// Return a function for K that yields a value describing a success,
	// while another build writes one that describes a failure first.
	newComputeKNotKept := func(t *testing.T, h *fanOutTestHarness) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		var otherBuildOnce sync.Once
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			if _, ok := get(fanOutTestKeyI); !ok {
				return 0, false
			}
			otherBuildOnce.Do(func() {
				if _, _, err := newCacheTestHarnessWithStorage(h.storage).tryBuild(ctx, fanOutTestFunctions{
					keyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
						_, ok := get(fanOutTestKeyI)
						return 100, ok
					},
				}, fanOutTestOverrides, keyK); err != nil {
					t.Errorf("Other build failed: %s", err)
				}
			})
			return 1, true
		}
	}

	t.Run("CutPointFailure", func(t *testing.T) {
		// The build uses a value of K that storage did not keep,
		// while the task uses the one that was kept, causing A to
		// fail. The build should not fail.
		h := newFanOutTestHarness(t, 4, nil)
		h.leaveCutPointsToOthers = true
		var isTaskEvaluating atomic.Bool
		h.getFailure = func(key uint32) error {
			if key == fanOutTestKeyCutPointA && isTaskEvaluating.Load() {
				return errors.New("K describes a failure")
			}
			return nil
		}
		h.compareOutcomes = func(get func(uint32) (uint32, bool), own, kept uint32) (model_evaluation.OutcomeComparison, error) {
			if own < 100 && kept >= 100 {
				return model_evaluation.OutcomeKeptFailure, nil
			}
			return model_evaluation.OutcomeDifferent, nil
		}
		h.runner = func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			task.reportExecuting()
			isTaskEvaluating.Store(true)
			defer isTaskEvaluating.Store(false)
			return task.evaluate(ctx)
		}
		value, evaluations, err := h.buildCutPoints(ctx, fanOutTestFunctions{
			fanOutTestKeyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				k, ok := get(keyK)
				if !ok {
					return 0, false
				}
				a, ok := get(fanOutTestKeyCutPointA)
				return 1000*a + k, ok
			},
			fanOutTestKeyCutPointA: fanOutTestSum(keyK),
			keyK:                   newComputeKNotKept(t, h),
		}, fanOutTestKeyRoot)
		require.NoError(t, err)
		require.Equal(t, uint32(1001), value)
		require.Equal(t, 1, h.attempts)
		require.Equal(t, 1, h.getTasksCount(fanOutTestKeyCutPointA))
		require.Equal(t, 1, evaluations[fanOutTestKeyCutPointA])
	})

	t.Run("ValueNotKept", func(t *testing.T) {
		// Another build writes a failure while a task evaluates
		// K. As the task uses its own value, so should the build.
		// Otherwise it would not be able to find A.
		h := newFanOutTestHarness(t, 4, runImmediately)
		h.leaveCutPointsToOthers = true
		value, evaluations, err := h.buildCutPoints(ctx, fanOutTestFunctions{
			fanOutTestKeyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, ok := get(fanOutTestKeyCutPointA)
				if !ok {
					return 0, false
				}
				k, ok := get(keyK)
				return 1000*a + k, ok
			},
			fanOutTestKeyCutPointA: fanOutTestSum(keyK),
			keyK:                   newComputeKNotKept(t, h),
		}, fanOutTestKeyRoot)
		require.NoError(t, err)
		require.Equal(t, uint32(1001), value)
		require.Equal(t, 1, h.attempts)
		require.NotContains(t, evaluations, uint32(fanOutTestKeyCutPointA))
	})

	t.Run("OtherBuilderSuccess", func(t *testing.T) {
		// In the opposite case evaluation should be restarted, so
		// that it uses the successful outcome.
		h, value := buildWithLocalK(t, 1, 100, "different_outcome", nil)
		require.Equal(t, uint32(1001), value)
		require.Equal(t, 2, h.attempts)
	})

	t.Run("TaskOfPreviousAttempt", func(t *testing.T) {
		// Tasks that are executing when evaluation is restarted
		// should be cancelled, and not prevent tasks from being
		// created after evaluation is restarted.
		h, functions := newHarness(t)
		h.maximumConcurrentTasks = 3
		functions[fanOutTestKeyRoot] = fanOutTestSum(fanOutTestKeyCutPointA, fanOutTestKeyCutPointB, fanOutTestKeyCutPointC)
		functions[fanOutTestKeyCutPointC] = fanOutTestSum(fanOutTestKeyI)
		cancelled := make(chan struct{})
		cExecuting := make(chan struct{})
		h.runner = func(ctx context.Context, task *fanOutTestRunnerTask) (*model_evaluation.FanOutTaskResultForTesting, error) {
			if task.contains(fanOutTestKeyCutPointC) {
				task.reportExecuting()
				if h.getTasksCount(fanOutTestKeyCutPointC) == 1 {
					close(cExecuting)
					<-ctx.Done()
					close(cancelled)
					return nil, status.FromContextError(ctx.Err()).Err()
				}
				return task.evaluate(ctx)
			}
			task.reportExecuting()
			<-cExecuting
			return task.evaluate(ctx)
		}
		value, evaluations, err := h.buildCutPoints(ctx, functions, fanOutTestKeyRoot)
		require.NoError(t, err)
		require.Contains(t, []uint32{7, 9}, value)
		require.Equal(t, 2, h.attempts)
		require.NotContains(t, evaluations, uint32(fanOutTestKeyCutPointC))
		<-cancelled
	})
}

func TestShouldFanOut(t *testing.T) {
	// Cut points should only be evaluated by other builders if the
	// client provides a set of hoisted keys, even if the set is
	// empty.
	options := &model_evaluation.FanOutOptions{}
	hoistedKeys := model_evaluation.NewHoistedKeys(nil)
	require.True(t, model_evaluation.ShouldFanOutForTesting(options, hoistedKeys))
	require.False(t, model_evaluation.ShouldFanOutForTesting(options, nil))
	require.False(t, model_evaluation.ShouldFanOutForTesting(nil, hoistedKeys))
}
