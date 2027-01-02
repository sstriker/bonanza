package evaluation

// MEASUREMENT ONLY: counters that are identical in all variants, so that
// builds can be compared. Not part of the pull request.

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	measureCreated, measurePopped, measureComputeCalls, measureComputed, measureUploads atomic.Int64
	measurePaused                                                                       atomic.Int64

	measureUnevaluated, measureAwaiting, measureCompletedListed, measureCompletedTotal     atomic.Int64
	measurePeakUnevaluated, measurePeakAwaiting, measurePeakListed                         atomic.Int64
)

func init() {
	for name, v := range map[string]*atomic.Int64{
		"created": &measureCreated, "popped": &measurePopped, "compute_calls": &measureComputeCalls,
		"computed": &measureComputed, "uploads": &measureUploads, "paused": &measurePaused,
		"unevaluated": &measureUnevaluated, "awaiting": &measureAwaiting,
		"completed_listed": &measureCompletedListed, "completed_total": &measureCompletedTotal,
		"peak_unevaluated": &measurePeakUnevaluated, "peak_awaiting": &measurePeakAwaiting,
		"peak_listed": &measurePeakListed,
	} {
		prometheus.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "measure_" + name,
			Help: "MEASUREMENT ONLY",
		}, func() float64 { return float64(v.Load()) }))
	}
}

func measureReset() {
	for _, v := range []*atomic.Int64{
		&measureCreated, &measurePopped, &measureComputeCalls, &measureComputed, &measureUploads, &measurePaused,
		&measurePeakUnevaluated, &measurePeakAwaiting, &measurePeakListed,
	} {
		v.Store(0)
	}
}

// measureObserve is called with the RecursiveComputer's lock held.
func measureObserve(unevaluated, awaiting, completedListed, completedTotal uint64) {
	measureUnevaluated.Store(int64(unevaluated))
	measureAwaiting.Store(int64(awaiting))
	measureCompletedListed.Store(int64(completedListed))
	measureCompletedTotal.Store(int64(completedTotal))
	listed := int64(unevaluated + awaiting + completedListed)
	if int64(unevaluated) > measurePeakUnevaluated.Load() {
		measurePeakUnevaluated.Store(int64(unevaluated))
	}
	if int64(awaiting) > measurePeakAwaiting.Load() {
		measurePeakAwaiting.Store(int64(awaiting))
	}
	if listed > measurePeakListed.Load() {
		measurePeakListed.Store(listed)
	}
}
