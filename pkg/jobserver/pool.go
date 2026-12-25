// Package jobserver implements the server side of the GNU make jobserver
// protocol, allowing build actions to coordinate how many jobs they run
// in parallel.
package jobserver

import (
	"math"
	"sync"
	"time"
)

// pipe is a FIFO through which a single action obtains tokens. Actions
// take a token by reading a byte, and return it by writing it back.
type pipe interface {
	// Unread returns the number of tokens that are in the pipe,
	// meaning that the action is not using them.
	Unread() (int, error)
	// TryTake removes up to a given number of tokens from the pipe,
	// without waiting for the action to return any.
	TryTake(count int) (int, error)
	// WaitTake removes a single token from the pipe, waiting for the
	// action to return one if needed. It is interrupted by Close().
	WaitTake() error
	// Put adds up to a given number of tokens to the pipe, without
	// waiting for there to be space.
	Put(count int) (int, error)
	Close() error
}

// member is an action that is currently using the pool.
type member struct {
	pipe pipe
	// Number of tokens that were put into the pipe, minus the ones
	// that were taken out again by us.
	given int
	// Number of tokens that the action should have.
	target int
	// Whether a goroutine is waiting for the action to return tokens.
	reclaiming bool
}

// Pool of job slots that is shared by all actions that run on a worker.
//
// Every action has its own pipe. If they were to share one, tokens that
// are held by actions that crash or get killed would be lost. It would
// also permit actions to interfere with each other. The downside is that
// tokens need to be moved between pipes, depending on which actions are
// able to use them.
type Pool struct {
	slots    int
	interval time.Duration

	lock    sync.Mutex
	members map[*member]struct{}
}

// NewPool creates a pool that attempts to let actions run no more than
// a given number of jobs at a time. While actions are running, tokens
// are redistributed at the provided interval.
func NewPool(slots int, interval time.Duration) *Pool {
	return &Pool{
		slots:    slots,
		interval: interval,
		members:  map[*member]struct{}{},
	}
}

// Slots returns the total number of jobs that may be run at a time.
func (p *Pool) Slots() int {
	return p.slots
}

// add an action to the pool. The function that is returned must be
// called when the action completes. Any tokens it still holds at that
// point become available to others.
func (p *Pool) add(pipe pipe) func() {
	m := &member{pipe: pipe}
	p.lock.Lock()
	p.members[m] = struct{}{}
	if len(p.members) == 1 {
		go p.run()
	}
	p.rebalance()
	p.lock.Unlock()

	return sync.OnceFunc(func() {
		p.lock.Lock()
		delete(p.members, m)
		p.rebalance()
		p.lock.Unlock()
		pipe.Close()
	})
}

// run redistributes tokens until there are no actions left.
func (p *Pool) run() {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for range ticker.C {
		p.lock.Lock()
		if len(p.members) == 0 {
			p.lock.Unlock()
			return
		}
		p.rebalance()
		p.lock.Unlock()
	}
}

// rebalance moves tokens to the actions that are able to use them.
//
// Errors on pipes are ignored. They only cause actions to run with less
// parallelism, which is not a reason to let them fail.
func (p *Pool) rebalance() {
	members := make([]*member, 0, len(p.members))
	clients := make([]client, 0, len(p.members))
	for m := range p.members {
		unread, err := m.pipe.Unread()
		if err != nil {
			unread = 0
		}
		if excess := unread - m.given; excess > 0 {
			// The action wrote more tokens than it read.
			m.pipe.TryTake(excess)
			unread = m.given
		}
		demand := math.MaxInt
		if unread > 0 {
			// Keep one token available, so that we can tell
			// when the action needs more of them.
			demand = m.given - unread + 1
		}
		members = append(members, m)
		clients = append(clients, client{given: m.given, demand: demand})
	}

	// Every action may run a single job without obtaining a token.
	tokens := max(p.slots-len(members), 0)
	available := tokens
	targets := allocate(tokens, clients)
	for i, m := range members {
		m.target = targets[i]
		if surplus := m.given - m.target; surplus > 0 {
			if taken, err := m.pipe.TryTake(surplus); err == nil {
				m.given -= taken
			}
			if m.given > m.target && !m.reclaiming {
				m.reclaiming = true
				go p.reclaim(m)
			}
		}
		available -= m.given
	}
	for _, m := range members {
		if count := min(m.target-m.given, available); count > 0 {
			if put, err := m.pipe.Put(count); err == nil {
				m.given += put
				available -= put
			}
		}
	}
}

// reclaim takes tokens from an action that has too many of them, as soon
// as it returns them. If we were to only do this periodically, the
// action would always be able to use them again before we get to it.
func (p *Pool) reclaim(m *member) {
	for {
		err := m.pipe.WaitTake()

		p.lock.Lock()
		if err == nil {
			m.given--
			if m.given < m.target {
				// The action should have more tokens by
				// now, so let it keep this one.
				if put, err := m.pipe.Put(1); err == nil {
					m.given += put
				}
			}
		}
		if err != nil || m.given <= m.target {
			m.reclaiming = false
			p.lock.Unlock()
			return
		}
		p.lock.Unlock()
	}
}
