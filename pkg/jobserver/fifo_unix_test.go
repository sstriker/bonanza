//go:build freebsd || linux

package jobserver_test

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"bonanza.build/pkg/jobserver"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// action that takes tokens from a jobserver, the way GNU make does.
type action struct {
	t       *testing.T
	fd      int
	release func()
}

func newPool(t *testing.T, slots int) *jobserver.Pool {
	pool, err := jobserver.NewPool(slots, 5*time.Millisecond, nil)
	require.NoError(t, err)
	return pool
}

func newAction(t *testing.T, pool *jobserver.Pool) *action {
	return newActionWithSizeClass(t, pool, 0)
}

func newActionWithSizeClass(t *testing.T, pool *jobserver.Pool, sizeClass uint32) *action {
	path := filepath.Join(t.TempDir(), "fifo")
	require.NoError(t, unix.Mkfifo(path, 0o600))
	release, err := pool.AddFIFO(path, sizeClass)
	require.NoError(t, err)
	a := &action{t: t}
	a.release = func() {
		if release != nil {
			release()
			release = nil
		}
	}
	t.Cleanup(a.release)
	fd, err := unix.Open(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	a.fd = fd
	t.Cleanup(func() { unix.Close(fd) })
	return a
}

func (a *action) tryTake(count int) int {
	n, err := unix.Read(a.fd, make([]byte, count))
	if err == unix.EAGAIN {
		return 0
	}
	require.NoError(a.t, err)
	return n
}

// take waits until exactly the requested number of tokens are obtained.
func (a *action) take(count int) {
	a.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if count -= a.tryTake(count); count == 0 {
			return
		}
		require.True(a.t, time.Now().Before(deadline), "Timed out waiting for %d more tokens", count)
	}
}

// takeAll returns how many tokens can be obtained if they get
// redistributed a couple of times.
func (a *action) takeAll() int {
	count := 0
	for deadline := time.Now().Add(100 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		count += a.tryTake(100)
	}
	return count
}

func (a *action) put(count int) {
	n, err := unix.Write(a.fd, make([]byte, count))
	require.NoError(a.t, err)
	require.Equal(a.t, count, n)
}

func TestPoolFIFO(t *testing.T) {
	t.Run("SingleAction", func(t *testing.T) {
		// Actions may run one job without holding a token. All
		// of the others should be available immediately.
		a := newAction(t, newPool(t, 8))
		require.Equal(t, 7, a.tryTake(100))
		require.Equal(t, 0, a.takeAll())
		a.put(7)
		a.take(7)
	})

	t.Run("IdleActionsDontHoldTokens", func(t *testing.T) {
		pool := newPool(t, 8)
		a1, a2 := newAction(t, pool), newAction(t, pool)
		// Of the six tokens that remain, one should be kept
		// available for the action that's not using any.
		a1.take(5)
		require.Equal(t, 0, a1.takeAll())
		a2.take(1)
		require.Equal(t, 0, a2.takeAll())
	})

	t.Run("ReclaimFromBusyAction", func(t *testing.T) {
		pool := newPool(t, 8)
		a1 := newAction(t, pool)
		a1.take(7)

		// There is nothing to give to the second action until
		// the first one completes some of its jobs.
		a2 := newAction(t, pool)
		require.Equal(t, 0, a2.takeAll())

		// Even though the first action keeps on requesting
		// tokens, both should end up having an equal amount.
		held1, held2 := 7, 0
		for deadline := time.Now().Add(10 * time.Second); held1 > 3 || held2 < 3; {
			require.True(t, time.Now().Before(deadline))
			a1.put(1)
			held1--
			// Give the pool the opportunity to respond, just
			// like it takes time to launch a job.
			time.Sleep(time.Millisecond)
			held1 += a1.tryTake(1)
			held2 += a2.tryTake(1)
			require.LessOrEqual(t, held1+held2, 7)
		}
	})

	t.Run("KilledAction", func(t *testing.T) {
		// Tokens that are never returned should become available
		// to others once the action has completed.
		pool := newPool(t, 8)
		a1 := newAction(t, pool)
		a1.take(7)
		a2 := newAction(t, pool)
		require.Equal(t, 0, a2.takeAll())
		a1.release()
		a2.take(7)
		require.Equal(t, 0, a2.takeAll())
	})

	t.Run("ForgedTokens", func(t *testing.T) {
		// Actions that write tokens they never read should not
		// be able to take tokens from others, or stall them by
		// filling up their own FIFO. As tokens can't be told
		// apart, they can use the ones they were given twice.
		pool := newPool(t, 8)
		a1, a2 := newAction(t, pool), newAction(t, pool)
		a1.take(3)
		for {
			if _, err := unix.Write(a1.fd, make([]byte, 4096)); err != nil {
				require.Equal(t, unix.EAGAIN, err)
				break
			}
		}
		a2.take(3)
		time.Sleep(100 * time.Millisecond)
		require.LessOrEqual(t, a1.takeAll(), 3)
		a1.release()
		a2.take(4)
		require.Equal(t, 0, a2.takeAll())
	})

	t.Run("MoreActionsThanSlots", func(t *testing.T) {
		pool := newPool(t, 8)
		var actions []*action
		for range 10 {
			actions = append(actions, newAction(t, pool))
		}
		for _, a := range actions {
			require.Equal(t, 0, a.tryTake(1))
		}
		for _, a := range actions[1:] {
			a.release()
		}
		actions[0].take(7)
	})

	t.Run("NoSlots", func(t *testing.T) {
		// Without slots, every action runs a single job.
		pool := newPool(t, 0)
		a1, a2 := newAction(t, pool), newAction(t, pool)
		require.Equal(t, 0, a1.takeAll())
		require.Equal(t, 0, a2.takeAll())
	})

	t.Run("ActionsWithoutFIFO", func(t *testing.T) {
		// Actions that don't obtain tokens still run one job
		// each, leaving fewer tokens for the others.
		pool := newPool(t, 8)
		release1, release2 := pool.Add(), pool.Add()
		a := newAction(t, pool)
		a.take(5)
		require.Equal(t, 0, a.takeAll())
		release1()
		release2()
		a.take(2)
		require.Equal(t, 0, a.takeAll())
	})

	t.Run("ProtocolClients", func(t *testing.T) {
		// Clients that follow the protocol should together
		// never run more jobs than there are slots, while
		// eventually using all of them.
		pool := newPool(t, 8)
		actions := []*action{newAction(t, pool), newAction(t, pool), newAction(t, pool)}
		var lock sync.Mutex
		running, peak := len(actions), len(actions)
		var wg sync.WaitGroup
		for _, a := range actions {
			for range 8 {
				wg.Go(func() {
					for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
						var token [1]byte
						if _, err := unix.Read(a.fd, token[:]); err != nil {
							if err != unix.EAGAIN {
								t.Error(err)
								return
							}
							time.Sleep(100 * time.Microsecond)
							continue
						}
						lock.Lock()
						running++
						peak = max(peak, running)
						lock.Unlock()
						time.Sleep(time.Millisecond)
						lock.Lock()
						running--
						lock.Unlock()
						if _, err := unix.Write(a.fd, token[:]); err != nil {
							t.Error(err)
							return
						}
					}
				})
			}
		}
		wg.Wait()
		require.Equal(t, 8, peak)
	})

	t.Run("SizeClassFloor", func(t *testing.T) {
		// An action on a runner of size class 16 should get the
		// tokens of its size class once actions of size class 1
		// return the ones they hold, and none of them should be
		// given to the latter while it uses them.
		pool := newPool(t, 18)
		small1, small2 := newActionWithSizeClass(t, pool, 1), newActionWithSizeClass(t, pool, 1)
		taken1, taken2 := small1.takeAll(), small2.takeAll()
		require.Equal(t, 16, taken1+taken2)
		large := newActionWithSizeClass(t, pool, 16)
		small1.put(taken1)
		small2.put(taken2)
		large.take(15)
		require.Equal(t, 0, small1.takeAll()+small2.takeAll()+large.takeAll())
		requireMetrics(t, pool, map[string]float64{
			"tokens_given":  15,
			"tokens_in_use": 15,
		})
	})

	t.Run("SizeClassBorrowing", func(t *testing.T) {
		// Actions may use more tokens than their size class
		// permits, if the others don't use them.
		pool := newPool(t, 18)
		large := newActionWithSizeClass(t, pool, 16)
		large.take(15)
		small := newActionWithSizeClass(t, pool, 1)
		small.take(1)
		require.Equal(t, 0, small.takeAll()+large.takeAll())

		// Once the large action no longer uses its tokens, the
		// small one should be able to use them.
		large.put(15)
		small.take(14)
		require.Equal(t, 0, small.takeAll())
		// The large action keeps one token in its FIFO, so that
		// it can be told when it needs more of them.
		requireMetrics(t, pool, map[string]float64{
			"tokens_given":  16,
			"tokens_in_use": 15,
		})
	})

	t.Run("TooManyRunnerJobs", func(t *testing.T) {
		// The jobs of the size classes of all runners should
		// fit in the slots, with size class zero counting as
		// one, unless there are no slots.
		runners := []jobserver.Runner{
			{Concurrency: 2, SizeClass: 4},
			{Concurrency: 8, SizeClass: 0},
		}
		_, err := jobserver.NewPool(15, 5*time.Millisecond, runners)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Runners may run 16 jobs in total, being their concurrency times their size class, which exceeds the 15 slots of the jobserver"), err)
		_, err = jobserver.NewPool(16, 5*time.Millisecond, runners)
		require.NoError(t, err)
		_, err = jobserver.NewPool(0, 5*time.Millisecond, runners)
		require.NoError(t, err)

		// Totals that don't fit in 64 bits should not wrap.
		_, err = jobserver.NewPool(16, 5*time.Millisecond, []jobserver.Runner{
			{Concurrency: math.MaxUint64, SizeClass: 2},
		})
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Runners may run 18446744073709551615 jobs in total, being their concurrency times their size class, which exceeds the 16 slots of the jobserver"), err)
	})

	t.Run("MissingFIFO", func(t *testing.T) {
		_, err := newPool(t, 8).AddFIFO(filepath.Join(t.TempDir(), "fifo"), 0)
		require.Error(t, err)
	})
}

// getMetrics returns the values of the metrics of a pool that have no
// labels, keyed by name.
func getMetrics(t *testing.T, pool *jobserver.Pool) map[string]float64 {
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(pool)
	families, err := registry.Gather()
	require.NoError(t, err)
	values := map[string]float64{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			if len(metric.GetLabel()) == 0 {
				values[strings.TrimPrefix(family.GetName(), "bonanza_jobserver_")] = metric.GetGauge().GetValue() + metric.GetCounter().GetValue()
			}
		}
	}
	// Every token that is written is either still given, taken
	// back, returned or lost.
	require.Equal(t, values["tokens_written_total"]-values["tokens_taken_total"]-values["tokens_returned_total"]-values["tokens_lost_total"], values["tokens_given"])
	return values
}

func requireMetrics(t *testing.T, pool *jobserver.Pool, expected map[string]float64) {
	t.Helper()
	values := getMetrics(t, pool)
	for name, value := range expected {
		require.Equal(t, value, values[name], name)
	}
}

func TestPoolMetrics(t *testing.T) {
	t.Run("UsedReturnedAndLost", func(t *testing.T) {
		pool := newPool(t, 8)
		releaseOther := pool.Add()
		a := newAction(t, pool)
		requireMetrics(t, pool, map[string]float64{
			"slots":                   8,
			"actions":                 2,
			"actions_with_fifo":       1,
			"actions_with_empty_fifo": 0,
			"tokens_spare":            6,
			"tokens_given":            6,
			"tokens_in_use":           0,
			"tokens_written_total":    6,
		})

		a.take(4)
		requireMetrics(t, pool, map[string]float64{
			"actions_with_empty_fifo": 0,
			"tokens_given":            6,
			"tokens_in_use":           4,
		})
		a.take(2)
		requireMetrics(t, pool, map[string]float64{
			"actions_with_empty_fifo": 1,
			"tokens_in_use":           6,
		})

		// The other action completing gives one more token.
		releaseOther()
		a.take(1)
		requireMetrics(t, pool, map[string]float64{
			"actions":              1,
			"tokens_spare":         7,
			"tokens_given":         7,
			"tokens_in_use":        7,
			"tokens_written_total": 7,
		})

		// Tokens that aren't written back when the action
		// completes should be reclaimed and counted.
		a.put(3)
		a.release()
		// Processes of the action that outlive it should not be
		// able to use the tokens that were returned.
		require.Equal(t, 0, a.tryTake(100))
		requireMetrics(t, pool, map[string]float64{
			"actions":               0,
			"actions_with_fifo":     0,
			"tokens_spare":          8,
			"tokens_given":          0,
			"tokens_in_use":         0,
			"tokens_returned_total": 3,
			"tokens_lost_total":     4,
			"tokens_excess_total":   0,
		})
	})

	t.Run("TakenFromBusyAction", func(t *testing.T) {
		pool := newPool(t, 8)
		a1 := newAction(t, pool)
		a1.take(7)
		a2 := newAction(t, pool)

		// Tokens returned by the first action should be taken
		// back, so that they can be given to the second. The
		// first action still holds one token more than its
		// share, so the second one gets one less.
		a1.put(3)
		a2.take(2)
		requireMetrics(t, pool, map[string]float64{
			"tokens_given":         6,
			"tokens_in_use":        6,
			"tokens_written_total": 9,
			"tokens_taken_total":   3,
		})
	})

	t.Run("ExcessTokens", func(t *testing.T) {
		// Tokens that an action writes without having read them
		// should be counted as excess, not as returned.
		pool := newPool(t, 8)
		a := newAction(t, pool)
		a.take(7)
		a.put(12)
		a.release()
		requireMetrics(t, pool, map[string]float64{
			"tokens_returned_total": 7,
			"tokens_lost_total":     0,
			"tokens_excess_total":   5,
		})
	})
}
