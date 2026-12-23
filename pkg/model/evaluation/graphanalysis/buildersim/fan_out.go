package buildersim

import (
	"math"
	"time"

	"bonanza.build/pkg/model/evaluation/graphanalysis"
)

// FanOutParameters describes a pool of builders that evaluates a cold
// build, and how builders hand out keys to each other.
type FanOutParameters struct {
	// The cache policy of the builders.
	Policy CachePolicy

	// The number of builders, and the number of keys each of them
	// evaluates concurrently (local_evaluation_concurrency). Cache
	// lookups and the evaluation of remote keys run with a separate
	// concurrency (remote_evaluation_concurrency).
	Builders          int
	Slots             int
	LookupConcurrency int

	// Whether builders hand out cut points to other builders. If
	// not set, every builder evaluates everything itself.
	FanOut bool

	// The time a single read of the cache takes, which is also the
	// time after which writes are visible to other builders.
	RoundTrip time.Duration
	// The time between submitting a task and the scheduler offering
	// it to builders, and between a task completing and its
	// submitter receiving its result.
	TaskLatency time.Duration
	// The CPU time of an attempt to evaluate a key that finds that
	// some of its dependencies are missing. It is part of the cost
	// of the key, not added to it.
	DiscoveryCost time.Duration

	// If no builder starts a task within ProbeTime, all tasks of its
	// submitter that have not started are abandoned. No tasks are
	// submitted for a while afterwards, starting at
	// MinimumRetryInterval and doubling up to MaximumRetryInterval.
	ProbeTime            time.Duration
	MinimumRetryInterval time.Duration
	MaximumRetryInterval time.Duration
	// The time after which the scheduler stops a task whose result
	// is no longer awaited (OperationWithNoWaitersTimeout).
	CancelDelay time.Duration

	// Whether builders keep the evaluation of a build between tasks,
	// and for how long they do so while idle.
	Sessions        bool
	SessionIdleTime time.Duration

	// The maximum number of keys per task, and the maximum number
	// of tasks of a builder that have not started, respectively
	// have not returned. The number of tasks that may be waiting to
	// be started is one initially and after a task was abandoned,
	// and grows by one for every task that a builder starts.
	// MaximumLostTasks is the number of tasks that may lose a key
	// before the builder evaluates it itself.
	MaximumTaskSize        int
	MaximumQueuedTasks     int
	MaximumConcurrentTasks int
	MaximumLostTasks       int
	// The number of key states above which a builder hands out all
	// cut points, and only evaluates them itself while no builder
	// starts its tasks. Zero means no budget.
	KeyStateBudget int

	// Keys whose evaluation fails, and whether evaluation continues
	// past failures (keep_going). Keys depending on a failure fail
	// as well, or are tainted under keep_going.
	Failing   map[graphanalysis.Key]struct{}
	KeepGoing bool
}

// NewFanOutParameters returns the parameters of the design for a
// given number of builders and slots, with fan-out enabled and no
// latencies.
func NewFanOutParameters(policy CachePolicy, builders, slots int) FanOutParameters {
	return FanOutParameters{
		Policy:                 policy,
		Builders:               builders,
		Slots:                  slots,
		LookupConcurrency:      100,
		FanOut:                 true,
		ProbeTime:              5 * time.Second,
		MinimumRetryInterval:   5 * time.Second,
		MaximumRetryInterval:   time.Minute,
		CancelDelay:            time.Minute,
		Sessions:               true,
		SessionIdleTime:        time.Minute,
		MaximumTaskSize:        64,
		MaximumQueuedTasks:     32,
		MaximumConcurrentTasks: 32,
		MaximumLostTasks:       2,
	}
}

// FanOutResult contains the outcome of a simulated build.
type FanOutResult struct {
	// The time at which the builder that received the build has
	// evaluated all requested keys, and the time at which the last
	// builder finished its build or task.
	Makespan, End float64
	// Whether a requested key failed, and the number of keys of the
	// build that never became known (cycles).
	Failed bool
	Stuck  int

	// CPU time spent computing keys, and the CPU time those keys
	// would have taken had every key been computed once.
	CPU, DistinctCPU float64
	// The part of CPU of evaluations started after Makespan, by
	// tasks that builders keep running until they complete or the
	// scheduler stops them.
	CPUAfterMakespan float64
	// The number of times keys were computed, and the number of
	// distinct keys computed.
	Computed, DistinctComputed int
	// For every key of FanOutGraph.Keys(), the number of times it
	// was computed.
	ComputeCounts []uint32

	// Cache entries read, and sequential reads on the critical path
	// of the build. Hops is the number of hand-offs on the critical
	// path.
	Reads, Rounds, Hops int
	// Cache entries written.
	ValuesWritten, GraphletsWritten int

	// Tasks, by what happened to them.
	TasksSubmitted, TasksStarted, TasksAbandoned, TasksCompleted, TasksCancelled int
	// Keys in started tasks; of these, keys returned without an
	// outcome, keys whose value could not be found afterwards, and
	// keys a builder had already started evaluating itself.
	KeysHandedOut, KeysTakenBack, KeysNotFound, KeysEvaluatedTwice int
	// The largest number of started tasks of a single builder that
	// contained the same key.
	MaximumHandOuts int
	// The largest depth of a started task. Tasks submitted by the
	// builder that received the build have depth 1.
	Depth int
	// The largest number of key states held by a builder, and by
	// the builder that received the build.
	PeakKeyStates, RootPeakKeyStates int
}

// fanOutEventKind is the type of an event of the simulation.
type fanOutEventKind uint8

const (
	// A cache read of a key completed (phase is a readPhase).
	eventRead fanOutEventKind = iota
	// An attempt to evaluate a key completed (phase is 1 if the
	// value was computed).
	eventEvaluated
	// A task is offered to builders.
	eventTaskAvailable
	// The deadline of a task by which a builder must start it.
	eventTaskDeadline
	// A task's evaluation has finished and its writes are
	// acknowledged.
	eventTaskFinished
	// The submitter of a task receives its result.
	eventTaskResult
	// A builder may submit tasks again.
	eventRetry
	// An idle builder drops its session.
	eventSessionExpiry
	// The scheduler stops a task whose result is not awaited.
	eventTaskCancelled
)

type fanOutEvent struct {
	time     float64
	sequence uint64
	kind     fanOutEventKind
	phase    uint8
	state    int32
	session  *fanOutSession
	task     *fanOutTask
	builder  *fanOutBuilder
	gen      uint64
}

// fanOutEventHeap is a priority queue of events, ordered by time. Events
// at the same time are processed in the order in which they were
// created, so that results are deterministic.
type fanOutEventHeap []fanOutEvent

func (h fanOutEventHeap) less(i, j int) bool {
	if h[i].time != h[j].time {
		return h[i].time < h[j].time
	}
	return h[i].sequence < h[j].sequence
}

func (h *fanOutEventHeap) push(e fanOutEvent) {
	*h = append(*h, e)
	q := *h
	for i := len(q) - 1; i > 0; {
		parent := (i - 1) / 2
		if !q.less(i, parent) {
			break
		}
		q[i], q[parent] = q[parent], q[i]
		i = parent
	}
}

func (h *fanOutEventHeap) pop() fanOutEvent {
	q := *h
	e := q[0]
	last := len(q) - 1
	q[0] = q[last]
	q = q[:last]
	for i := 0; ; {
		smallest, left, right := i, 2*i+1, 2*i+2
		if left < len(q) && q.less(left, smallest) {
			smallest = left
		}
		if right < len(q) && q.less(right, smallest) {
			smallest = right
		}
		if smallest == i {
			break
		}
		q[i], q[smallest] = q[smallest], q[i]
		i = smallest
	}
	*h = q
	return e
}

// taskState is the state of a task.
type taskState uint8

const (
	taskQueued taskState = iota
	taskExecuting
	taskAbandoned
	taskFinished
	taskCancelled
)

// keyOutcomeKind is the outcome of a requested key of a task.
type keyOutcomeKind uint8

const (
	keyOutcomeNotEvaluated keyOutcomeKind = iota
	keyOutcomeStored
	keyOutcomeFailed
	keyOutcomeTainted
)

type taskKeyOutcome struct {
	kind   keyOutcomeKind
	rounds int32
	hops   int32
	// For failed keys, the keys from the requested key down to the
	// one that failed.
	stack []int32
}

type fanOutTask struct {
	submitter *fanOutSession
	keys      []int32
	// The number of keys that goroutines of the submitter have
	// considered taking before the task started.
	nextKey  int
	state    taskState
	depth    int
	runner   *fanOutSession
	outcomes []taskKeyOutcome
}

type fanOutBuilder struct {
	session     *fanOutSession
	busy        bool
	inIdleQueue bool
	idleGen     uint64
	peak        int
}

// fanOutSimulation contains the state of a call to
// FanOutGraph.Simulate().
type fanOutSimulation struct {
	graph      *FanOutGraph
	parameters *FanOutParameters
	result     FanOutResult

	roundTrip, taskLatency, discoveryCost float64
	probeTime, minimumRetry, maximumRetry float64
	cancelDelay, sessionIdleTime          float64
	failing                               []bool
	now                                   float64
	events                                fanOutEventHeap
	sequence                              uint64
	valueAt, graphletAt                   []float64
	builders                              []*fanOutBuilder
	idleBuilders                          []*fanOutBuilder
	availableTasks                        []*fanOutTask
	root                                  *fanOutSession
	rootDone                              bool
	cpuAtMakespan                         float64
}

func seconds(d time.Duration) float64 {
	return d.Seconds()
}

// Simulate the evaluation of the graph as a cold build by a pool of
// builders. The build is received by the first builder.
func (g *FanOutGraph) Simulate(parameters *FanOutParameters) FanOutResult {
	n := len(g.keys)
	sim := &fanOutSimulation{
		graph:           g,
		parameters:      parameters,
		roundTrip:       seconds(parameters.RoundTrip),
		taskLatency:     seconds(parameters.TaskLatency),
		discoveryCost:   seconds(parameters.DiscoveryCost),
		probeTime:       seconds(parameters.ProbeTime),
		minimumRetry:    seconds(parameters.MinimumRetryInterval),
		maximumRetry:    seconds(parameters.MaximumRetryInterval),
		cancelDelay:     seconds(parameters.CancelDelay),
		sessionIdleTime: seconds(parameters.SessionIdleTime),
		failing:         make([]bool, n),
		valueAt:         make([]float64, n),
		graphletAt:      make([]float64, n),
	}
	sim.result.ComputeCounts = make([]uint32, n)
	for i, key := range g.keys {
		_, sim.failing[i] = parameters.Failing[key]
		sim.valueAt[i] = math.Inf(1)
		sim.graphletAt[i] = math.Inf(1)
	}
	for range max(parameters.Builders, 1) {
		sim.builders = append(sim.builders, &fanOutBuilder{})
	}
	for _, b := range sim.builders[1:] {
		sim.setIdle(b)
	}

	// The first builder receives the build.
	rootBuilder := sim.builders[0]
	rootBuilder.busy = true
	sim.root = sim.newSession(rootBuilder, 0)
	sim.root.requestKeys(g.roots)
	if sim.root.remainingRequested == 0 {
		sim.completeRoot()
	}
	sim.root.kick()

	for len(sim.events) > 0 {
		e := sim.events.pop()
		sim.now = e.time
		sim.process(e)
	}
	if !sim.rootDone {
		sim.result.Makespan = sim.now
		for i := range sim.root.count {
			if !sim.root.state(int32(i)).isFinished() {
				sim.result.Stuck++
			}
		}
	}

	if sim.rootDone {
		sim.result.CPUAfterMakespan = sim.result.CPU - sim.cpuAtMakespan
	}
	for i, count := range sim.result.ComputeCounts {
		if count > 0 {
			sim.result.DistinctComputed++
			sim.result.DistinctCPU += g.properties[i].Cost
		}
	}
	for _, b := range sim.builders {
		sim.result.PeakKeyStates = max(sim.result.PeakKeyStates, b.peak)
	}
	sim.result.RootPeakKeyStates = rootBuilder.peak
	return sim.result
}

func (sim *fanOutSimulation) schedule(delay float64, e fanOutEvent) {
	sim.sequence++
	e.time = sim.now + delay
	e.sequence = sim.sequence
	sim.events.push(e)
}

func (sim *fanOutSimulation) process(e fanOutEvent) {
	switch e.kind {
	case eventRead:
		if s := e.session; !s.dropped {
			s.readCompleted(e.state, readPhase(e.phase))
			s.kick()
		}
	case eventEvaluated:
		if s := e.session; !s.dropped {
			s.evaluationCompleted(e.state, e.phase == 1)
			s.kick()
		}
	case eventTaskAvailable:
		if e.task.state == taskQueued {
			sim.availableTasks = append(sim.availableTasks, e.task)
			sim.startTasks()
		}
	case eventTaskDeadline:
		if t := e.task; t.state == taskQueued {
			s := t.submitter
			s.abandonQueuedTasks()
			s.window = 1
			s.noBuilders = true
			s.retryAfter = sim.now + s.retryInterval
			s.retryInterval = min(2*s.retryInterval, sim.maximumRetry)
			s.kick()
		}
	case eventTaskFinished:
		sim.taskFinished(e.task)
	case eventTaskResult:
		if s := e.task.submitter; !s.dropped {
			s.receiveResult(e.task)
			s.kick()
		}
	case eventRetry:
		if s := e.session; !s.dropped {
			s.retryPending = false
			s.kick()
		}
	case eventSessionExpiry:
		if b := e.builder; !b.busy && b.idleGen == e.gen && b.session != nil {
			b.session.drop()
		}
	case eventTaskCancelled:
		if t := e.task; t.state == taskExecuting {
			t.state = taskCancelled
			sim.result.TasksCancelled++
			s := t.runner
			s.cancelOwnTasks()
			s.drop()
			sim.setIdle(s.builder)
		}
	}
}

// abandon a task that no builder has started.
func (sim *fanOutSimulation) abandon(t *fanOutTask) {
	t.state = taskAbandoned
	sim.result.TasksAbandoned++
}

// setIdle marks a builder as being able to start tasks.
func (sim *fanOutSimulation) setIdle(b *fanOutBuilder) {
	sim.result.End = max(sim.result.End, sim.now)
	b.busy = false
	b.idleGen++
	if b.session != nil {
		sim.schedule(sim.sessionIdleTime, fanOutEvent{kind: eventSessionExpiry, builder: b, gen: b.idleGen})
	}
	if !b.inIdleQueue {
		b.inIdleQueue = true
		sim.idleBuilders = append(sim.idleBuilders, b)
	}
	sim.startTasks()
}

// startTasks lets idle builders start tasks offered by the
// scheduler, in the order in which they were offered. The builder
// that has been idle the longest starts the next task.
func (sim *fanOutSimulation) startTasks() {
	for len(sim.availableTasks) > 0 && len(sim.idleBuilders) > 0 {
		t := sim.availableTasks[0]
		sim.availableTasks = sim.availableTasks[1:]
		if t.state != taskQueued {
			continue
		}
		b := sim.idleBuilders[0]
		sim.idleBuilders = sim.idleBuilders[1:]
		b.inIdleQueue = false
		if b.busy {
			continue
		}
		sim.startTask(t, b)
	}
}

func (sim *fanOutSimulation) startTask(t *fanOutTask, b *fanOutBuilder) {
	t.state = taskExecuting
	sim.result.TasksStarted++
	sim.result.KeysHandedOut += len(t.keys)
	sim.result.Depth = max(sim.result.Depth, t.depth)
	t.submitter.taskStarted(t)
	t.submitter.kick()

	b.busy = true
	s := b.session
	if !sim.parameters.Sessions || s == nil {
		if s != nil {
			s.drop()
		}
		s = sim.newSession(b, t.depth)
	}
	s.depth = t.depth
	s.task = t
	t.runner = s
	s.requestKeys(t.keys)
	if s.remainingRequested == 0 {
		s.finishTask(false)
	}
	s.kick()
}

// taskFinished is called when a builder has completed a task and its
// writes are acknowledged.
func (sim *fanOutSimulation) taskFinished(t *fanOutTask) {
	if t.state != taskExecuting {
		return
	}
	t.state = taskFinished
	sim.result.TasksCompleted++
	s := t.runner
	if s.stopped || !sim.parameters.Sessions || s.overBudget() {
		s.drop()
	}
	sim.schedule(sim.taskLatency, fanOutEvent{kind: eventTaskResult, task: t})
	sim.setIdle(s.builder)
}

// completeRoot is called when the builder that received the build has
// evaluated all requested keys, or one of them failed.
func (sim *fanOutSimulation) completeRoot() {
	if sim.rootDone {
		return
	}
	sim.rootDone = true
	sim.result.Makespan = sim.now
	sim.cpuAtMakespan = sim.result.CPU
	s := sim.root
	for _, idx := range s.requested {
		st := s.state(idx)
		sim.result.Rounds = max(sim.result.Rounds, int(st.round))
		sim.result.Hops = max(sim.result.Hops, int(st.hops))
		if st.stage != stageDone {
			sim.result.Failed = true
		}
	}
	s.drop()
	sim.setIdle(s.builder)
}

func (sim *fanOutSimulation) writeValue(key int32) {
	sim.result.ValuesWritten++
	sim.valueAt[key] = min(sim.valueAt[key], sim.now+sim.roundTrip)
}

func (sim *fanOutSimulation) writeGraphlet(key int32) {
	sim.result.GraphletsWritten++
	sim.graphletAt[key] = min(sim.graphletAt[key], sim.now+sim.roundTrip)
}
