package evaluation

// MEASUREMENT ONLY (docs/query-measurements.md). Do not merge.

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	measurementPrometheusMetrics sync.Once

	measurementKeysCreatedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "keys_created_total",
			Help:      "MEASUREMENT ONLY: Number of key states created by RecursiveComputer, by key type.",
		},
		[]string{"type"},
	)
	measurementComputationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "computations_total",
			Help:      "MEASUREMENT ONLY: Number of calls to ComputeValue(), by key type and outcome.",
		},
		[]string{"type", "outcome"},
	)
	measurementComputationSecondsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "computation_seconds_total",
			Help:      "MEASUREMENT ONLY: Time spent in ComputeValue(), by key type and outcome.",
		},
		[]string{"type", "outcome"},
	)
)

func registerMeasurementMetrics() {
	measurementPrometheusMetrics.Do(func() {
		prometheus.MustRegister(measurementKeysCreatedTotal)
		prometheus.MustRegister(measurementComputationsTotal)
		prometheus.MustRegister(measurementComputationSecondsTotal)
	})
}

func countKeyCreated(keyTypeName string) {
	registerMeasurementMetrics()
	measurementKeysCreatedTotal.WithLabelValues(keyTypeName).Inc()
}

func countComputation(keyTypeName, outcome string, d time.Duration) {
	registerMeasurementMetrics()
	measurementComputationsTotal.WithLabelValues(keyTypeName, outcome).Inc()
	measurementComputationSecondsTotal.WithLabelValues(keyTypeName, outcome).Add(d.Seconds())
}
