package evaluation_test

import (
	"testing"
	"time"

	model_evaluation "bonanza.build/pkg/model/evaluation"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/stretchr/testify/require"
)

func TestSessionCache(t *testing.T) {
	newClock := func(t *testing.T) (clock.Clock, chan<- time.Time) {
		timerChannel := make(chan time.Time)
		return &cacheTestClock{
			Clock: clock.SystemClock,
			newTimer: func(d time.Duration) (clock.Timer, <-chan time.Time) {
				require.Equal(t, time.Minute, d)
				return time.NewTimer(time.Hour), timerChannel
			},
		}, timerChannel
	}
	newSession := func() (*model_evaluation.SessionForTesting, <-chan struct{}) {
		closed := make(chan struct{})
		return &model_evaluation.SessionForTesting{Closed: func() { close(closed) }}, closed
	}
	isClosed := func(closed <-chan struct{}) bool {
		select {
		case <-closed:
			return true
		default:
			return false
		}
	}
	noHeap := func(collectGarbage bool) uint64 { return 0 }

	t.Run("Reuse", func(t *testing.T) {
		testClock, _ := newClock(t)
		// Sessions should only be reused for the same build and
		// attempt, and only by a single task at a time.
		c := model_evaluation.NewSessionCacheForTesting(testClock, time.Minute, 0, noHeap)
		_, ok := c.Acquire("build1", 0)
		require.False(t, ok)
		session1, closed1 := newSession()
		c.Release("build1", 0, session1)
		_, ok = c.Acquire("build2", 0)
		require.False(t, ok)
		session, ok := c.Acquire("build1", 0)
		require.True(t, ok)
		require.Same(t, session1, session)
		_, ok = c.Acquire("build1", 0)
		require.False(t, ok)
		require.False(t, isClosed(closed1))
	})

	t.Run("NewAttempt", func(t *testing.T) {
		testClock, _ := newClock(t)
		// If a build restarts evaluation, sessions of its previous
		// attempts should be dropped. Tasks of previous attempts
		// should not affect sessions of later ones.
		c := model_evaluation.NewSessionCacheForTesting(testClock, time.Minute, 0, noHeap)
		session1, closed1 := newSession()
		c.Release("build1", 1, session1)
		session2, closed2 := newSession()
		c.Release("build2", 0, session2)
		_, ok := c.Acquire("build1", 0)
		require.False(t, ok)
		require.False(t, isClosed(closed1))
		_, ok = c.Acquire("build1", 2)
		require.False(t, ok)
		require.True(t, isClosed(closed1))
		require.False(t, isClosed(closed2))
	})

	t.Run("OtherBuild", func(t *testing.T) {
		testClock, _ := newClock(t)
		c := model_evaluation.NewSessionCacheForTesting(testClock, time.Minute, 0, noHeap)
		session1, closed1 := newSession()
		c.Release("build1", 0, session1)
		session2, closed2 := newSession()
		c.Release("build2", 0, session2)
		c.DropAll()
		require.True(t, isClosed(closed1))
		require.True(t, isClosed(closed2))
		_, ok := c.Acquire("build1", 0)
		require.False(t, ok)
	})

	t.Run("IdleTimeout", func(t *testing.T) {
		testClock, timerChannel := newClock(t)
		c := model_evaluation.NewSessionCacheForTesting(testClock, time.Minute, 0, noHeap)
		session1, closed1 := newSession()
		c.Release("build1", 0, session1)
		timerChannel <- time.Time{}
		<-closed1
		_, ok := c.Acquire("build1", 0)
		require.False(t, ok)

		// If disabled, sessions should be dropped immediately.
		c = model_evaluation.NewSessionCacheForTesting(testClock, 0, 0, noHeap)
		session2, closed2 := newSession()
		c.Release("build1", 0, session2)
		require.True(t, isClosed(closed2))
	})

	t.Run("HeapBudget", func(t *testing.T) {
		testClock, _ := newClock(t)
		// Drop as many sessions as needed, starting with the one
		// that was used least recently.
		sessionsClosed := []<-chan struct{}{}
		garbageBytes := uint64(0)
		c := model_evaluation.NewSessionCacheForTesting(testClock, time.Minute, 250, func(collectGarbage bool) uint64 {
			if collectGarbage {
				garbageBytes = 0
			}
			heapBytes := garbageBytes
			for _, closed := range sessionsClosed {
				if !isClosed(closed) {
					heapBytes += 100
				}
			}
			return heapBytes
		})
		release := func(buildID string) {
			session, closed := newSession()
			sessionsClosed = append(sessionsClosed, closed)
			c.Release(buildID, 0, session)
		}
		release("build1")
		release("build2")

		// Garbage should not cause sessions to be dropped.
		session1, ok := c.Acquire("build1", 0)
		require.True(t, ok)
		garbageBytes = 1000
		c.Release("build1", 0, session1)
		require.False(t, isClosed(sessionsClosed[0]))
		require.False(t, isClosed(sessionsClosed[1]))

		release("build3")
		require.False(t, isClosed(sessionsClosed[0]))
		require.True(t, isClosed(sessionsClosed[1]))
		require.False(t, isClosed(sessionsClosed[2]))
	})
}
