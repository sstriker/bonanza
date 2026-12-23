package buildersim

import (
	"slices"
)

// fanOutStage is the step at which the evaluation of a key by a builder
// is.
type fanOutStage uint8

const (
	// Waiting for a cache lookup goroutine to perform the initial
	// lookups of the graphlet and the value.
	stageLookupQueued fanOutStage = iota
	stageLookingUp
	// An initial lookup hit. Waiting for the dependencies it
	// yielded to become known, and for a goroutine to perform the
	// subsequent lookup.
	stageWaitingForLookup
	stageSubsequentLookupQueued
	stageSubsequentLookup
	// The lookups missed, and the key is a cut point that has not
	// been started (cutPoints).
	stageCutPoint
	// Part of a task that no builder has started yet. An idle
	// goroutine may still take it.
	stageTaskQueued
	// Part of a started task, and not evaluated by this builder.
	stageDelegated
	// Waiting for, or being evaluated by, an evaluation goroutine.
	stageEvaluationQueued
	stageEvaluating
	// An evaluation found that dependencies are missing. Waiting
	// for them to become known.
	stageBlocked
	stageDone
	stageFailed
	stageTainted
)

// readPhase is the cache read that an eventRead completes.
type readPhase uint8

const (
	readGraphlet readPhase = iota
	readValue
	readSubsequent
)

// keyStateFlags are properties of the state of a key.
type keyStateFlags uint16

const (
	// Never handed out to other builders (again).
	flagLocalOnly keyStateFlags = 1 << iota
	// A task reported the key stored.
	flagConsumed
	flagMustUploadGraphlet
	flagGraphletWritten
	// The key was attempted to be evaluated, finding that some of
	// its dependencies are missing.
	flagDiscovered
	// How the value of the key was obtained.
	flagComputed
	flagValueHit
	flagGraphletHit
	// The initial lookup hit the graphlet, as opposed to the
	// value.
	flagGraphletLookup
	// The key is part of a started task.
	flagDelegated
	// The key is requested by the build or task the builder is
	// running.
	flagRequested
)

// fanOutKeyState is the state of a key on a builder, corresponding to
// a KeyState of RecursiveComputer.
type fanOutKeyState struct {
	key     int32
	pending int32
	// The number of sequential cache reads on the critical path of
	// the key so far, and the number of hand-offs.
	round int32
	hops  int32
	// The neighbours in cutPoints.
	prev, next int32
	// A dependency that failed or is tainted, or -1.
	failedDependency int32
	// The first entry in the list of keys waiting for this key, or
	// -1.
	waiters   int32
	sequence  uint32
	flags     keyStateFlags
	stage     fanOutStage
	lostTasks uint8
	// The number of started tasks of this builder that contained
	// the key.
	handOuts uint8
}

func (st *fanOutKeyState) isFinished() bool {
	return st.stage >= stageDone
}

// waiterEntry is an entry of the linked list of keys waiting for a
// key.
type waiterEntry struct {
	state, next int32
}

// remoteItem is work for a goroutine that runs with the concurrency
// used for remote calls.
type remoteItem struct {
	state int32
	kind  uint8
}

const (
	remoteInitialLookup uint8 = iota
	remoteSubsequentLookup
	remoteEvaluation
)

// fifo is a first-in first-out queue.
type fifo[T any] struct {
	items []T
	head  int
}

func (q *fifo[T]) len() int { return len(q.items) - q.head }

func (q *fifo[T]) push(item T) { q.items = append(q.items, item) }

func (q *fifo[T]) front() T { return q.items[q.head] }

func (q *fifo[T]) pop() T {
	item := q.items[q.head]
	q.head++
	if q.head >= 1024 && q.head*2 >= len(q.items) {
		q.items = append(q.items[:0], q.items[q.head:]...)
		q.head = 0
	}
	return item
}

const stateChunkSize = 4096

// fanOutSession is the evaluation of the build by a builder: a
// RecursiveComputer and its fanOut. A builder keeps it between tasks
// if sessions are enabled.
type fanOutSession struct {
	sim     *fanOutSimulation
	builder *fanOutBuilder
	// The depth of the task the builder is running, 0 for the
	// builder that received the build.
	depth   int
	dropped bool
	// The task stopped at a failure. The session is dropped once
	// the task has finished.
	stopped bool

	index  map[int32]int32
	chunks [][]fanOutKeyState
	count  int
	// Lists of keys waiting for other keys.
	waiterEntries []waiterEntry

	remoteQueue fifo[remoteItem]
	remoteBusy  int
	localQueue  fifo[int32]
	localBusy   int
	sequence    uint32

	// fanOut: cutPoints, in the order in which they would have
	// been queued, and the tasks of this builder.
	cutHead, cutTail int32
	cutCount         int
	queued           []*fanOutTask
	executing        []*fanOutTask
	// The number of tasks that may be queued: one initially and
	// after a task was abandoned, and one more for every task that
	// a builder starts.
	window        int
	retryAfter    float64
	retryInterval float64
	retryPending  bool
	noBuilders    bool

	// The task the builder is running (nil for the builder that
	// received the build), and the states of its requested keys.
	task               *fanOutTask
	requested          []int32
	remainingRequested int
}

func (sim *fanOutSimulation) newSession(b *fanOutBuilder, depth int) *fanOutSession {
	s := &fanOutSession{
		sim:           sim,
		builder:       b,
		depth:         depth,
		index:         map[int32]int32{},
		cutHead:       -1,
		cutTail:       -1,
		window:        1,
		retryInterval: sim.minimumRetry,
	}
	b.session = s
	return s
}

func (s *fanOutSession) state(idx int32) *fanOutKeyState {
	return &s.chunks[idx/stateChunkSize][idx%stateChunkSize]
}

// drop the session, discarding all work in progress.
func (s *fanOutSession) drop() {
	if s.dropped {
		return
	}
	s.cancelOwnTasks()
	s.dropped = true
	if s.builder.session == s {
		s.builder.session = nil
	}
	s.index = nil
	s.chunks = nil
	s.waiterEntries = nil
}

// isActive returns whether the builder is running the build or a task
// using this session.
func (s *fanOutSession) isActive() bool {
	if s == s.sim.root {
		return !s.sim.rootDone
	}
	return s.task != nil
}

func (s *fanOutSession) isLookup(key int32) bool {
	return s.sim.parameters.Policy.Lookups && s.sim.graph.lookups[key]
}

func (s *fanOutSession) overBudget() bool {
	budget := s.sim.parameters.KeyStateBudget
	return budget > 0 && s.count > budget
}

func (s *fanOutSession) mayTakeCutPoints() bool {
	return !s.overBudget() || (s.noBuilders && len(s.executing) == 0)
}

// request a key, creating its state if the builder has none yet. It
// is created in the round in which it is requested.
func (s *fanOutSession) request(key, round int32) int32 {
	if idx, ok := s.index[key]; ok {
		return idx
	}
	idx := int32(s.count)
	if idx%stateChunkSize == 0 {
		s.chunks = append(s.chunks, make([]fanOutKeyState, stateChunkSize))
	}
	s.count++
	s.index[key] = idx
	s.builder.peak = max(s.builder.peak, s.count)
	st := s.state(idx)
	*st = fanOutKeyState{
		key:              key,
		round:            round,
		prev:             -1,
		next:             -1,
		failedDependency: -1,
		waiters:          -1,
	}
	if s.sim.graph.mustHoist[key] {
		st.flags |= flagMustUploadGraphlet
	}
	if len(s.sim.graph.dependencies[key]) == 0 {
		// Keys without dependencies are provided as part of
		// the build, or have a constant value.
		st.stage = stageDone
	} else {
		st.stage = stageLookupQueued
		s.remoteQueue.push(remoteItem{state: idx, kind: remoteInitialLookup})
	}
	return idx
}

// requestKeys requests the keys of the build or of a task. Keys of
// tasks are never handed out again, and their graphlets are always
// written.
func (s *fanOutSession) requestKeys(keys []int32) {
	s.requested = make([]int32, 0, len(keys))
	s.remainingRequested = 0
	for _, key := range keys {
		idx := s.request(key, 0)
		st := s.state(idx)
		if st.flags&flagRequested != 0 {
			continue
		}
		st.flags |= flagRequested
		if s.task != nil {
			st.flags |= flagLocalOnly
			s.evaluateLocally(idx)
		}
		s.requireGraphletUpload(idx)
		s.requested = append(s.requested, idx)
		if !st.isFinished() {
			s.remainingRequested++
		}
	}
}

// wait lets a key wait for a dependency. It returns false if the
// dependency is already known.
func (s *fanOutSession) wait(waiter, dependency int32) bool {
	st := s.state(dependency)
	if st.isFinished() {
		s.merge(waiter, dependency)
		return false
	}
	s.waiterEntries = append(s.waiterEntries, waiterEntry{state: waiter, next: st.waiters})
	st.waiters = int32(len(s.waiterEntries) - 1)
	return true
}

// merge the properties of a dependency that became known into the key
// waiting for it.
func (s *fanOutSession) merge(waiter, dependency int32) {
	stWaiter, stDependency := s.state(waiter), s.state(dependency)
	stWaiter.round = max(stWaiter.round, stDependency.round)
	stWaiter.hops = max(stWaiter.hops, stDependency.hops)
	if stDependency.stage != stageDone && stWaiter.failedDependency < 0 {
		stWaiter.failedDependency = dependency
	}
}

// kick lets idle goroutines pick up work, and submits a task if there
// is a surplus of cut points. It is called after every change.
func (s *fanOutSession) kick() {
	if s.dropped {
		return
	}
	s.dispatchRemote()
	s.dispatchLocal()
	s.trigger()
}

func (s *fanOutSession) dispatchRemote() {
	for s.remoteBusy < s.sim.parameters.LookupConcurrency && s.remoteQueue.len() > 0 {
		item := s.remoteQueue.pop()
		st := s.state(item.state)
		s.remoteBusy++
		switch item.kind {
		case remoteInitialLookup:
			st.stage = stageLookingUp
			if s.sim.graph.usesGraphlets {
				s.read(item.state, readGraphlet)
			} else if s.isLookup(st.key) {
				s.remoteBusy--
				s.toCompute(item.state)
			} else {
				s.read(item.state, readValue)
			}
		case remoteSubsequentLookup:
			st.stage = stageSubsequentLookup
			s.read(item.state, readSubsequent)
		case remoteEvaluation:
			s.startEvaluation(item.state)
		}
	}
}

func (s *fanOutSession) dispatchLocal() {
	mayTakeCutPoints := s.mayTakeCutPoints()
	for s.localBusy < s.sim.parameters.Slots {
		idx := int32(-1)
		if s.localQueue.len() > 0 {
			idx = s.localQueue.front()
		}
		if mayTakeCutPoints && s.cutHead >= 0 && (idx < 0 || s.state(s.cutHead).sequence < s.state(idx).sequence) {
			idx = s.cutHead
			s.removeCutPoint(idx)
		} else if idx >= 0 {
			s.localQueue.pop()
		} else if idx = s.takeQueuedTaskKey(); idx < 0 {
			break
		}
		s.localBusy++
		s.startEvaluation(idx)
	}
}

// read an entry from the cache. The goroutine performing it is held
// until the read completes.
func (s *fanOutSession) read(idx int32, phase readPhase) {
	s.sim.result.Reads++
	s.state(idx).round++
	s.sim.schedule(s.sim.roundTrip, fanOutEvent{kind: eventRead, phase: uint8(phase), state: idx, session: s})
}

func (s *fanOutSession) readCompleted(idx int32, phase readPhase) {
	st := s.state(idx)
	key := st.key
	switch phase {
	case readGraphlet:
		if s.sim.graphletAt[key] <= s.sim.now {
			st.flags |= flagGraphletLookup
			s.waitForLookup(idx, s.sim.graph.hoistedDependencies[key])
		} else if s.isLookup(key) {
			// Values of lookups are never written.
			s.remoteBusy--
			s.toCompute(idx)
		} else {
			s.read(idx, readValue)
		}
	case readValue:
		if s.sim.valueAt[key] <= s.sim.now {
			s.waitForLookup(idx, s.sim.graph.dependencies[key])
		} else {
			s.remoteBusy--
			s.toCompute(idx)
		}
	case readSubsequent:
		// Within a single build all values are consistent, so
		// the subsequent lookup always hits.
		s.remoteBusy--
		if st.flags&flagGraphletLookup != 0 {
			s.finishKey(idx, stageDone, flagGraphletHit)
		} else {
			s.finishKey(idx, stageDone, flagValueHit)
		}
	}
}

// waitForLookup requests the dependencies yielded by an initial
// lookup. If all of them are known, the goroutine performs the
// subsequent lookup right away.
func (s *fanOutSession) waitForLookup(idx int32, dependencies []int32) {
	st := s.state(idx)
	st.stage = stageWaitingForLookup
	st.pending = 0
	for _, dependency := range dependencies {
		if s.wait(idx, s.request(dependency, s.state(idx).round)) {
			s.state(idx).pending++
		}
	}
	st = s.state(idx)
	if st.pending == 0 {
		st.stage = stageSubsequentLookup
		s.read(idx, readSubsequent)
	} else {
		s.remoteBusy--
	}
}

// toCompute is called when the lookups of a key missed.
func (s *fanOutSession) toCompute(idx int32) {
	st := s.state(idx)
	if st.flags&flagConsumed != 0 && st.flags&flagLocalOnly == 0 {
		// A task reported the key stored, but it cannot be
		// found.
		s.sim.result.KeysNotFound++
		st.flags |= flagLocalOnly
	}
	if s.sim.parameters.FanOut && s.sim.graph.properties[st.key].IsCutPoint && st.flags&flagLocalOnly == 0 {
		s.appendCutPoint(idx)
		return
	}
	s.pushEvaluation(idx)
}

func (s *fanOutSession) nextSequence() uint32 {
	s.sequence++
	return s.sequence
}

func (s *fanOutSession) pushEvaluation(idx int32) {
	st := s.state(idx)
	st.stage = stageEvaluationQueued
	st.sequence = s.nextSequence()
	if s.sim.graph.properties[st.key].IsRemote {
		s.remoteQueue.push(remoteItem{state: idx, kind: remoteEvaluation})
	} else {
		s.localQueue.push(idx)
	}
}

func (s *fanOutSession) appendCutPoint(idx int32) {
	st := s.state(idx)
	st.stage = stageCutPoint
	st.sequence = s.nextSequence()
	st.prev, st.next = s.cutTail, -1
	if s.cutTail >= 0 {
		s.state(s.cutTail).next = idx
	} else {
		s.cutHead = idx
	}
	s.cutTail = idx
	s.cutCount++
}

func (s *fanOutSession) removeCutPoint(idx int32) {
	st := s.state(idx)
	if st.prev >= 0 {
		s.state(st.prev).next = st.next
	} else {
		s.cutHead = st.next
	}
	if st.next >= 0 {
		s.state(st.next).prev = st.prev
	} else {
		s.cutTail = st.prev
	}
	st.prev, st.next = -1, -1
	s.cutCount--
}

// evaluateLocally queues a cut point that must not be handed out
// (again) for evaluation, if no goroutine has taken it yet.
func (s *fanOutSession) evaluateLocally(idx int32) {
	switch s.state(idx).stage {
	case stageCutPoint:
		s.removeCutPoint(idx)
		s.pushEvaluation(idx)
	case stageTaskQueued:
		s.pushEvaluation(idx)
	}
}

// takeQueuedTaskKey returns a key of the task that was submitted last
// and that no builder has started yet, for a goroutine that has no
// other work. If the task is started later on, the key is evaluated
// twice.
func (s *fanOutSession) takeQueuedTaskKey() int32 {
	if !s.mayTakeCutPoints() {
		return -1
	}
	for i := len(s.queued) - 1; i >= 0; i-- {
		t := s.queued[i]
		for t.nextKey < len(t.keys) {
			idx := s.index[t.keys[t.nextKey]]
			t.nextKey++
			if s.state(idx).stage == stageTaskQueued {
				return idx
			}
		}
	}
	return -1
}

// startEvaluation lets a goroutine evaluate a key. If dependencies
// are missing, the attempt only discovers them.
func (s *fanOutSession) startEvaluation(idx int32) {
	sim := s.sim
	st := s.state(idx)
	st.stage = stageEvaluating
	key := st.key
	cost := sim.graph.properties[key].Cost
	discoveryCost := min(sim.discoveryCost, cost)
	computes := true
	if st.failedDependency >= 0 {
		cost = 0
	} else if st.flags&flagDiscovered != 0 {
		cost -= discoveryCost
	} else {
		dependencies := sim.graph.dependencies[key]
		allKnown := true
		for _, dependency := range dependencies {
			if dependencyIdx, ok := s.index[dependency]; !ok || !s.state(dependencyIdx).isFinished() {
				allKnown = false
				break
			}
		}
		if allKnown {
			for _, dependency := range dependencies {
				s.merge(idx, s.index[dependency])
			}
			if st.failedDependency >= 0 {
				cost = 0
			}
		} else {
			cost = discoveryCost
			computes = false
		}
	}
	if computes && st.failedDependency < 0 {
		sim.result.Computed++
		sim.result.ComputeCounts[key]++
	}
	sim.result.CPU += cost
	phase := uint8(0)
	if computes {
		phase = 1
	}
	sim.schedule(cost, fanOutEvent{kind: eventEvaluated, phase: phase, state: idx, session: s})
}

func (s *fanOutSession) evaluationCompleted(idx int32, computed bool) {
	st := s.state(idx)
	key := st.key
	if s.sim.graph.properties[key].IsRemote {
		s.remoteBusy--
	} else {
		s.localBusy--
	}
	if !computed {
		st.flags |= flagDiscovered
		st.stage = stageBlocked
		st.pending = 0
		for _, dependency := range s.sim.graph.dependencies[key] {
			if s.wait(idx, s.request(dependency, s.state(idx).round)) {
				s.state(idx).pending++
			}
		}
		if s.state(idx).pending == 0 {
			s.pushEvaluation(idx)
		}
		return
	}
	if st.failedDependency >= 0 {
		if s.sim.parameters.KeepGoing {
			s.finishKey(idx, stageTainted, 0)
		} else {
			s.finishKey(idx, stageFailed, 0)
		}
	} else if s.sim.failing[key] {
		s.finishKey(idx, stageFailed, 0)
	} else {
		s.finishKey(idx, stageDone, flagComputed)
	}
}

// writeGraphletIfNeeded writes the graphlet of a key that this
// builder evaluated, if the policy requires it.
func (s *fanOutSession) writeGraphletIfNeeded(idx int32) {
	st := s.state(idx)
	if !s.sim.graph.usesGraphlets || st.stage != stageDone || st.flags&(flagComputed|flagValueHit) == 0 || st.flags&flagGraphletWritten != 0 {
		return
	}
	if st.flags&flagMustUploadGraphlet != 0 || s.sim.graph.heights[st.key] >= s.sim.parameters.Policy.MinimumGraphletHeight {
		st.flags |= flagGraphletWritten
		s.sim.writeGraphlet(st.key)
	}
}

// requireGraphletUpload ensures that the graphlet of a key is written,
// and those of the keys hoisted from it, transitively.
func (s *fanOutSession) requireGraphletUpload(idx int32) {
	stack := []int32{idx}
	for len(stack) > 0 {
		i := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		st := s.state(i)
		if st.flags&flagMustUploadGraphlet != 0 && i != idx {
			continue
		}
		st.flags |= flagMustUploadGraphlet
		if st.stage == stageDone {
			s.writeGraphletIfNeeded(i)
			for _, dependency := range s.sim.graph.hoistedDependencies[st.key] {
				if dependencyIdx, ok := s.index[dependency]; ok && s.state(dependencyIdx).flags&flagMustUploadGraphlet == 0 {
					stack = append(stack, dependencyIdx)
				}
			}
		}
	}
}

// finishKey is called when the value of a key becomes known, or it
// failed.
func (s *fanOutSession) finishKey(idx int32, stage fanOutStage, how keyStateFlags) {
	sim := s.sim
	st := s.state(idx)
	st.stage = stage
	if stage == stageDone {
		st.flags |= how
		if how == flagComputed && !s.isLookup(st.key) {
			sim.writeValue(st.key)
		}
		if st.flags&flagMustUploadGraphlet != 0 {
			s.requireGraphletUpload(idx)
		} else {
			s.writeGraphletIfNeeded(idx)
		}
	}

	for i := st.waiters; i >= 0; i = s.waiterEntries[i].next {
		waiter := s.waiterEntries[i].state
		s.merge(waiter, idx)
		stWaiter := s.state(waiter)
		stWaiter.pending--
		if stWaiter.pending == 0 {
			switch stWaiter.stage {
			case stageWaitingForLookup:
				stWaiter.stage = stageSubsequentLookupQueued
				s.remoteQueue.push(remoteItem{state: waiter, kind: remoteSubsequentLookup})
			case stageBlocked:
				s.pushEvaluation(waiter)
			}
		}
	}
	st.waiters = -1

	if st.flags&flagRequested != 0 {
		s.requestedFinished(idx)
	}
}

func (s *fanOutSession) requestedFinished(idx int32) {
	st := s.state(idx)
	s.remainingRequested--
	failed := st.stage != stageDone && !s.sim.parameters.KeepGoing
	if s == s.sim.root {
		if failed || s.remainingRequested == 0 {
			s.sim.completeRoot()
		}
	} else if s.task != nil {
		if failed {
			s.finishTask(true)
		} else {
			s.maybeFinishTask()
		}
	}
}

// maybeFinishTask finishes the task the builder is running once all
// requested keys are evaluated, and all of its own tasks have
// returned.
func (s *fanOutSession) maybeFinishTask() {
	if s.task != nil && s.remainingRequested == 0 && len(s.executing) == 0 {
		s.finishTask(false)
	}
}

// finishTask reports the outcomes of the requested keys of the task
// the builder is running. If the task stopped at a failure, the
// builder's own tasks are cancelled.
func (s *fanOutSession) finishTask(stopped bool) {
	t := s.task
	t.outcomes = make([]taskKeyOutcome, len(t.keys))
	for i, key := range t.keys {
		idx := s.index[key]
		st := s.state(idx)
		st.flags &^= flagRequested
		o := &t.outcomes[i]
		o.rounds, o.hops = st.round, st.hops
		switch st.stage {
		case stageDone:
			o.kind = keyOutcomeStored
		case stageFailed:
			o.kind = keyOutcomeFailed
			for j := idx; j >= 0 && len(o.stack) <= s.count; j = s.state(j).failedDependency {
				o.stack = append(o.stack, s.state(j).key)
			}
		case stageTainted:
			o.kind = keyOutcomeTainted
		default:
			o.kind = keyOutcomeNotEvaluated
		}
	}
	if stopped {
		s.stopped = true
		s.cancelOwnTasks()
	} else {
		s.abandonQueuedTasks()
	}
	s.task = nil
	s.requested = nil
	// The task returns once its writes are acknowledged.
	s.sim.schedule(s.sim.roundTrip, fanOutEvent{kind: eventTaskFinished, task: t})
}

// cancelOwnTasks is called when the builder no longer awaits the
// results of its tasks. The scheduler stops them after a delay.
func (s *fanOutSession) cancelOwnTasks() {
	s.abandonQueuedTasks()
	for _, t := range s.executing {
		s.sim.schedule(s.sim.cancelDelay, fanOutEvent{kind: eventTaskCancelled, task: t})
	}
	s.executing = nil
}

// abandonQueuedTask abandons a task of this builder that no builder
// has started. Its keys return to cutPoints, unless a goroutine has
// taken them.
func (s *fanOutSession) abandonQueuedTask(t *fanOutTask) {
	s.sim.abandon(t)
	s.queued = slices.DeleteFunc(s.queued, func(other *fanOutTask) bool { return other == t })
	if s.dropped {
		return
	}
	for _, key := range t.keys {
		if idx := s.index[key]; s.state(idx).stage == stageTaskQueued {
			s.appendCutPoint(idx)
		}
	}
}

func (s *fanOutSession) abandonQueuedTasks() {
	for len(s.queued) > 0 {
		s.abandonQueuedTask(s.queued[len(s.queued)-1])
	}
}

// trigger submits tasks while there is a surplus of cut points.
func (s *fanOutSession) trigger() {
	sim := s.sim
	p := sim.parameters
	if !p.FanOut || !s.isActive() {
		return
	}
	for len(s.queued) < s.window && len(s.queued)+len(s.executing) < p.MaximumConcurrentTasks {
		surplus := s.cutCount
		if !s.overBudget() {
			surplus -= p.Slots - s.localBusy
		}
		if surplus <= 0 || (surplus < p.MaximumTaskSize && len(s.queued) > 0) {
			// Tasks that are not full are only submitted
			// while no other task is waiting to be started.
			return
		}
		if sim.now < s.retryAfter {
			if !s.retryPending {
				s.retryPending = true
				sim.schedule(s.retryAfter-sim.now, fanOutEvent{kind: eventRetry, session: s})
			}
			return
		}

		// Hand out the cut points that would be evaluated last.
		keys := make([]int32, min(surplus, p.MaximumTaskSize))
		for i := len(keys) - 1; i >= 0; i-- {
			idx := s.cutTail
			st := s.state(idx)
			keys[i] = st.key
			s.removeCutPoint(idx)
			st.stage = stageTaskQueued
		}
		t := &fanOutTask{
			submitter: s,
			keys:      keys,
			state:     taskQueued,
			depth:     s.depth + 1,
		}
		s.queued = append(s.queued, t)
		sim.result.TasksSubmitted++
		sim.schedule(sim.taskLatency, fanOutEvent{kind: eventTaskAvailable, task: t})
		sim.schedule(sim.probeTime, fanOutEvent{kind: eventTaskDeadline, task: t})
	}
}

// taskStarted is called when a builder starts a task of this builder.
// Its keys that no goroutine has taken become delegated.
func (s *fanOutSession) taskStarted(t *fanOutTask) {
	s.queued = slices.DeleteFunc(s.queued, func(other *fanOutTask) bool { return other == t })
	s.executing = append(s.executing, t)
	s.window = min(s.window+1, s.sim.parameters.MaximumQueuedTasks)
	s.noBuilders = false
	s.retryInterval = s.sim.minimumRetry
	for _, key := range t.keys {
		idx := s.index[key]
		st := s.state(idx)
		st.flags |= flagDelegated
		st.handOuts++
		s.sim.result.MaximumHandOuts = max(s.sim.result.MaximumHandOuts, int(st.handOuts))
		if st.stage == stageTaskQueued {
			st.stage = stageDelegated
		} else {
			s.sim.result.KeysEvaluatedTwice++
		}
	}
}

// receiveResult processes the result of a task of this builder.
func (s *fanOutSession) receiveResult(t *fanOutTask) {
	i := slices.Index(s.executing, t)
	if i < 0 {
		return
	}
	s.executing = slices.Delete(s.executing, i, i+1)
	for i, key := range t.keys {
		idx := s.index[key]
		st := s.state(idx)
		st.flags &^= flagDelegated
		o := &t.outcomes[i]
		switch o.kind {
		case keyOutcomeStored:
			if st.stage == stageDelegated {
				// Look the key up once more, which now
				// finds the graphlet the task wrote.
				st.flags |= flagConsumed
				st.round += o.rounds
				st.hops = max(st.hops, o.hops+1)
				st.stage = stageLookupQueued
				s.remoteQueue.push(remoteItem{state: idx, kind: remoteInitialLookup})
			}
		case keyOutcomeFailed, keyOutcomeTainted:
			if st.stage == stageDelegated {
				st.flags |= flagLocalOnly
				s.pushEvaluation(idx)
			}
			for _, stackKey := range o.stack {
				if stackIdx, ok := s.index[stackKey]; ok && s.sim.graph.properties[stackKey].IsCutPoint {
					s.state(stackIdx).flags |= flagLocalOnly
					s.evaluateLocally(stackIdx)
				}
			}
		case keyOutcomeNotEvaluated:
			if st.stage == stageDelegated {
				s.sim.result.KeysTakenBack++
				st.lostTasks++
				if int(st.lostTasks) >= s.sim.parameters.MaximumLostTasks {
					st.flags |= flagLocalOnly
					s.pushEvaluation(idx)
				} else {
					s.appendCutPoint(idx)
				}
			}
		}
	}
	s.maybeFinishTask()
}
