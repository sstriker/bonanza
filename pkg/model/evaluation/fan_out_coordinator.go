package evaluation

import (
	"bytes"
	"context"
	"errors"
	"log"
	"slices"
	"sync"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_tag "bonanza.build/pkg/model/tag"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"
	bonanza_sync "bonanza.build/pkg/sync"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// fanOutProbeTime is the amount of time to wait for another
	// builder to start a task. If none does, it is assumed that all
	// of them are busy.
	fanOutProbeTime = 5 * time.Second

	// The amount of time to wait after a task was not started before
	// trying to use more builders. It is doubled every time this
	// happens again, up to the maximum.
	fanOutMinimumRetryInterval = 5 * time.Second
	fanOutMaximumRetryInterval = time.Minute

	// fanOutHeapPollInterval is the interval at which the size of the
	// heap is compared against its budget.
	fanOutHeapPollInterval = time.Second

	// fanOutMaximumLostTasks is the number of times a cut point may
	// be part of a task that did not run to completion before this
	// builder evaluates it itself.
	fanOutMaximumLostTasks = 2
)

var (
	fanOutPrometheusMetrics sync.Once

	fanOutTasksTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fan_out_tasks_total",
			Help:      "Number of tasks that were submitted to let other builders evaluate cut points, partitioned by whether the task completed, failed because one of its keys failed to evaluate, was abandoned because no builder started it in time, was lost, or was refused.",
		},
		[]string{"outcome"},
	)
	fanOutTasksCompleted = fanOutTasksTotal.WithLabelValues("completed")
	fanOutTasksFailed    = fanOutTasksTotal.WithLabelValues("failed")
	fanOutTasksAbandoned = fanOutTasksTotal.WithLabelValues("abandoned")
	fanOutTasksLost      = fanOutTasksTotal.WithLabelValues("lost")
	fanOutTasksRefused   = fanOutTasksTotal.WithLabelValues("refused")

	fanOutCutPointsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fan_out_cut_points_total",
			Help:      "Number of cut points that were part of tasks that other builders completed, partitioned by whether they were evaluated, or are waiting for other cut points.",
		},
		[]string{"outcome"},
	)
	fanOutCutPointsEvaluated = fanOutCutPointsTotal.WithLabelValues("evaluated")
	fanOutCutPointsWaiting   = fanOutCutPointsTotal.WithLabelValues("waiting")

	fanOutImpureResultsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fan_out_impure_results_total",
			Help:      "Number of values of keys of functions that are not pure that were used by other builders while evaluating cut points, partitioned by whether the build had not used a value yet, used one having the same reference, one describing the same outcome, a different one, a failure while its own describes a success, or one that could not be compared.",
		},
		[]string{"outcome"},
	)
	fanOutImpureResultsNew              = fanOutImpureResultsTotal.WithLabelValues("new")
	fanOutImpureResultsSameReference    = fanOutImpureResultsTotal.WithLabelValues("same_reference")
	fanOutImpureResultsSameOutcome      = fanOutImpureResultsTotal.WithLabelValues("same_outcome")
	fanOutImpureResultsDifferentOutcome = fanOutImpureResultsTotal.WithLabelValues("different_outcome")
	fanOutImpureResultsKeptFailure      = fanOutImpureResultsTotal.WithLabelValues("kept_failure")
	fanOutImpureResultsComparisonFailed = fanOutImpureResultsTotal.WithLabelValues("comparison_failed")

	fanOutDuplicateCutPointsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fan_out_duplicate_cut_points_total",
			Help:      "Number of cut points that this builder started to evaluate while a task containing them was queued, and that task was subsequently started by another builder.",
		},
	)
	fanOutCutPointsNotFoundTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fan_out_cut_points_not_found_total",
			Help:      "Number of cut points that other builders evaluated, but for which no value could be obtained from the cache.",
		},
	)
	fanOutOverBudgetCutPointsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fan_out_over_budget_cut_points_total",
			Help:      "Number of cut points that this builder evaluated even though its heap exceeded the budget, because no other builders were available.",
		},
	)
)

func registerFanOutMetrics() {
	fanOutPrometheusMetrics.Do(func() {
		prometheus.MustRegister(fanOutTasksTotal)
		prometheus.MustRegister(fanOutCutPointsTotal)
		prometheus.MustRegister(fanOutImpureResultsTotal)
		prometheus.MustRegister(fanOutDuplicateCutPointsTotal)
		prometheus.MustRegister(fanOutCutPointsNotFoundTotal)
		prometheus.MustRegister(fanOutOverBudgetCutPointsTotal)
	})
}

// fanOutTaskRunner lets another builder evaluate cut points.
type fanOutTaskRunner[TReference object.BasicReference] interface {
	// runTask evaluates a set of keys on another builder.
	// reportExecuting must be called once a builder starts doing so.
	// If no builder does so before the deadline, the context is
	// cancelled.
	runTask(ctx context.Context, keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], deadline time.Time, reportExecuting func()) (*fanOutTaskResult[TReference], error)
}

// fanOutLimits contains limits on the use of resources when other
// builders evaluate cut points, and on how long to wait for them.
type fanOutLimits struct {
	maximumConcurrentTasks uint32
	maximumTaskSize        uint32
	// The size of the heap above which this builder no longer
	// evaluates cut points itself. If zero, there is no limit.
	heapBudgetBytes uint64

	probeTime            time.Duration
	minimumRetryInterval time.Duration
	maximumRetryInterval time.Duration
}

// fanOutCoordinator contains the state that RecursiveComputer needs to
// let other builders evaluate cut points. All fields are protected by
// the lock of the RecursiveComputer.
//
// Potential cut points whose values are not present in the cache are
// stored in a separate list of the evaluation queue. Goroutines of this
// builder take cut points from the front of the list, while a
// dispatcher creates tasks from ones at the back. Tasks are only
// created for cut points that can't be evaluated by this builder right
// away. As cut points remain in the list until another builder starts
// the task, evaluation is not slowed down if there are none.
type fanOutCoordinator[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	runner fanOutTaskRunner[TReference]
	limits fanOutLimits
	clock  clock.Clock

	nextQueueSequenceNumber uint64
	// Queues that contained cut points at any point.
	queues []*RecursiveComputerEvaluationQueue[TReference, TMetadata]
	// Cut points that are being evaluated by other builders.
	delegatedKeys keyStateList[TReference, TMetadata]

	// Woken up if a task may need to be created.
	wait bonanza_sync.ConditionVariable
	// The number of tasks that may exist. This number is increased if
	// tasks are started quickly, and decreased if they are not.
	slots               uint32
	queuedTasksCount    uint32
	executingTasksCount uint32
	// Set if tasks were recently not started in time. While this is
	// the case, the number of slots is not increased.
	isBackingOff  bool
	retryInterval time.Duration
	// Set if no task was started since one was abandoned. In contrast
	// to isBackingOff, this remains set while waiting for the next task
	// to be started.
	noBuildersAvailable bool
	// Set if other builders refuse to evaluate cut points.
	refused bool

	// Values used by different builders that still need to be
	// compared, and a condition variable that is woken up if there are
	// any.
	conflicts     []impureResultConflict[TReference, TMetadata]
	conflictsWait bonanza_sync.ConditionVariable

	// Set once the heap exceeded its budget. As memory is only
	// released when evaluation completes, this is never undone.
	isOverHeapBudget bool
}

type fanOutTaskState int

const (
	fanOutTaskStateQueued fanOutTaskState = iota
	fanOutTaskStateExecuting
	fanOutTaskStateAbandoned
)

// fanOutTask is a set of cut points that another builder is requested
// to evaluate.
type fanOutTask[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	keyStates []*KeyState[TReference, TMetadata]
	state     fanOutTaskState
}

// cutPointDelegation contains the state of a cut point that is offered
// to other builders.
type cutPointDelegation[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// The task that the cut point is a part of. It is cleared if
	// this builder starts to evaluate the cut point.
	task *fanOutTask[TReference, TMetadata]
	// The number of tasks containing the cut point that did not run
	// to completion.
	lostTasksCount int
	// Whether another builder reported that it evaluated the cut
	// point.
	reportedEvaluated bool
	// Whether another builder reported that the cut point needs a
	// cut point that this builder already evaluated.
	reportedEvaluatedNeed bool
}

// setFanOutCoordinator permits cut points to be evaluated by other
// builders. It must be called before requesting any keys.
func (rc *RecursiveComputer[TReference, TMetadata]) setFanOutCoordinator(runner fanOutTaskRunner[TReference], limits fanOutLimits) {
	registerFanOutMetrics()
	rc.setFanOutRole(fanOutRoleCoordinator)
	c := &fanOutCoordinator[TReference, TMetadata]{
		runner:        runner,
		limits:        limits,
		clock:         rc.clock,
		slots:         min(1, limits.maximumConcurrentTasks),
		retryInterval: limits.minimumRetryInterval,
	}
	c.delegatedKeys.init()
	rc.fanOutCoordinator = c
}

// getDelegatedKeysCountLocked returns the number of cut points that are
// being evaluated by other builders.
func (rc *RecursiveComputer[TReference, TMetadata]) getDelegatedKeysCountLocked() uint64 {
	if rc.fanOutCoordinator == nil {
		return 0
	}
	return rc.fanOutCoordinator.delegatedKeys.count
}

// enqueueCutPointForDelegationLocked makes a potential cut point
// available for evaluation by both this builder and others. It returns
// false if this builder needs to evaluate the cut point.
func (rc *RecursiveComputer[TReference, TMetadata]) enqueueCutPointForDelegationLocked(ks *KeyState[TReference, TMetadata]) bool {
	c := rc.fanOutCoordinator
	if ks.delegation != nil && ks.delegation.reportedEvaluated {
		// Another builder evaluated the cut point, but its
		// value can't be obtained from the cache. This may, for
		// example, happen if this builder used different values
		// for keys of functions that are not pure. As the same
		// would happen again, evaluate the cut point here.
		fanOutCutPointsNotFoundTotal.Inc()
		ks.evaluateCutPointLocally = true
		return false
	}

	rceq := ks.keyType.evaluationQueue
	if !slices.Contains(c.queues, rceq) {
		c.queues = append(c.queues, rceq)
	}
	rceq.cutPointKeys.pushLast(ks)
	rc.evaluatableKeysCount++
	rceq.queuedKeysWait.Broadcast()
	rc.maybeWakeUpDispatcherLocked(rceq)
	return true
}

// canTakeCutPointLocked returns whether a goroutine that evaluates keys
// that are part of a queue may evaluate a cut point.
func (rc *RecursiveComputer[TReference, TMetadata]) canTakeCutPointLocked(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) bool {
	return !rceq.cutPointKeys.empty() && rc.fanOutCoordinator.canEvaluateCutPointsLocally()
}

// canEvaluateCutPointsLocally returns whether this builder may evaluate
// cut points itself. If this requires too much memory, they are left
// for others to evaluate, unless there are no others.
func (c *fanOutCoordinator[TReference, TMetadata]) canEvaluateCutPointsLocally() bool {
	return !c.isOverHeapBudget || c.refused || ((c.isBackingOff || c.noBuildersAvailable) && c.executingTasksCount == 0)
}

// takeCutPointLocked removes the first cut point from a queue, so that
// it can be evaluated by this builder. If the cut point is part of a
// task that has not been started yet, it may be evaluated twice.
func (rc *RecursiveComputer[TReference, TMetadata]) takeCutPointLocked(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) *KeyState[TReference, TMetadata] {
	ks := rceq.cutPointKeys.popFirst()
	if ks.delegation != nil && ks.delegation.task != nil {
		ks.delegation.task = nil
		rceq.offeredCutPointsCount--
	}
	if rc.fanOutCoordinator.isOverHeapBudget {
		fanOutOverBudgetCutPointsTotal.Inc()
	}
	return ks
}

// getSurplusCutPointsCount returns the number of cut points in a queue
// that are not part of a task, and that this builder is not able to
// evaluate right away.
func (c *fanOutCoordinator[TReference, TMetadata]) getSurplusCutPointsCount(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) uint64 {
	cutPointsCount := rceq.cutPointKeys.count - rceq.offeredCutPointsCount
	if !c.canEvaluateCutPointsLocally() {
		return cutPointsCount
	}
	keysCount := rceq.queuedKeys.count + cutPointsCount
	if keysCount <= rceq.idleGoroutinesCount {
		return 0
	}
	return min(cutPointsCount, keysCount-rceq.idleGoroutinesCount)
}

// getFreeSlotsCount returns the number of tasks that may be created.
func (c *fanOutCoordinator[TReference, TMetadata]) getFreeSlotsCount() uint32 {
	if tasksCount := c.queuedTasksCount + c.executingTasksCount; !c.refused && c.slots > tasksCount {
		return c.slots - tasksCount
	}
	return 0
}

func (rc *RecursiveComputer[TReference, TMetadata]) maybeWakeUpDispatcherLocked(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) {
	if c := rc.fanOutCoordinator; c.getFreeSlotsCount() > 0 && c.getSurplusCutPointsCount(rceq) > 0 {
		c.wait.Broadcast()
	}
}

// wakeUpAllLocked is called if a change is made that may affect whether
// this builder may evaluate cut points.
func (c *fanOutCoordinator[TReference, TMetadata]) wakeUpAllLocked() {
	c.wait.Broadcast()
	for _, rceq := range c.queues {
		rceq.queuedKeysWait.Broadcast()
	}
}

// dispatchTasks creates tasks that let other builders evaluate cut
// points, until the context is cancelled.
func (rc *RecursiveComputer[TReference, TMetadata]) dispatchTasks(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
	if rc.fanOutCoordinator.limits.heapBudgetBytes > 0 {
		siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			rc.monitorHeap(ctx)
			return nil
		})
	}
	siblingsGroup.Go(rc.compareFanOutImpureResults)
	for {
		task := rc.createNextTask(ctx)
		if task == nil {
			return nil
		}
		siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			rc.runTask(ctx, task)
			return nil
		})
	}
}

// sleep for a given amount of time. It returns false if the context is
// cancelled.
func (c *fanOutCoordinator[TReference, TMetadata]) sleep(ctx context.Context, d time.Duration) bool {
	timer, timerChannel := c.clock.NewTimer(d)
	select {
	case <-timerChannel:
		return true
	case <-ctx.Done():
		timer.Stop()
		return false
	}
}

// monitorHeap waits until the size of the heap exceeds the budget. From
// that point on, this builder leaves cut points for others to evaluate.
//
// The size of the heap is only known at the end of garbage collection
// cycles. Ignore sizes that may include objects of previous builds. As a
// cycle may already be in progress, this requires two of them to complete.
func (rc *RecursiveComputer[TReference, TMetadata]) monitorHeap(ctx context.Context) {
	c := rc.fanOutCoordinator
	initialCycles := getGarbageCollectionCycles()
	for getGarbageCollectionCycles() < initialCycles+2 || getLiveHeapBytes() <= c.limits.heapBudgetBytes {
		if !c.sleep(ctx, fanOutHeapPollInterval) {
			return
		}
	}
	rc.lock.Lock()
	c.isOverHeapBudget = true
	c.wakeUpAllLocked()
	rc.lock.Unlock()
}

// createNextTask blocks until there are cut points that this builder is
// unable to evaluate right away, and another task may be created. It
// returns nil if no more tasks should be created.
//
// Tasks are kept small if there are few cut points. As cut points that
// are queued last are picked, they are the ones that this builder would
// evaluate last.
//
// TODO: Only a small number of cut points tends to be queued at the
// start of a build. Delaying the creation of tasks may lead to better
// batching.
func (rc *RecursiveComputer[TReference, TMetadata]) createNextTask(ctx context.Context) *fanOutTask[TReference, TMetadata] {
	c := rc.fanOutCoordinator
	rc.lock.Lock()
	for !rc.superseded && ctx.Err() == nil {
		if freeSlotsCount := uint64(c.getFreeSlotsCount()); freeSlotsCount > 0 {
			for _, rceq := range c.queues {
				surplusCutPointsCount := c.getSurplusCutPointsCount(rceq)
				if surplusCutPointsCount == 0 {
					continue
				}
				taskSize := min(uint64(c.limits.maximumTaskSize), (surplusCutPointsCount+freeSlotsCount-1)/freeSlotsCount)
				task := &fanOutTask[TReference, TMetadata]{
					keyStates: make([]*KeyState[TReference, TMetadata], 0, taskSize),
				}
				for ks := rceq.cutPointKeys.head.previousKey; ks != &rceq.cutPointKeys.head && uint64(len(task.keyStates)) < taskSize; ks = ks.previousKey {
					if ks.delegation == nil {
						ks.delegation = &cutPointDelegation[TReference, TMetadata]{}
					}
					if ks.delegation.task == nil {
						ks.delegation.task = task
						task.keyStates = append(task.keyStates, ks)
					}
				}
				rceq.offeredCutPointsCount += uint64(len(task.keyStates))
				c.queuedTasksCount++
				rc.lock.Unlock()
				return task
			}
		}
		if err := c.wait.Wait(ctx, &rc.lock); err != nil {
			return nil
		}
	}
	rc.lock.Unlock()
	return nil
}

// runTask lets another builder evaluate the cut points that are part of
// a task.
func (rc *RecursiveComputer[TReference, TMetadata]) runTask(ctx context.Context, task *fanOutTask[TReference, TMetadata]) {
	c := rc.fanOutCoordinator
	taskCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Stop waiting for the task if it isn't started in time. It may
	// still be started afterwards, because builders may pick up the
	// task before the scheduler removes it from its queue. Providing
	// a deadline prevents that builder from evaluating the cut
	// points.
	//
	// TODO: This includes the time it takes to write the action to
	// storage. If many results still need to be written, tasks may be
	// abandoned even though other builders are idle. As the deadline is
	// part of the action, it can't be based on when writing completes.
	deadline := c.clock.Now().Add(c.limits.probeTime)
	var probeGroup sync.WaitGroup
	probeCtx, cancelProbe := context.WithCancel(ctx)
	probeGroup.Go(func() {
		if c.sleep(probeCtx, c.limits.probeTime) && rc.setTaskAbandoned(task) {
			cancel()
		}
	})

	keys := make([]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], 0, len(task.keyStates))
	var result *fanOutTaskResult[TReference]
	var err error
	for _, ks := range task.keyStates {
		key, errKey := rc.GetKeyStateKeyMessage(taskCtx, ks)
		if errKey != nil {
			err = errKey
			break
		}
		keys = append(keys, key)
	}
	if err == nil {
		result, err = c.runner.runTask(taskCtx, keys, deadline, func() { rc.setTaskExecuting(task) })
		if err == nil {
			// The builder may have completed the task before
			// it was reported that it started.
			rc.setTaskExecuting(task)
		}
	}
	cancelProbe()
	probeGroup.Wait()
	if ctx.Err() != nil {
		return
	}

	if err != nil {
		if isRefusal(err) {
			rc.refuseTasks(err)
			rc.setTaskAbandoned(task)
		} else if rc.setTaskAbandoned(task) {
			log.Printf("Failed to let another builder evaluate cut points: %s", err)
		}
	}
	if isAbandoned := rc.completeTask(task, result, err); isAbandoned {
		// The task was not started in time. Only attempt to use
		// more builders after some time has passed.
		rc.lock.Lock()
		if c.isBackingOff {
			rc.lock.Unlock()
			return
		}
		c.isBackingOff = true
		retryInterval := c.retryInterval
		c.retryInterval = min(2*retryInterval, c.limits.maximumRetryInterval)
		c.wakeUpAllLocked()
		rc.lock.Unlock()

		if c.sleep(ctx, retryInterval) {
			rc.lock.Lock()
			c.isBackingOff = false
			c.slots = min(max(c.slots, c.executingTasksCount+1), c.limits.maximumConcurrentTasks)
			c.wakeUpAllLocked()
			rc.lock.Unlock()
		}
	}
}

// isRefusal returns whether an error indicates that other builders don't
// permit this builder to submit tasks.
func isRefusal(err error) bool {
	code := status.Code(err)
	return code == codes.PermissionDenied || code == codes.Unauthenticated
}

// refuseTasks is called if other builders don't permit this builder to
// submit tasks. As it is unlikely that this resolves itself, continue
// without letting other builders evaluate cut points.
func (rc *RecursiveComputer[TReference, TMetadata]) refuseTasks(err error) {
	c := rc.fanOutCoordinator
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if !c.refused {
		log.Printf("Other builders refuse to evaluate cut points, continuing without: %s", err)
		c.refused = true
		c.wakeUpAllLocked()
	}
}

// setTaskExecuting is called when another builder starts to evaluate the
// cut points of a task. From this point on, this builder no longer
// evaluates them.
func (rc *RecursiveComputer[TReference, TMetadata]) setTaskExecuting(task *fanOutTask[TReference, TMetadata]) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if task.state != fanOutTaskStateQueued {
		return
	}
	task.state = fanOutTaskStateExecuting

	c := rc.fanOutCoordinator
	c.queuedTasksCount--
	c.executingTasksCount++
	c.noBuildersAvailable = false
	if !c.isBackingOff {
		// There may be more builders that are idle.
		c.retryInterval = c.limits.minimumRetryInterval
		c.slots = min(c.slots+1, c.limits.maximumConcurrentTasks)
	}
	for _, ks := range task.keyStates {
		if ks.delegation.task == task {
			ks.keyType.evaluationQueue.cutPointKeys.remove(ks)
			ks.keyType.evaluationQueue.offeredCutPointsCount--
			rc.evaluatableKeysCount--
			c.delegatedKeys.pushLast(ks)
		} else {
			fanOutDuplicateCutPointsTotal.Inc()
		}
	}
	c.wakeUpAllLocked()
}

// setTaskAbandoned is called if a task was not started by another
// builder. It returns false if the task was started after all, or was
// already abandoned.
func (rc *RecursiveComputer[TReference, TMetadata]) setTaskAbandoned(task *fanOutTask[TReference, TMetadata]) bool {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if task.state != fanOutTaskStateQueued {
		return false
	}
	task.state = fanOutTaskStateAbandoned

	c := rc.fanOutCoordinator
	c.queuedTasksCount--
	c.slots = c.executingTasksCount
	c.noBuildersAvailable = true
	for _, ks := range task.keyStates {
		if ks.delegation.task == task {
			ks.delegation.task = nil
			ks.keyType.evaluationQueue.offeredCutPointsCount--
		}
	}
	return true
}

// completeTask processes the result of a task. It returns whether the task
// was abandoned.
func (rc *RecursiveComputer[TReference, TMetadata]) completeTask(task *fanOutTask[TReference, TMetadata], result *fanOutTaskResult[TReference], err error) bool {
	// Compute these without holding the lock.
	var neededKeyReferences []object.LocalReference
	if err == nil {
		neededKeyReferences = make([]object.LocalReference, 0, len(result.neededKeys))
		for _, key := range result.neededKeys {
			keyReference, errReference := model_core.ComputeTopLevelMessageReference(key, rc.referenceFormat)
			if errReference != nil {
				err = errReference
				break
			}
			neededKeyReferences = append(neededKeyReferences, keyReference)
		}
	}

	c := rc.fanOutCoordinator
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if task.state == fanOutTaskStateAbandoned {
		if c.refused {
			fanOutTasksRefused.Inc()
			return false
		}
		fanOutTasksAbandoned.Inc()
		return true
	}
	c.executingTasksCount--
	c.wakeUpAllLocked()
	if rc.superseded {
		return false
	}

	if err == nil {
		rc.checkFanOutImpureResultsLocked(result.impureResults)
	}

	// Obtain the cut points that this builder did not start to
	// evaluate before the task was started.
	var keyStates []*KeyState[TReference, TMetadata]
	for _, ks := range task.keyStates {
		if ks.delegation.task == task {
			ks.delegation.task = nil
			c.delegatedKeys.remove(ks)
			keyStates = append(keyStates, ks)
		}
	}
	if err != nil {
		if isRefusal(err) {
			// Builders only validate the certificate after
			// the scheduler assigned the task to them.
			fanOutTasksRefused.Inc()
		} else {
			fanOutTasksLost.Inc()
			log.Printf("Failed to let another builder evaluate cut points: %s", err)
		}
		rc.retryLostCutPointsLocked(keyStates)
	} else if result.failure != nil {
		fanOutTasksFailed.Inc()
		rc.processTaskFailureLocked(keyStates, result.failure)
	} else {
		fanOutTasksCompleted.Inc()
		rc.processTaskSuccessLocked(keyStates, result, neededKeyReferences)
	}
	rc.resolveLackOfProgressLocked()
	return false
}

// impureResultConflict describes that two builders used different values
// for a key of a function that is not pure.
type impureResultConflict[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	keyState *KeyState[TReference, TMetadata]
	// The hash of the key of the tag under which the values are
	// stored, and the references of the LookupResults containing the
	// values.
	tagKeyHash model_tag.DecodableKeyHash
	own, other TReference
}

// checkFanOutImpureResultsLocked checks whether values of keys of
// functions that are not pure that were used by a task are identical to
// the ones used by this build. Ones that this build has not used yet are
// recorded, so that all tasks can be compared against each other. If this
// build needs these afterwards, it uses the values that were recorded.
//
// Results that are derived from different values are stored separately in
// the cache. It is therefore always safe to continue. However, this build
// may not be able to obtain the results of cut points that were
// evaluated using other values.
//
// TODO: If the result of a task is not received (e.g., because the task
// was started after being abandoned), other tasks that are executed by the
// same builder don't report the values once more. Cut points depending
// on them may then not be found, without restarting evaluation.
//
// TODO: Tasks could be provided with the values that were recorded, so that
// they don't use other ones. Conflicts could also be sent to tasks that are
// executing, together with the reference of the value that should be used.
// Whether that is worth it depends on how often evaluation is restarted.
func (rc *RecursiveComputer[TReference, TMetadata]) checkFanOutImpureResultsLocked(results []fanOutImpureResult[TReference]) {
	for _, result := range results {
		own, ok := rc.impureResults[result.tagKeyHash.Value]
		if !ok {
			rc.impureResults[result.tagKeyHash.Value] = result.reference
			fanOutImpureResultsNew.Inc()
		} else if bytes.Equal(own.GetRawReference(), result.reference.GetRawReference()) {
			fanOutImpureResultsSameReference.Inc()
		} else {
			rc.fanOutCoordinator.addConflictLocked(impureResultConflict[TReference, TMetadata]{
				// This build may not need the key, meaning
				// that it should not be evaluated.
				keyState: &KeyState[TReference, TMetadata]{
					keyMessageFetcher: &staticMessageFetcher[TReference, TMetadata]{
						message: result.key,
					},
				},
				tagKeyHash: result.tagKeyHash,
				own:        own,
				other:      result.reference,
			})
		}
	}
}

// addConflictLocked schedules the comparison of two values that builders
// used for the same key.
func (c *fanOutCoordinator[TReference, TMetadata]) addConflictLocked(conflict impureResultConflict[TReference, TMetadata]) {
	c.conflicts = append(c.conflicts, conflict)
	c.conflictsWait.Broadcast()
}

// compareFanOutImpureResults compares values that builders used for the
// same key, until the context is cancelled. As comparing values may
// require other keys to be evaluated, comparisons don't wait for each
// other.
func (rc *RecursiveComputer[TReference, TMetadata]) compareFanOutImpureResults(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
	c := rc.fanOutCoordinator
	for {
		rc.lock.Lock()
		for len(c.conflicts) == 0 {
			if err := c.conflictsWait.Wait(ctx, &rc.lock); err != nil {
				return nil
			}
		}
		conflicts := c.conflicts
		c.conflicts = nil
		rc.lock.Unlock()

		for _, conflict := range conflicts {
			siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				rc.compareFanOutImpureResult(ctx, conflict)
				return nil
			})
		}
	}
}

// compareFanOutImpureResult determines whether two values that builders
// used for the same key describe the same outcome. If not, evaluation is
// restarted, so that all builders obtain the value that storage kept.
//
// Similar to receiveImpureResult(), evaluation continues if the value used
// by this build describes a success, while the other one is a failure, or
// if the values can't be compared.
//
// Comparing values may depend on keys that this build has not evaluated,
// even if it obtained the value of the key itself from the cache. This
// function waits for these to be evaluated. The context must be cancelled
// when evaluation completes.
//
// TODO: Only discard results that depend on the value, instead of
// restarting evaluation.
//
// TODO: Cancel tasks of the evaluation that is superseded right away. Even
// though the restarted evaluation does not wait for them, they continue to
// occupy builders until the scheduler notices that nobody waits for them.
func (rc *RecursiveComputer[TReference, TMetadata]) compareFanOutImpureResult(ctx context.Context, conflict impureResultConflict[TReference, TMetadata]) {
	var comparison OutcomeComparison
	for {
		e := rc.newEnvironment(ctx, conflict.keyState)
		var err error
		comparison, err = rc.compareOutcomes(
			ctx,
			e,
			model_core.CopyDecodable(conflict.tagKeyHash, conflict.own),
			model_core.CopyDecodable(conflict.tagKeyHash, conflict.other),
		)
		if err == nil {
			break
		}
		if errors.Is(err, ErrMissingDependency) {
			var missingDependencies []*KeyState[TReference, TMetadata]
			missingDependencies, err = e.getMissingDependenciesOrError()
			for _, ks := range missingDependencies {
				if err = rc.WaitForEvaluation(ctx, ks); err != nil {
					break
				}
			}
			if err == nil && len(missingDependencies) > 0 {
				continue
			}
		}
		if ctx.Err() == nil && err != errSuperseded {
			log.Printf("Failed to compare outcomes of values used by different builders, continuing to use own value: %v", err)
			fanOutImpureResultsComparisonFailed.Inc()
		}
		return
	}

	switch comparison {
	case OutcomeSame:
		fanOutImpureResultsSameOutcome.Inc()
	case OutcomeKeptFailure:
		rc.lock.Lock()
		rc.retainedResults[conflict.tagKeyHash.Value] = conflict.own
		rc.lock.Unlock()
		fanOutImpureResultsKeptFailure.Inc()
	default:
		// TODO: If this build uses a failure that it obtained
		// from storage, while the other value describes a
		// success, restarting merely causes the failure to be
		// obtained once more. Retain the success in that case.
		rc.supersedeByResult(supersedingResult{
			tagKeyHash: conflict.tagKeyHash.Value,
			reference:  conflict.other.GetLocalReference(),
		})
		fanOutImpureResultsDifferentOutcome.Inc()
	}
}

// retryLostCutPointsLocked is called for cut points that are part of a
// task that did not run to completion. Other cut points of the task may
// have been the cause of this.
func (rc *RecursiveComputer[TReference, TMetadata]) retryLostCutPointsLocked(keyStates []*KeyState[TReference, TMetadata]) {
	for _, ks := range keyStates {
		ks.delegation.lostTasksCount++
		if ks.delegation.lostTasksCount >= fanOutMaximumLostTasks {
			ks.evaluateCutPointLocally = true
		}
		// The cut point may have been evaluated before the task
		// was lost.
		ks.valueState = initialValueState[TReference, TMetadata]{}
		rc.enqueueForEvaluation(ks)
	}
}

// processTaskFailureLocked is called if one of the cut points of a task
// failed to evaluate. The other ones may have been evaluated.
//
// Let this builder evaluate the cut point that failed, instead of
// assuming that it would also fail. The build only fails if this
// builder is unable to evaluate it as well. Failures may be caused by
// values of keys of functions that are not pure that this build does
// not use. This also ensures that the error and the outcomes of the
// build are the same as when using a single builder. This is
// inexpensive, as only the keys that failed are not cached.
func (rc *RecursiveComputer[TReference, TMetadata]) processTaskFailureLocked(keyStates []*KeyState[TReference, TMetadata], failure *fanOutFailure[TReference]) {
	log.Printf("Another builder failed to evaluate cut points: %s", failure.err)
	if len(failure.stackTraceKeys) > 0 {
		if keyReference, err := model_core.ComputeTopLevelMessageReference(failure.stackTraceKeys[0], rc.referenceFormat); err == nil {
			if i := slices.IndexFunc(keyStates, func(ks *KeyState[TReference, TMetadata]) bool {
				return ks.keyReference == keyReference
			}); i >= 0 {
				ksFailed := keyStates[i]
				keyStates = slices.Delete(keyStates, i, i+1)
				ksFailed.evaluateCutPointLocally = true
				ksFailed.valueState = initialValueState[TReference, TMetadata]{}
				rc.enqueueForEvaluation(ksFailed)
			}
		}
	}
	rc.retryLostCutPointsLocked(keyStates)
}

// processTaskSuccessLocked is called if a task ran to completion. Its
// cut points have either been evaluated, or are waiting for others.
func (rc *RecursiveComputer[TReference, TMetadata]) processTaskSuccessLocked(keyStates []*KeyState[TReference, TMetadata], result *fanOutTaskResult[TReference], neededKeyReferences []object.LocalReference) {
	waitingKeys := make(map[object.LocalReference]fanOutWaitingKey, len(result.waitingKeys))
	for _, waitingKey := range result.waitingKeys {
		waitingKeys[waitingKey.keyReference] = waitingKey
	}

	for _, ks := range keyStates {
		waitingKey, ok := waitingKeys[ks.keyReference]
		if !ok {
			// The cut point has been evaluated. Obtain its
			// value from the cache.
			//
			// TODO: Let tasks return references of the values,
			// so that they don't need to be looked up.
			fanOutCutPointsEvaluated.Inc()
			ks.delegation.reportedEvaluated = true
			ks.valueState = initialValueState[TReference, TMetadata]{}
			rc.enqueueForEvaluation(ks)
			continue
		}

		fanOutCutPointsWaiting.Inc()
		ks.valueState = &delegatedValueState[TReference, TMetadata]{}
		needsEvaluatedCutPoint := false
		neededKeyStates := make([]*KeyState[TReference, TMetadata], 0, len(waitingKey.neededKeysIndices))
		for _, index := range waitingKey.neededKeysIndices {
			neededKey := result.neededKeys[index]
			ksNeeded := rc.getOrCreateKeyStateLocked(neededKeyReferences[index], neededKey, &staticMessageFetcher[TReference, TMetadata]{
				message: neededKey,
			})
			if ksNeeded.valueState.isEvaluated() {
				// The cut point that is needed was
				// evaluated while the task was running.
				// Another builder is likely able to
				// obtain its value by now. However, it
				// may also have failed, or not have
				// been uploaded yet. Only try this
				// once.
				if ksNeeded.valueState.getError() != nil || ks.delegation.reportedEvaluatedNeed {
					ks.evaluateCutPointLocally = true
				}
				needsEvaluatedCutPoint = true
			} else {
				neededKeyStates = append(neededKeyStates, ksNeeded)
			}
		}
		if needsEvaluatedCutPoint {
			ks.delegation.reportedEvaluatedNeed = true
		} else if len(neededKeyStates) == 0 {
			// The cut point is part of a cycle that
			// involves other cut points in the same task.
			ks.evaluateCutPointLocally = true
		}
		if ks.evaluateCutPointLocally || len(neededKeyStates) == 0 {
			rc.enqueueForEvaluation(ks)
			continue
		}
		for _, ksNeeded := range neededKeyStates {
			ksNeeded.blocking = append(ksNeeded.blocking, ks)
		}
		ks.blockedCount = uint32(len(neededKeyStates))
		rc.blockedKeys.pushLast(ks)
	}
}

// delegatedValueState is the value state of a cut point that another
// builder attempted to evaluate, but that is waiting for other cut
// points.
type delegatedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	computingValueState[TReference, TMetadata]
}

func (delegatedValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	return (&computingValueState[TReference, TMetadata]{}).evaluate(ctx, rc, ks)
}

// disableCacheLookup causes the cut point to be evaluated by this
// builder if it is part of a cycle. As the cut points that the other
// builder needs may be indirect dependencies, not all keys on the cycle
// are known.
func (delegatedValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return &computingValueState[TReference, TMetadata]{}
}
