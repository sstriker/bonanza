package evaluation

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"bonanza.build/pkg/crypto"
	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/prometheus/client_golang/prometheus"
)

// PROTOTYPE: the coordinator of a build whose evaluation is fanned out
// across evaluators (fanout-design.md §4.3), and the routers that
// decide which units of fan-out are delegated.
//
// The builder that receives the client's action takes the role of
// coordinator. It evaluates the requested keys itself, with a
// RecursiveComputer whose FanOutRouter decides which units are
// delegated. When that RecursiveComputer stalls, the coordinator
// submits a task for every waiting unit to a FanOutBatchRunner. A task
// never waits: it ends with "done", "failed", or "needs these units".
// For the latter, the coordinator submits tasks for the units that are
// needed, and submits the task again once they are done. As all
// progress is in the cache, running a task again only performs
// lookups for what it evaluated before.
//
// The coordinator is the only party that waits. It keeps a table of
// the units that are in flight. Units that are ready at the same time
// are run in batches.
//
// Tasks report a unit as done once it is settled, meaning that the
// values it consumed are the ones kept by the cache, and its tags have
// been written (first-value-wins). If several tasks evaluate the same
// unit, the ones whose result tags lose adopt the kept value before
// they report it as done, so that all builders converge on it. The
// coordinator likewise waits for its requested keys to be settled.

var (
	fanOutPrometheusMetrics sync.Once

	fanOutTaskRunsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fanout_task_runs_total",
			Help:      "Number of runs of fan-out tasks submitted by coordinators, by outcome.",
		},
		[]string{"outcome"},
	)
	fanOutEscalationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fanout_escalations_total",
			Help:      "Number of builds that escalated from collapsed mode to fan-out, by reason.",
		},
		[]string{"reason"},
	)
)

func registerFanOutMetrics() {
	fanOutPrometheusMetrics.Do(func() {
		prometheus.MustRegister(fanOutTaskRunsTotal)
		prometheus.MustRegister(fanOutEscalationsTotal)
	})
}

// GetRouteHash returns the hash by which a unit of fan-out is routed
// to an evaluator. It is derived from the key's reference.
func GetRouteHash(keyReference object.LocalReference) uint64 {
	return binary.LittleEndian.Uint64(keyReference.GetHash())
}

// localKeysRouter is a FanOutRouter that delegates every unit, except
// for a given set of keys.
type localKeysRouter struct {
	localKeys map[object.LocalReference]struct{}
}

// NewLocalKeysFanOutRouter creates a FanOutRouter that delegates every
// unit of fan-out, except for the provided keys. This is the routing
// rule of tasks submitted by a coordinator, whose requested keys are
// provided as local keys.
func NewLocalKeysFanOutRouter(localKeys map[object.LocalReference]struct{}) FanOutRouter {
	return localKeysRouter{localKeys: localKeys}
}

func (r localKeysRouter) ShouldDelegate(keyReference object.LocalReference, keyTypeName string) bool {
	_, ok := r.localKeys[keyReference]
	return !ok
}

// EscalatingFanOutRouter is the FanOutRouter of a coordinator. Until
// it escalates, it delegates nothing: the coordinator is the only
// evaluator of the build ("collapsed mode", fanout-design.md §4.5).
// Once escalated, it delegates every unit, except for a share of them,
// selected by route hash, which the coordinator keeps. Escalation
// happens at most once, and is never undone.
type EscalatingFanOutRouter struct {
	escalated atomic.Bool
	shares    uint64
}

// NewEscalatingFanOutRouter creates an EscalatingFanOutRouter. Once
// escalated, the coordinator keeps one in every given number of units.
// If shares is one, it delegates every unit.
func NewEscalatingFanOutRouter(shares uint64) *EscalatingFanOutRouter {
	registerFanOutMetrics()
	return &EscalatingFanOutRouter{shares: max(shares, 1)}
}

// Escalate causes units whose lookups have not started yet to be
// delegated. It returns false if the router had already escalated.
func (r *EscalatingFanOutRouter) Escalate(reason string) bool {
	if r.escalated.CompareAndSwap(false, true) {
		fanOutEscalationsTotal.WithLabelValues(reason).Inc()
		return true
	}
	return false
}

// IsEscalated returns whether the router has escalated.
func (r *EscalatingFanOutRouter) IsEscalated() bool {
	return r.escalated.Load()
}

// ShouldDelegate returns whether a unit is delegated.
func (r *EscalatingFanOutRouter) ShouldDelegate(keyReference object.LocalReference, keyTypeName string) bool {
	if !r.escalated.Load() {
		return false
	}
	return r.shares == 1 || GetRouteHash(keyReference)%r.shares != 0
}

// FanOutBatch is a batch of units of fan-out that a task evaluates.
type FanOutBatch[TReference any] struct {
	// The keys of the units to evaluate.
	Keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	// Units that other tasks failed to evaluate.
	FailedKeys map[object.LocalReference]FanOutFailedKey[TReference]
	// Units that the task evaluates itself, as opposed to
	// returning them as needed keys.
	LocalKeys map[object.LocalReference]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
}

// FanOutFailedKey is a unit that another task failed to evaluate.
type FanOutFailedKey[TReference any] struct {
	Key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	Err error
}

// getFailedKeyErrors returns the errors of failed units, indexed by
// key reference.
func getFailedKeyErrors[TReference any](failedKeys map[object.LocalReference]FanOutFailedKey[TReference]) map[object.LocalReference]error {
	errs := make(map[object.LocalReference]error, len(failedKeys))
	for keyReference, failedKey := range failedKeys {
		errs[keyReference] = failedKey.Err
	}
	return errs
}

// FanOutBatchResult is the result of running a task.
type FanOutBatchResult[TReference any] struct {
	// Units that need to be evaluated before the keys in the batch
	// can be evaluated. Empty if the batch has been evaluated.
	NeededKeys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	// If set, evaluation of one of the keys in the batch failed.
	Failure error
}

// FanOutBatchRunner runs tasks of a build whose evaluation is fanned
// out. Implementations may run them in the same process, or submit
// them to other evaluators.
type FanOutBatchRunner[TReference any] interface {
	RunBatch(ctx context.Context, batch FanOutBatch[TReference]) (FanOutBatchResult[TReference], error)
}

// fanOutTaskState is the state of a unit in the coordinator's table.
type fanOutTaskState int

const (
	fanOutTaskQueued fanOutTaskState = iota
	fanOutTaskRunning
	fanOutTaskWaiting
	fanOutTaskDone
	fanOutTaskFailed
)

// fanOutTask is a unit in the coordinator's table.
type fanOutTask[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	keyReference object.LocalReference
	key          model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	state        fanOutTaskState
	err          error

	// If the task is waiting, the group of tasks of the batch run
	// that needed other units.
	group *fanOutWaitGroup[TReference, TMetadata]
	// All groups the task has been part of. They provide the units
	// that the task evaluates itself, and the units that failed.
	groups []*fanOutWaitGroup[TReference, TMetadata]
	// Groups of tasks that wait on this task.
	dependents []*fanOutWaitGroup[TReference, TMetadata]
	// Keys of the coordinator's RecursiveComputer that wait on
	// this task.
	rootWaiters []*KeyState[TReference, TMetadata]

	// If set, the unit is evaluated in a batch of its own. This is
	// the case after a batch containing it failed, so that the
	// failure can be attributed to the right unit.
	solo bool
}

// fanOutWaitGroup contains the tasks of a run of a batch that ended
// with "needs these units". Every task of the batch waits on every
// unit that the batch needed. They are kept together, so that the
// number of edges is the sum of the number of tasks and needed units,
// as opposed to their product.
type fanOutWaitGroup[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	tasks []*fanOutTask[TReference, TMetadata]
	// Tasks on which the tasks of the group wait.
	waitingOn map[*fanOutTask[TReference, TMetadata]]struct{}
	// Units that the tasks of the group evaluate themselves, and
	// units that failed.
	localKeys  map[object.LocalReference]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	failedKeys map[object.LocalReference]FanOutFailedKey[TReference]
}

// fanOutTaskResult is the result of a run of a batch of units, as sent
// from the goroutine running the batch to the coordinator.
type fanOutTaskResult[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	tasks  []*fanOutTask[TReference, TMetadata]
	result FanOutBatchResult[TReference]
	err    error
}

// FanOutCoordinatorStatistics contains counters of a coordinator.
type FanOutCoordinatorStatistics struct {
	// Number of units for which tasks were created.
	Tasks uint64
	// Number of runs of batches, including runs that ended with
	// "needs these units". Every run is one action.
	TaskRuns uint64
	// Number of runs of units, summed over all batches.
	UnitRuns uint64
}

// FanOutCoordinator coordinates a build whose evaluation is fanned out.
type FanOutCoordinator[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	rc               *RecursiveComputer[TReference, TMetadata]
	runner           FanOutBatchRunner[TReference]
	concurrency      int
	maximumBatchSize int

	results chan fanOutTaskResult[TReference, TMetadata]
	tasks   map[object.LocalReference]*fanOutTask[TReference, TMetadata]
	// Units that are ready to run, in the order in which they
	// became ready.
	ready []*fanOutTask[TReference, TMetadata]
	// Keys of the coordinator's RecursiveComputer for which a task
	// has been looked up.
	rootWaiting map[*KeyState[TReference, TMetadata]]struct{}
	// Number of batches that are running.
	running int

	statisticsLock sync.Mutex
	statistics     FanOutCoordinatorStatistics
}

// NewFanOutCoordinator creates a coordinator for a build that is
// evaluated by a given RecursiveComputer. Units are run by a runner,
// with at most a given number of batches running at the same time.
//
// Units that are ready to run at the same time are grouped into
// batches of at most maximumBatchSize units by route hash
// (fanout-design.md §6.2): a batch only contains units whose route
// hashes are equal modulo the concurrency, so that units with the same
// route hash tend to be evaluated together.
func NewFanOutCoordinator[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], runner FanOutBatchRunner[TReference], concurrency, maximumBatchSize int) *FanOutCoordinator[TReference, TMetadata] {
	registerFanOutMetrics()
	return &FanOutCoordinator[TReference, TMetadata]{
		rc:               rc,
		runner:           runner,
		concurrency:      max(concurrency, 1),
		maximumBatchSize: max(maximumBatchSize, 1),
		results:          make(chan fanOutTaskResult[TReference, TMetadata]),
		tasks:            map[object.LocalReference]*fanOutTask[TReference, TMetadata]{},
		rootWaiting:      map[*KeyState[TReference, TMetadata]]struct{}{},
	}
}

// GetStatistics returns counters of the coordinator.
func (c *FanOutCoordinator[TReference, TMetadata]) GetStatistics() FanOutCoordinatorStatistics {
	c.statisticsLock.Lock()
	defer c.statisticsLock.Unlock()
	return c.statistics
}

// WaitForSettled blocks until the provided keys of the coordinator's
// RecursiveComputer have been evaluated and settled. Keys must be
// evaluated by calling ProcessNextEvaluatableKey() and uploaded by
// calling ProcessNextUploadableKey() concurrently. Whenever the
// RecursiveComputer stalls, tasks are submitted for the units it
// waits on, and the units are resumed once the tasks are done.
//
// The error of the first key that failed is returned. Tasks that are
// still running are cancelled before this method returns.
func (c *FanOutCoordinator[TReference, TMetadata]) WaitForSettled(ctx context.Context, keyStates []*KeyState[TReference, TMetadata]) error {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		// Wait for tasks to observe the cancellation, so that
		// they no longer use any resources.
		for c.running > 0 {
			<-c.results
			c.running--
		}
	}()

	for _, ks := range keyStates {
		evaluated := make(chan error, 1)
		go func() { evaluated <- c.rc.WaitForSettled(ctx, ks) }()
		for waiting := true; waiting; {
			select {
			case err := <-evaluated:
				if !errors.Is(err, ErrStalled) {
					if err != nil {
						var abortedErr AbortedError
						if ctx.Err() != nil || errors.As(err, &abortedErr) {
							return err
						}
						return NestedError[TReference, TMetadata]{KeyState: ks, Err: err}
					}
					waiting = false
					break
				}
				resumed, err := c.dispatchRootWaitingKeys(ctx)
				if err != nil {
					return err
				}
				// A task that completed after the
				// RecursiveComputer stalled may already
				// have resumed a unit, in which case the
				// stall reported above is stale.
				if !resumed && c.rc.IsStalled() {
					if c.running == 0 && len(c.ready) == 0 && c.breakCycles() {
						c.dispatch(ctx)
					}
					if c.running == 0 {
						return errors.New("evaluation stalled, while no tasks are running")
					}
					// Wait for a task to complete,
					// and check whether evaluation
					// can make progress.
					if err := c.handleResult(ctx, <-c.results); err != nil {
						return err
					}
				}
				go func() { evaluated <- c.rc.WaitForSettled(ctx, ks) }()
			case result := <-c.results:
				if err := c.handleResult(ctx, result); err != nil {
					return err
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

// dispatchRootWaitingKeys looks up tasks for the units on which the
// coordinator's RecursiveComputer waits. It returns whether any of the
// units was resumed or failed, because its task already completed.
func (c *FanOutCoordinator[TReference, TMetadata]) dispatchRootWaitingKeys(ctx context.Context) (bool, error) {
	resumed := false
	for _, ks := range c.rc.GetWaitingKeys() {
		if _, ok := c.rootWaiting[ks]; ok {
			continue
		}
		c.rootWaiting[ks] = struct{}{}
		key, err := ks.keyMessageFetcher.getAny(ctx, c.rc)
		if err != nil {
			return false, err
		}
		t := c.getOrCreateTask(ctx, ks.keyReference, key)
		switch t.state {
		case fanOutTaskDone:
			delete(c.rootWaiting, ks)
			c.rc.ResumeWaitingKey(ks)
			resumed = true
		case fanOutTaskFailed:
			delete(c.rootWaiting, ks)
			c.rc.FailWaitingKey(ks, t.err)
			resumed = true
		default:
			t.rootWaiters = append(t.rootWaiters, ks)
		}
	}
	return resumed, nil
}

// getOrCreateTask returns the task of a unit, creating and starting it
// if it does not exist.
func (c *FanOutCoordinator[TReference, TMetadata]) getOrCreateTask(ctx context.Context, keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) *fanOutTask[TReference, TMetadata] {
	if t, ok := c.tasks[keyReference]; ok {
		return t
	}
	t := &fanOutTask[TReference, TMetadata]{
		keyReference: keyReference,
		key:          key,
	}
	c.tasks[keyReference] = t
	c.statisticsLock.Lock()
	c.statistics.Tasks++
	c.statisticsLock.Unlock()
	c.startTask(ctx, t)
	return t
}

// startTask marks a unit as ready to run, and runs batches if
// possible.
func (c *FanOutCoordinator[TReference, TMetadata]) startTask(ctx context.Context, t *fanOutTask[TReference, TMetadata]) {
	t.state = fanOutTaskQueued
	c.ready = append(c.ready, t)
	c.dispatch(ctx)
}

// dispatch runs batches of units that are ready to run, for as long as
// fewer batches are running than permitted.
func (c *FanOutCoordinator[TReference, TMetadata]) dispatch(ctx context.Context) {
	buckets := uint64(c.concurrency)
	for c.running < c.concurrency && len(c.ready) > 0 {
		first := c.ready[0]
		bucket := GetRouteHash(first.keyReference) % buckets
		tasks := []*fanOutTask[TReference, TMetadata]{first}
		remaining := c.ready[:0]
		for _, t := range c.ready[1:] {
			if !first.solo && !t.solo && len(tasks) < c.maximumBatchSize && GetRouteHash(t.keyReference)%buckets == bucket {
				tasks = append(tasks, t)
			} else {
				remaining = append(remaining, t)
			}
		}
		c.ready = remaining

		batch := FanOutBatch[TReference]{
			FailedKeys: map[object.LocalReference]FanOutFailedKey[TReference]{},
			LocalKeys:  map[object.LocalReference]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]{},
		}
		for _, t := range tasks {
			t.state = fanOutTaskRunning
			batch.Keys = append(batch.Keys, t.key)
			for _, g := range t.groups {
				for k, v := range g.failedKeys {
					batch.FailedKeys[k] = v
				}
				for k, v := range g.localKeys {
					batch.LocalKeys[k] = v
				}
			}
		}
		c.running++
		c.statisticsLock.Lock()
		c.statistics.TaskRuns++
		c.statistics.UnitRuns += uint64(len(tasks))
		c.statisticsLock.Unlock()
		go func() {
			result, err := c.runner.RunBatch(ctx, batch)
			c.results <- fanOutTaskResult[TReference, TMetadata]{tasks: tasks, result: result, err: err}
		}()
	}
}

// cloneMap returns a copy of a map, which is never nil.
func cloneMap[K comparable, V any](m map[K]V) map[K]V {
	n := make(map[K]V, len(m))
	for k, v := range m {
		n[k] = v
	}
	return n
}

func compareKeyReferences(a, b object.LocalReference) int {
	return bytes.Compare(a.GetRawReference(), b.GetRawReference())
}

// breakCycles is called when no task is running or ready, while tasks
// wait on each other. Tasks then need each other: either because keys
// need each other, or because the units of a batch all wait on the
// units that the batch needed, whichever unit needed them. It breaks
// every cycle between waiting tasks, by removing the back edges of a
// depth-first search, which leaves no cycles. A task whose edge is
// removed evaluates the unit it waited on as part of itself, so that
// the cycle detector of its RecursiveComputer can report a cycle
// between keys, if any.
//
// Detecting cycles only once evaluation can make no progress keeps
// adding edges between tasks constant time, and costs one search over
// the waiting tasks per deadlock. It returns false if no cycle exists.
func (c *FanOutCoordinator[TReference, TMetadata]) breakCycles() bool {
	const (
		unvisited = iota
		onPath
		done
	)
	state := map[*fanOutTask[TReference, TMetadata]]int{}
	broken := false
	type frame struct {
		task    *fanOutTask[TReference, TMetadata]
		pending []*fanOutTask[TReference, TMetadata]
	}
	waitingOn := func(t *fanOutTask[TReference, TMetadata]) []*fanOutTask[TReference, TMetadata] {
		if t.state != fanOutTaskWaiting || t.group == nil {
			return nil
		}
		return slices.Collect(maps.Keys(t.group.waitingOn))
	}
	for _, tStart := range c.tasks {
		if tStart.state != fanOutTaskWaiting || state[tStart] != unvisited {
			continue
		}
		stack := []frame{{task: tStart, pending: waitingOn(tStart)}}
		state[tStart] = onPath
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if len(top.pending) == 0 {
				state[top.task] = done
				stack = stack[:len(stack)-1]
				continue
			}
			tNext := top.pending[len(top.pending)-1]
			top.pending = top.pending[:len(top.pending)-1]
			switch state[tNext] {
			case onPath:
				// The group of top.task waits on tNext,
				// which waits on top.task. Let the tasks
				// of the group evaluate tNext's unit
				// themselves. The group may already have
				// stopped waiting on tNext through
				// another of its tasks.
				g := top.task.group
				if g == nil {
					continue
				}
				if _, ok := g.waitingOn[tNext]; !ok {
					continue
				}
				delete(g.waitingOn, tNext)
				tNext.dependents = slices.DeleteFunc(tNext.dependents, func(gDependent *fanOutWaitGroup[TReference, TMetadata]) bool {
					return gDependent == g
				})
				g.localKeys[tNext.keyReference] = tNext.key
				if len(g.waitingOn) == 0 {
					c.releaseGroup(g)
				}
				broken = true
			case unvisited:
				state[tNext] = onPath
				stack = append(stack, frame{task: tNext, pending: waitingOn(tNext)})
			}
		}
	}
	return broken
}

// releaseGroup makes the tasks of a group that no longer waits on
// any task ready to run again.
func (c *FanOutCoordinator[TReference, TMetadata]) releaseGroup(g *fanOutWaitGroup[TReference, TMetadata]) {
	for _, t := range g.tasks {
		if t.state == fanOutTaskWaiting && t.group == g {
			t.group = nil
			t.state = fanOutTaskQueued
			c.ready = append(c.ready, t)
		}
	}
}

// handleResult processes the result of a run of a batch.
func (c *FanOutCoordinator[TReference, TMetadata]) handleResult(ctx context.Context, r fanOutTaskResult[TReference, TMetadata]) error {
	c.running--
	if r.err != nil {
		fanOutTaskRunsTotal.WithLabelValues("Error").Inc()
		return r.err
	}
	switch {
	case r.result.Failure != nil && len(r.tasks) > 1:
		// Run the units of the batch separately, so that the
		// failure can be attributed to the right unit.
		fanOutTaskRunsTotal.WithLabelValues("FailedBatch").Inc()
		for _, t := range r.tasks {
			t.solo = true
			c.startTask(ctx, t)
		}
	case r.result.Failure != nil:
		fanOutTaskRunsTotal.WithLabelValues("Failed").Inc()
		t := r.tasks[0]
		t.state = fanOutTaskFailed
		t.err = r.result.Failure
		c.completeTask(ctx, t)
	case len(r.result.NeededKeys) == 0:
		fanOutTaskRunsTotal.WithLabelValues("Done").Inc()
		for _, t := range r.tasks {
			t.state = fanOutTaskDone
			c.completeTask(ctx, t)
		}
	default:
		// Every unit of the batch waits for the units that the
		// batch needs. Units of the batch that were evaluated
		// are found through their deep entries when the batch
		// runs again.
		fanOutTaskRunsTotal.WithLabelValues("NeedsKeys").Inc()
		g := &fanOutWaitGroup[TReference, TMetadata]{
			tasks:      r.tasks,
			waitingOn:  map[*fanOutTask[TReference, TMetadata]]struct{}{},
			localKeys:  map[object.LocalReference]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]{},
			failedKeys: map[object.LocalReference]FanOutFailedKey[TReference]{},
		}
		for _, t := range r.tasks {
			t.state = fanOutTaskWaiting
			t.group = g
			t.groups = append(t.groups, g)
		}
		for _, key := range r.result.NeededKeys {
			keyReference, err := model_core.ComputeTopLevelMessageReference(key, c.rc.referenceFormat)
			if err != nil {
				return err
			}
			tNeeded := c.getOrCreateTask(ctx, keyReference, key)
			switch tNeeded.state {
			case fanOutTaskDone:
				// Completed after the batch looked it
				// up. Let the batch evaluate it itself if
				// a lookup still yields a miss, so that
				// it does not need it again.
				g.localKeys[keyReference] = key
			case fanOutTaskFailed:
				g.failedKeys[keyReference] = FanOutFailedKey[TReference]{Key: key, Err: tNeeded.err}
			default:
				if _, ok := g.waitingOn[tNeeded]; !ok {
					g.waitingOn[tNeeded] = struct{}{}
					tNeeded.dependents = append(tNeeded.dependents, g)
				}
			}
		}
		if len(g.waitingOn) == 0 {
			c.releaseGroup(g)
		}
	}
	c.dispatch(ctx)
	return nil
}

// completeTask notifies the tasks and keys waiting on a task that has
// completed or failed.
func (c *FanOutCoordinator[TReference, TMetadata]) completeTask(ctx context.Context, t *fanOutTask[TReference, TMetadata]) {
	for _, ks := range t.rootWaiters {
		delete(c.rootWaiting, ks)
		if t.state == fanOutTaskFailed {
			c.rc.FailWaitingKey(ks, t.err)
		} else {
			c.rc.ResumeWaitingKey(ks)
		}
	}
	t.rootWaiters = nil
	// The groups of the task provided the units it evaluates
	// itself, and the units that failed. They are no longer needed,
	// and are released once all of their tasks have completed.
	t.group = nil
	t.groups = nil
	dependents := t.dependents
	t.dependents = nil
	for _, g := range dependents {
		delete(g.waitingOn, t)
		if t.state == fanOutTaskFailed {
			g.failedKeys[t.keyReference] = FanOutFailedKey[TReference]{Key: t.key, Err: t.err}
		}
		if len(g.waitingOn) == 0 {
			c.releaseGroup(g)
		}
	}
}

// InProcessFanOutBatchRunner is a FanOutBatchRunner that evaluates
// tasks in the current process, each using a new RecursiveComputer.
// This is used by coordinators that have no other evaluators to submit
// tasks to, and by tests.
type InProcessFanOutBatchRunner[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// NewRecursiveComputer creates a RecursiveComputer that is
	// configured identically to the coordinator's, including its
	// overrides, and queues for evaluating its keys.
	NewRecursiveComputer func() (*RecursiveComputer[TReference, TMetadata], RecursiveComputerEvaluationQueues[TReference, TMetadata], error)
	// The number of goroutines uploading results of a task.
	UploadConcurrency int
	// If set, called after the results of a task have been
	// uploaded, before the task is reported as completed. This can
	// be used to wait for tags to be written, so that other
	// RecursiveComputers can resolve them.
	AfterUpload func(ctx context.Context) error
	// If set, called after a task completes, with the
	// RecursiveComputer that evaluated it. Not called for tasks
	// that run in a session.
	OnCompletion func(rc *RecursiveComputer[TReference, TMetadata])

	// If non-zero, the number of evaluation sessions: task runs
	// are performed in RecursiveComputers that are kept across
	// runs (see fanout_session.go). This should be equal to the
	// concurrency of the coordinator.
	Sessions int
	// If non-zero, sessions holding more key states than this
	// at the end of a run are dropped.
	MaximumSessionKeys uint64
	// If set, called with the RecursiveComputer of a session when
	// it is dropped or closed.
	OnSessionEnd func(rc *RecursiveComputer[TReference, TMetadata])
	// If set, called at the end of every run of a session that
	// would otherwise be kept. The session is dropped if it
	// returns true. This can be used by tests to check that
	// dropping sessions has no effect on what is stored.
	ShouldDropSession func() bool

	sessions fanOutSessions[TReference, TMetadata]
}

// RunBatch evaluates a batch of units in a new RecursiveComputer, or in
// a session if sessions are enabled. Units it depends on that are not
// in the batch are not evaluated, but returned as needed keys.
func (r *InProcessFanOutBatchRunner[TReference, TMetadata]) RunBatch(ctx context.Context, batch FanOutBatch[TReference]) (FanOutBatchResult[TReference], error) {
	if r.Sessions > 0 {
		return r.runBatchInSession(ctx, batch)
	}
	rc, queues, err := r.NewRecursiveComputer()
	if err != nil {
		return FanOutBatchResult[TReference]{}, err
	}
	localKeys := make(map[object.LocalReference]struct{}, len(batch.LocalKeys)+len(batch.Keys))
	for keyReference := range batch.LocalKeys {
		localKeys[keyReference] = struct{}{}
	}
	var keyStates []*KeyState[TReference, TMetadata]
	for _, key := range batch.Keys {
		ks, err := rc.GetOrCreateKeyState(key)
		if err != nil {
			return FanOutBatchResult[TReference]{}, err
		}
		localKeys[ks.keyReference] = struct{}{}
		rc.EvaluateLocally(ks)
		keyStates = append(keyStates, ks)
	}
	rc.SetFanOutRouter(NewLocalKeysFanOutRouter(localKeys))

	var result FanOutBatchResult[TReference]
	err = program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		for i := 0; i < max(r.UploadConcurrency, 1); i++ {
			siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				for {
					if shouldContinue, err := rc.ProcessNextUploadableKey(ctx); err != nil {
						return err
					} else if !shouldContinue {
						return nil
					}
				}
			})
		}
		defer rc.GracefullyStopUploading()
		return program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			queues.ProcessAllEvaluatableKeys(dependenciesGroup, rc)
			var err error
			result, err = runFanOutBatch(ctx, rc, keyStates, getFailedKeyErrors(batch.FailedKeys))
			return err
		})
	})
	if err != nil {
		return FanOutBatchResult[TReference]{}, err
	}
	if r.AfterUpload != nil {
		if err := r.AfterUpload(ctx); err != nil {
			return FanOutBatchResult[TReference]{}, err
		}
	}
	if r.OnCompletion != nil {
		r.OnCompletion(rc)
	}
	return result, nil
}

// runFanOutBatch waits for the keys of a task to be evaluated and
// settled. If
// evaluation stalls on units that other tasks failed to evaluate, those
// units are failed. Otherwise, the units on which evaluation waits are
// returned as needed keys.
func runFanOutBatch[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], keyStates []*KeyState[TReference, TMetadata], failedKeys map[object.LocalReference]error) (FanOutBatchResult[TReference], error) {
	for _, ks := range keyStates {
		for {
			err := rc.WaitForSettled(ctx, ks)
			if err == nil {
				break
			}
			if !errors.Is(err, ErrStalled) {
				var abortedErr AbortedError
				if ctx.Err() != nil || errors.As(err, &abortedErr) {
					return FanOutBatchResult[TReference]{}, err
				}
				return FanOutBatchResult[TReference]{Failure: NestedError[TReference, TMetadata]{KeyState: ks, Err: err}}, nil
			}

			waitingKeys := rc.GetWaitingKeysReachableFrom(keyStates)
			resumed := false
			for _, ksWaiting := range waitingKeys {
				if err, ok := failedKeys[ksWaiting.keyReference]; ok {
					rc.FailWaitingKey(ksWaiting, err)
					resumed = true
				}
			}
			if !resumed {
				neededKeys := make([]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], 0, len(waitingKeys))
				slices.SortFunc(waitingKeys, func(a, b *KeyState[TReference, TMetadata]) int {
					return compareKeyReferences(a.keyReference, b.keyReference)
				})
				for _, ksWaiting := range waitingKeys {
					key, err := ksWaiting.keyMessageFetcher.getAny(ctx, rc)
					if err != nil {
						return FanOutBatchResult[TReference]{}, err
					}
					neededKeys = append(neededKeys, key)
				}
				return FanOutBatchResult[TReference]{NeededKeys: neededKeys}, nil
			}
		}
	}
	return FanOutBatchResult[TReference]{}, nil
}

// FanOutMode is the mode in which builders evaluate builds, as set
// through BONANZA_PROTO_FANOUT.
type FanOutMode int

const (
	// FanOutOff causes builds to be evaluated as before fan-out was
	// added. Actions containing fan_out are evaluated as if it were
	// absent.
	FanOutOff FanOutMode = iota
	// FanOutCollapsed causes the builder that receives the client's
	// action to be the coordinator and the only evaluator, until it
	// escalates under memory pressure or unused parallelism. Then
	// it delegates units to tasks (fanout-design.md §4.5).
	FanOutCollapsed
	// FanOutForce causes the coordinator to delegate every unit
	// from the start. This is intended for testing.
	FanOutForce
)

// FanOutConfiguration contains the settings of fan-out, obtained from
// the builder's environment:
//
//   - BONANZA_PROTO_FANOUT: "collapsed" or "force". Fan-out is off if
//     unset or set to any other value.
//   - BONANZA_PROTO_FANOUT_EVALUATORS: the number of tasks that a
//     coordinator runs at the same time (default 2), and the number of
//     shares into which units are routed after escalation.
//   - BONANZA_PROTO_FANOUT_BATCH_SIZE: the maximum number of units per
//     task (default 64).
//   - BONANZA_PROTO_FANOUT_BUILDER_PKIX_PUBLIC_KEY: the public key of
//     the builder platform, base64 encoded. If set, tasks are submitted
//     to builders through the scheduler. Otherwise, they are evaluated
//     in the coordinator's process.
//   - BONANZA_PROTO_FANOUT_HEAP_BUDGET: in collapsed mode, escalate
//     once the heap occupied by objects reaches this number of bytes
//     (default: never).
//   - BONANZA_PROTO_FANOUT_ESCALATE_AFTER: in collapsed mode, escalate
//     once the build has run for this duration while more keys are
//     queued than are being evaluated (e.g., "30s"; default: never).
//   - BONANZA_PROTO_FANOUT_SESSIONS: if true, builders keep the
//     RecursiveComputer of a build across the task runs they execute
//     for it (default: false).
//   - BONANZA_PROTO_FANOUT_SESSION_HEAP_BUDGET: a builder drops its
//     session at the end of a task run if the heap occupied by objects
//     exceeds this number of bytes (default: never).
//   - BONANZA_PROTO_FANOUT_SESSION_IDLE_TIMEOUT: a builder drops its
//     session if no task runs in it for this duration (default: "1m").
type FanOutConfiguration struct {
	Mode             FanOutMode
	Evaluators       int
	MaximumBatchSize int
	HeapBudget       uint64
	EscalateAfter    time.Duration
	BuilderPublicKey *ecdh.PublicKey
	// Whether builders keep the RecursiveComputer of a build
	// across the task runs they execute for it (evaluation
	// sessions, see fanout_session.go and executor_session.go),
	// and the heap size and idle time after which a builder drops
	// its session.
	Sessions           bool
	SessionHeapBudget  uint64
	SessionIdleTimeout time.Duration
}

// GetFanOutConfigurationFromEnvironment obtains the settings of
// fan-out from the environment.
func GetFanOutConfigurationFromEnvironment() FanOutConfiguration {
	configuration := FanOutConfiguration{Evaluators: 2, MaximumBatchSize: 64, SessionIdleTimeout: time.Minute}
	switch os.Getenv("BONANZA_PROTO_FANOUT") {
	case "collapsed":
		configuration.Mode = FanOutCollapsed
	case "force":
		configuration.Mode = FanOutForce
	}
	if v, err := strconv.Atoi(os.Getenv("BONANZA_PROTO_FANOUT_EVALUATORS")); err == nil && v > 0 {
		configuration.Evaluators = v
	}
	if v, err := strconv.Atoi(os.Getenv("BONANZA_PROTO_FANOUT_BATCH_SIZE")); err == nil && v > 0 {
		configuration.MaximumBatchSize = v
	}
	if v, err := base64.StdEncoding.DecodeString(os.Getenv("BONANZA_PROTO_FANOUT_BUILDER_PKIX_PUBLIC_KEY")); err == nil && len(v) > 0 {
		if publicKey, err := crypto.ParsePKIXECDHPublicKey(v); err == nil {
			configuration.BuilderPublicKey = publicKey
		}
	}
	if v, err := strconv.ParseUint(os.Getenv("BONANZA_PROTO_FANOUT_HEAP_BUDGET"), 10, 64); err == nil {
		configuration.HeapBudget = v
	}
	if v, err := time.ParseDuration(os.Getenv("BONANZA_PROTO_FANOUT_ESCALATE_AFTER")); err == nil {
		configuration.EscalateAfter = v
	}
	if v, err := strconv.ParseBool(os.Getenv("BONANZA_PROTO_FANOUT_SESSIONS")); err == nil {
		configuration.Sessions = v
	}
	if v, err := strconv.ParseUint(os.Getenv("BONANZA_PROTO_FANOUT_SESSION_HEAP_BUDGET"), 10, 64); err == nil {
		configuration.SessionHeapBudget = v
	}
	if v, err := time.ParseDuration(os.Getenv("BONANZA_PROTO_FANOUT_SESSION_IDLE_TIMEOUT")); err == nil && v > 0 {
		configuration.SessionIdleTimeout = v
	}
	return configuration
}

// monitorEscalation causes a coordinator in collapsed mode to escalate
// once, when the heap reaches the budget, or when parallelism is left
// unused for longer than a threshold (fanout-design.md §4.5).
func monitorEscalation(ctx context.Context, clock clock.Clock, configuration FanOutConfiguration, rc statisticsSource, router *EscalatingFanOutRouter) {
	start := clock.Now()
	for !router.IsEscalated() {
		t, tChan := clock.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-tChan:
		}
		if configuration.HeapBudget > 0 && readHeapObjectsBytes() >= configuration.HeapBudget {
			router.Escalate("HeapBudget")
		} else if configuration.EscalateAfter > 0 && clock.Now().Sub(start) >= configuration.EscalateAfter {
			if statistics := rc.GetStatistics(); statistics.EvaluatingKeys > 0 && statistics.EvaluatableKeys > statistics.EvaluatingKeys {
				router.Escalate("UnusedParallelism")
			}
		}
	}
}
