// Package jobserver implements the server side of the GNU make jobserver
// protocol, allowing actions to coordinate how many jobs they run in
// parallel.
package jobserver

import (
	"math"
	"math/bits"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pipe is a FIFO through which a single action obtains tokens. Actions
// take a token by reading a byte, and return it by writing it back.
//
// Unread(), TryTake() and Put() are called with the lock of the pool
// held. The function provided to WaitReadable() acquires it. Close() is
// called without holding it, as it waits for WaitReadable() to return.
type pipe interface {
	// Unread returns the number of tokens that are in the pipe,
	// meaning that the action is not using them.
	Unread() (int, error)
	// TryTake removes up to len(buffer) tokens from the pipe,
	// without waiting for the action to return any.
	TryTake(buffer []byte) (int, error)
	// Put adds up to len(tokens) tokens to the pipe, without
	// waiting for there to be space.
	Put(tokens []byte) (int, error)
	// WaitReadable calls a function every time the pipe may have
	// become readable, until it returns true. It returns an error
	// if the pipe is closed, or if waiting is not supported.
	WaitReadable(f func() bool) error
	Close() error
}

// member is an action that obtains tokens from the pool through a pipe.
type member struct {
	pipe pipe
	// Number of tokens that were put into the pipe, minus the ones
	// that were taken out again by the pool.
	given int
	// Number of tokens the action can put to use. Actions that have
	// tokens left in their pipe don't benefit from getting many more
	// of them.
	demand int
	// Number of tokens the action is guaranteed to get if it can put
	// them to use, based on the size class of its runner.
	floor int
	// Number of tokens that the action should have.
	target int
	// Whether a goroutine is waiting for the action to return tokens.
	reclaiming bool
	// Whether the pipe does not support waiting for it to become
	// readable, meaning that tokens can only be reclaimed by
	// rebalance().
	cannotWait bool
	// Whether the action has completed.
	removed bool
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
	// Tokens to write into pipes.
	tokens []byte

	lock sync.Mutex
	// Number of actions that are running, regardless of whether they
	// obtain tokens. Each of them runs at least one job.
	running int
	members []*member
	// Whether a goroutine is redistributing tokens periodically.
	ticking bool
	// Scratch space for rebalance() and reading from pipes.
	order  []*member
	buffer []byte

	// Counters of tokens, which are exported as metrics. For
	// tokens that are given, the following holds at all times:
	//
	//     sum(given) = written - taken - returned - lost
	tokensWritten  uint64
	tokensTaken    uint64
	tokensReturned uint64
	tokensLost     uint64
	tokensExcess   uint64
	pipeErrors     [pipeOperationCount]uint64
}

// Runner of the worker, which may run actions concurrently.
type Runner struct {
	Concurrency uint64
	SizeClass   uint32
}

// jobsOfSizeClass returns the number of jobs that an action running on
// a worker of a given size class may run, which the pool guarantees
// actions as far as they can use them. Size class zero means that all
// workers of a platform have the same size, which is treated as one.
func jobsOfSizeClass(sizeClass uint32) uint64 {
	return uint64(max(sizeClass, 1))
}

// NewPool creates a pool that attempts to let actions run no more than
// a given number of jobs at a time. While multiple actions obtain
// tokens, they are redistributed at the provided interval.
//
// Actions are guaranteed the jobs of the size class of their runner. If
// the slots don't permit all runners to run that many jobs at the same
// time, an error is returned. Without slots, every action runs a single
// job.
func NewPool(slots int, interval time.Duration, runners []Runner) (*Pool, error) {
	if slots > 0 {
		var runnerJobs uint64
		for _, runner := range runners {
			high, jobs := bits.Mul64(runner.Concurrency, jobsOfSizeClass(runner.SizeClass))
			sum, carry := bits.Add64(runnerJobs, jobs, 0)
			if high != 0 || carry != 0 {
				sum = math.MaxUint64
			}
			runnerJobs = sum
		}
		if runnerJobs > uint64(slots) {
			return nil, status.Errorf(codes.InvalidArgument, "Runners may run %d jobs in total, being their concurrency times their size class, which exceeds the %d slots of the jobserver", runnerJobs, slots)
		}
	}
	tokens := make([]byte, slots)
	for i := range tokens {
		tokens[i] = '+'
	}
	return &Pool{
		slots:    slots,
		interval: interval,
		tokens:   tokens,
		buffer:   make([]byte, max(slots, 1)),
	}, nil
}

// Add an action that does not obtain tokens to the pool. As it runs a
// job, fewer tokens are available to others. The function that is
// returned must be called exactly once, when the action completes.
func (p *Pool) Add() func() {
	p.lock.Lock()
	p.running++
	p.rebalance()
	p.lock.Unlock()
	return p.remove
}

func (p *Pool) remove() {
	p.lock.Lock()
	p.running--
	p.rebalance()
	p.lock.Unlock()
}

// addPipe adds an action that obtains tokens through a pipe. The
// function that is returned must be called exactly once, when the
// action has completed. Any tokens it still holds at that point become
// available to others.
func (p *Pool) addPipe(pipe pipe, sizeClass uint32) func() {
	m := &member{
		pipe: pipe,
		// The action runs one job without obtaining a token.
		floor: int(min(jobsOfSizeClass(sizeClass)-1, uint64(p.slots))),
	}
	p.lock.Lock()
	p.running++
	p.members = append(p.members, m)
	if len(p.members) >= 2 && !p.ticking {
		p.ticking = true
		go p.tick()
	}
	p.rebalance()
	p.lock.Unlock()

	return func() {
		p.lock.Lock()
		p.running--
		m.removed = true
		i := slices.Index(p.members, m)
		p.members = slices.Delete(p.members, i, i+1)

		// Take any tokens out of the pipe, as processes of the
		// action may outlive it. These were returned. Tokens
		// held by processes that crashed, got killed or exited
		// without returning them are reclaimed as lost.
		taken := p.tryTake(m, math.MaxInt)
		returned := min(taken, m.given)
		p.tokensReturned += uint64(returned)
		p.tokensLost += uint64(m.given - returned)
		p.tokensExcess += uint64(taken - returned)
		m.given = 0

		p.rebalance()
		p.lock.Unlock()
		pipe.Close()
	}
}

// tick redistributes tokens while multiple actions obtain them. With a
// single action, there is nothing to redistribute.
func (p *Pool) tick() {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for range ticker.C {
		p.lock.Lock()
		if len(p.members) < 2 {
			p.ticking = false
			p.lock.Unlock()
			return
		}
		p.rebalance()
		p.lock.Unlock()
	}
}

// unread returns the number of tokens in the pipe of an action. If
// this cannot be determined, the action is assumed to use all tokens.
func (p *Pool) unread(m *member) int {
	unread, err := m.pipe.Unread()
	if err != nil {
		p.pipeErrors[pipeOperationUnread]++
		return 0
	}
	return unread
}

// tryTake removes up to a given number of tokens from the pipe of an
// action, without adjusting the number of tokens it has been given.
func (p *Pool) tryTake(m *member, count int) int {
	taken := 0
	for taken < count {
		n, err := m.pipe.TryTake(p.buffer[:min(count-taken, len(p.buffer))])
		taken += n
		if err != nil {
			p.pipeErrors[pipeOperationTake]++
			break
		}
		if n == 0 {
			break
		}
	}
	return taken
}

// rebalance moves tokens to the actions that are able to use them.
//
// Errors on pipes are counted, but don't cause actions to fail. They
// only cause actions to run with less parallelism.
func (p *Pool) rebalance() {
	for _, m := range p.members {
		unread := p.unread(m)
		if excess := unread - m.given; excess > 0 {
			// The action wrote more tokens than it read.
			// Take them out, so that the action can't use
			// more tokens than it was given.
			taken := p.tryTake(m, excess)
			p.tokensExcess += uint64(taken)
			unread -= taken
		}
		m.demand = math.MaxInt
		if unread > 0 {
			// Keep one token available, so that we can tell
			// when the action needs more of them.
			m.demand = m.given - unread + 1
		}
	}

	// Every action may run a single job without obtaining a token.
	spare := max(p.slots-p.running, 0)
	p.order = append(p.order[:0], p.members...)
	allocate(spare, p.order)
	clear(p.order)

	available := spare
	for _, m := range p.members {
		if surplus := m.given - m.target; surplus > 0 {
			taken := p.tryTake(m, surplus)
			p.tokensTaken += uint64(taken)
			m.given -= taken
			if m.given > m.target && !m.reclaiming && !m.cannotWait {
				m.reclaiming = true
				go p.reclaim(m)
			}
		}
		available -= m.given
	}
	for _, m := range p.members {
		if count := min(m.target-m.given, available); count > 0 {
			put, err := m.pipe.Put(p.tokens[:count])
			if err != nil {
				p.pipeErrors[pipeOperationPut]++
			}
			p.tokensWritten += uint64(put)
			m.given += put
			available -= put
		}
	}
}

// reclaim takes tokens from an action that has too many of them, as
// soon as it returns them. If we were to only do this periodically, the
// action would always be able to use them again before we get to it.
func (p *Pool) reclaim(m *member) {
	if m.pipe.WaitReadable(func() bool {
		p.lock.Lock()
		defer p.lock.Unlock()
		if m.removed {
			return true
		}
		if surplus := m.given - m.target; surplus > 0 {
			if taken := p.tryTake(m, surplus); taken > 0 {
				p.tokensTaken += uint64(taken)
				m.given -= taken
				p.rebalance()
			}
		}
		if m.given > m.target {
			return false
		}
		m.reclaiming = false
		return true
	}) != nil {
		// The action completed, or waiting is not supported.
		// In the latter case, leave reclaiming tokens to
		// rebalance().
		p.lock.Lock()
		m.reclaiming = false
		m.cannotWait = !m.removed
		p.lock.Unlock()
	}
}
