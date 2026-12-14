package evaluation

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// MEASUREMENT ONLY (docs/query-tables-results.md): the number of keys
// created per key type, and the number of calls to ComputeValue() and
// the time spent in them, by key type and outcome (ok,
// missing_dependency, failed). A key that is restarted N times due to
// missing dependencies is counted N+1 times.

var (
	measurementPrometheusMetrics sync.Once

	keysCreatedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "keys_created_total",
			Help:      "MEASUREMENT ONLY: number of key states created by RecursiveComputer, by key type.",
		},
		[]string{"type"},
	)
	computationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "computations_total",
			Help:      "MEASUREMENT ONLY: number of calls to ComputeValue(), by key type and outcome.",
		},
		[]string{"type", "outcome"},
	)
	computationSecondsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "computation_seconds_total",
			Help:      "MEASUREMENT ONLY: wall time spent in ComputeValue(), by key type and outcome.",
		},
		[]string{"type", "outcome"},
	)
)

func registerMeasurementMetrics() {
	measurementPrometheusMetrics.Do(func() {
		prometheus.MustRegister(keysCreatedTotal)
		prometheus.MustRegister(computationsTotal)
		prometheus.MustRegister(computationSecondsTotal)
	})
}

// countKeyCreated records the creation of a key. MEASUREMENT ONLY.
func countKeyCreated(keyTypeName string) {
	keysCreatedTotal.WithLabelValues(keyTypeName).Inc()
}

// countComputation records a call to ComputeValue(). MEASUREMENT ONLY.
func countComputation(keyTypeName, outcome string, d time.Duration) {
	computationsTotal.WithLabelValues(keyTypeName, outcome).Inc()
	computationSecondsTotal.WithLabelValues(keyTypeName, outcome).Add(d.Seconds())
}
