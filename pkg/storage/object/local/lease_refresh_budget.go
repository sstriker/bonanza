package local

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// LeaseRefreshBudget limits the rate at which Store rewrites objects as
// part of renewing leases in the background. It ensures that there is always
// disk bandwidth available for reading objects and writing new ones,
// even if the leases of many objects need to be refreshed at once.
type LeaseRefreshBudget interface {
	// Acquire permission to rewrite an object. This function blocks
	// until enough budget is available.
	Acquire(ctx context.Context, sizeBytes int) error

	// Release budget that was acquired, but was not used because
	// the object turned out not to need refreshing, or could not be
	// refreshed.
	Release(sizeBytes int)
}

type unlimitedLeaseRefreshBudget struct{}

func (unlimitedLeaseRefreshBudget) Acquire(ctx context.Context, sizeBytes int) error {
	return nil
}

func (unlimitedLeaseRefreshBudget) Release(sizeBytes int) {}

// UnlimitedLeaseRefreshBudget is a LeaseRefreshBudget that does not
// impose any limit. It can be used for stores that don't track leases.
var UnlimitedLeaseRefreshBudget LeaseRefreshBudget = unlimitedLeaseRefreshBudget{}

var (
	leaseRefreshBudgetPrometheusMetrics sync.Once

	leaseRefreshBudgetWaitDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "local_lease_refresh_budget_wait_duration_seconds",
			Help:      "Amount of time spent waiting for budget to rewrite an object as part of renewing leases in the background, in seconds.",
			Buckets:   util.DecimalExponentialBuckets(-3, 6, 2),
		},
		[]string{"grpc_code"},
	)
	leaseRefreshBudgetWaitDurationSecondsOK = leaseRefreshBudgetWaitDurationSeconds.WithLabelValues(codes.OK.String())
	leaseRefreshBudgetWaiting               = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "local_lease_refresh_budget_waiting",
			Help:      "Number of operations that are currently waiting for budget to rewrite an object as part of renewing leases in the background.",
		},
	)
	leaseRefreshBudgetBytesPerSecond = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "local_lease_refresh_budget_bytes_per_second",
			Help:      "Configured maximum rate at which objects are rewritten as part of renewing leases in the background, in bytes per second.",
		},
	)
)

// tokenBucketLeaseRefreshBudget is an implementation of
// LeaseRefreshBudget that is based on a token bucket. Its capacity is
// equal to the number of bytes that may be written per second.
type tokenBucketLeaseRefreshBudget struct {
	clock                clock.Clock
	bytesPerSecond       float64
	objectStoreSemaphore *semaphore.Weighted

	lock sync.Mutex
	// The number of bytes that may be written immediately. If
	// negative, it is the number of bytes for which operations have
	// already obtained budget that still needs to become available.
	availableBytes  float64
	lastReplenished time.Time
}

// NewTokenBucketLeaseRefreshBudget creates a LeaseRefreshBudget that
// permits up to a fixed number of bytes to be written per second.
// Operations wait for the budget of all operations that preceded them.
// Budget that is returned through Release() or because an operation is
// canceled only benefits operations that are started afterwards.
//
// Callers of Acquire() must hold one unit of the provided semaphore. It
// is released while waiting, so that other operations can be performed
// in the meantime. It is always held once Acquire() returns.
func NewTokenBucketLeaseRefreshBudget(clock clock.Clock, bytesPerSecond int64, objectStoreSemaphore *semaphore.Weighted) LeaseRefreshBudget {
	leaseRefreshBudgetPrometheusMetrics.Do(func() {
		prometheus.MustRegister(leaseRefreshBudgetWaitDurationSeconds)
		prometheus.MustRegister(leaseRefreshBudgetWaiting)
		prometheus.MustRegister(leaseRefreshBudgetBytesPerSecond)
	})
	leaseRefreshBudgetBytesPerSecond.Set(float64(bytesPerSecond))

	return &tokenBucketLeaseRefreshBudget{
		clock:                clock,
		bytesPerSecond:       float64(bytesPerSecond),
		objectStoreSemaphore: objectStoreSemaphore,

		availableBytes:  float64(bytesPerSecond),
		lastReplenished: clock.Now(),
	}
}

func (b *tokenBucketLeaseRefreshBudget) Acquire(ctx context.Context, sizeBytes int) error {
	// Deduct the budget right away, even if it is not available
	// yet. This causes subsequent operations to wait for it to
	// become available as well.
	missingBytes := -b.addAvailableBytes(-float64(sizeBytes))
	if missingBytes <= 0 {
		leaseRefreshBudgetWaitDurationSecondsOK.Observe(0)
		return nil
	}

	timeStart := b.clock.Now()
	leaseRefreshBudgetWaiting.Inc()
	b.objectStoreSemaphore.Release(1)
	timer, timerChannel := b.clock.NewTimer(time.Duration(math.Ceil(missingBytes / b.bytesPerSecond * float64(time.Second))))
	var err error
	select {
	case <-timerChannel:
	case <-ctx.Done():
		timer.Stop()
		err = util.StatusFromContext(ctx)
		b.Release(sizeBytes)
	}
	leaseRefreshBudgetWaiting.Dec()
	leaseRefreshBudgetWaitDurationSeconds.WithLabelValues(status.Code(err).String()).Observe(b.clock.Now().Sub(timeStart).Seconds())
	if err := b.objectStoreSemaphore.Acquire(context.Background(), 1); err != nil {
		panic(err)
	}
	return err
}

func (b *tokenBucketLeaseRefreshBudget) Release(sizeBytes int) {
	b.addAvailableBytes(float64(sizeBytes))
}

// addAvailableBytes adds a given number of bytes to the budget, after
// adding what has become available since the last time this function was
// called. It returns the resulting budget.
func (b *tokenBucketLeaseRefreshBudget) addAvailableBytes(sizeBytes float64) float64 {
	b.lock.Lock()
	defer b.lock.Unlock()
	now := b.clock.Now()
	if elapsed := now.Sub(b.lastReplenished); elapsed > 0 {
		b.availableBytes = min(b.availableBytes+elapsed.Seconds()*b.bytesPerSecond, b.bytesPerSecond)
		b.lastReplenished = now
	}
	b.availableBytes = min(b.availableBytes+sizeBytes, b.bytesPerSecond)
	return b.availableBytes
}
