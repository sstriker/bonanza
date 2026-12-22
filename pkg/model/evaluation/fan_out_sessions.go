package evaluation

import (
	"slices"
	"sync"
	"time"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	fanOutSessionsPrometheusMetrics sync.Once

	fanOutSessionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fan_out_sessions_total",
			Help:      "Number of tasks of other builders that were executed, partitioned by whether they were able to reuse keys that were evaluated by a previous task of the same build.",
		},
		[]string{"outcome"},
	)
	fanOutSessionsReused  = fanOutSessionsTotal.WithLabelValues("reused")
	fanOutSessionsCreated = fanOutSessionsTotal.WithLabelValues("created")

	fanOutSessionsDroppedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fan_out_sessions_dropped_total",
			Help:      "Number of times keys that were evaluated by tasks of other builders were removed from memory, partitioned by whether this was done because the heap exceeded its budget, no more tasks were received for some time, the build restarted evaluation, or this builder started to evaluate another build.",
		},
		[]string{"reason"},
	)
	fanOutSessionsDroppedHeapBudget  = fanOutSessionsDroppedTotal.WithLabelValues("heap_budget")
	fanOutSessionsDroppedIdleTimeout = fanOutSessionsDroppedTotal.WithLabelValues("idle_timeout")
	fanOutSessionsDroppedNewAttempt  = fanOutSessionsDroppedTotal.WithLabelValues("new_attempt")
	fanOutSessionsDroppedOtherBuild  = fanOutSessionsDroppedTotal.WithLabelValues("other_build")
)

func registerFanOutSessionsMetrics() {
	fanOutSessionsPrometheusMetrics.Do(func() {
		prometheus.MustRegister(fanOutSessionsTotal)
		prometheus.MustRegister(fanOutSessionsDroppedTotal)
	})
}

// fanOutSessionKey identifies the build on whose behalf tasks are
// executed. Tasks for which it is identical only differ in terms of the
// keys that are requested, and the attempt.
type fanOutSessionKey struct {
	buildID      string
	instanceName string
	// How objects of the build are referenced and encoded.
	objectFormat string
}

// fanOutSession is the state that can be reused by successive tasks of the
// same build.
type fanOutSession interface {
	comparable

	// close releases all resources associated with the session. It is
	// not called while a task is using the session.
	close()
}

// idleFanOutSession is a session that is not used by a task.
type idleFanOutSession[TSession fanOutSession] struct {
	key     fanOutSessionKey
	attempt uint32
	session TSession
	// Closed when the session is removed from the cache.
	removed chan struct{}
}

// fanOutSessionCache holds on to sessions of tasks that have completed, so
// that subsequent tasks of the same build don't need to obtain the same
// keys from the cache once more.
//
// TODO: Let the scheduler prefer builders that already have a session of
// the build.
//
// TODO: The budget is only enforced after tasks complete. Also bound the
// amount of memory that is used by a single task.
type fanOutSessionCache[TSession fanOutSession] struct {
	clock           clock.Clock
	idleTimeout     time.Duration
	heapBudgetBytes uint64
	// Returns the size of the heap. If the argument is set, garbage is
	// collected first. Otherwise, the size may be outdated.
	getHeapBytes func(collectGarbage bool) uint64

	lock sync.Mutex
	// Sessions that are not in use, sorted by the time they were used.
	idleSessions []*idleFanOutSession[TSession]
}

// newFanOutSessionCache creates a cache that does not contain any
// sessions. If idleTimeout is zero, sessions are not retained. If
// heapBudgetBytes is zero, the size of the heap is not taken into account.
func newFanOutSessionCache[TSession fanOutSession](clock clock.Clock, idleTimeout time.Duration, heapBudgetBytes uint64, getHeapBytes func(collectGarbage bool) uint64) *fanOutSessionCache[TSession] {
	registerFanOutSessionsMetrics()
	return &fanOutSessionCache[TSession]{
		clock:           clock,
		idleTimeout:     idleTimeout,
		heapBudgetBytes: heapBudgetBytes,
		getHeapBytes:    getHeapBytes,
	}
}

// drop sessions for which a function returns true.
func (c *fanOutSessionCache[TSession]) drop(counter prometheus.Counter, shouldDrop func(s *idleFanOutSession[TSession]) bool) {
	var dropped []*idleFanOutSession[TSession]
	c.lock.Lock()
	c.idleSessions = slices.DeleteFunc(c.idleSessions, func(s *idleFanOutSession[TSession]) bool {
		if shouldDrop(s) {
			dropped = append(dropped, s)
			return true
		}
		return false
	})
	c.lock.Unlock()

	for _, s := range dropped {
		close(s.removed)
		s.session.close()
		counter.Inc()
	}
}

// dropAll drops all sessions that are not in use. It should be called when
// starting to evaluate a build, so that all memory can be used by it.
func (c *fanOutSessionCache[TSession]) dropAll() {
	c.drop(fanOutSessionsDroppedOtherBuild, func(s *idleFanOutSession[TSession]) bool { return true })
}

// acquire a session for executing a task. Until it is released, it can't
// be used by other tasks. If no session exists, false is returned, and the
// caller should create one. Sessions of previous attempts to evaluate the
// build are dropped, as no more tasks will be created for those.
func (c *fanOutSessionCache[TSession]) acquire(key fanOutSessionKey, attempt uint32) (TSession, bool) {
	c.drop(fanOutSessionsDroppedNewAttempt, func(s *idleFanOutSession[TSession]) bool {
		return s.key == key && s.attempt < attempt
	})

	c.lock.Lock()
	defer c.lock.Unlock()
	for i, s := range c.idleSessions {
		if s.key == key && s.attempt == attempt {
			c.idleSessions = slices.Delete(c.idleSessions, i, i+1)
			close(s.removed)
			fanOutSessionsReused.Inc()
			return s.session, true
		}
	}
	fanOutSessionsCreated.Inc()
	var none TSession
	return none, false
}

// release a session after executing a task, so that it can be used by
// other tasks. If the heap exceeds its budget, the sessions that were used
// least recently are dropped. This may include the provided one.
func (c *fanOutSessionCache[TSession]) release(key fanOutSessionKey, attempt uint32, session TSession) {
	if c.idleTimeout <= 0 {
		session.close()
		return
	}

	// The size of the heap that was measured most recently may include
	// objects that were only used by the task. It is only worth
	// collecting garbage if that size exceeds the budget.
	if c.heapBudgetBytes > 0 && c.getHeapBytes(false) > c.heapBudgetBytes {
		for c.getHeapBytes(true) > c.heapBudgetBytes {
			c.lock.Lock()
			if len(c.idleSessions) == 0 {
				c.lock.Unlock()
				session.close()
				fanOutSessionsDroppedHeapBudget.Inc()
				return
			}
			leastRecentlyUsed := c.idleSessions[0]
			c.lock.Unlock()
			c.drop(fanOutSessionsDroppedHeapBudget, func(s *idleFanOutSession[TSession]) bool { return s == leastRecentlyUsed })
		}
	}

	released := &idleFanOutSession[TSession]{
		key:     key,
		attempt: attempt,
		session: session,
		removed: make(chan struct{}),
	}
	timer, timerChannel := c.clock.NewTimer(c.idleTimeout)
	c.lock.Lock()
	c.idleSessions = append(c.idleSessions, released)
	c.lock.Unlock()
	go func() {
		select {
		case <-timerChannel:
			c.drop(fanOutSessionsDroppedIdleTimeout, func(s *idleFanOutSession[TSession]) bool { return s == released })
		case <-released.removed:
			timer.Stop()
		}
	}()
}
