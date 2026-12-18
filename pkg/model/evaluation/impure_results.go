package evaluation

import (
	"bytes"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	impureResultsPrometheusMetrics sync.Once

	impureResultsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "impure_results_total",
			Help:      "Number of graphlets and values of keys of functions that are not pure that were written to the cache, partitioned by whether storage kept a value having the same reference, a different value that another build wrote first, or an entry of another kind, which results cannot replace.",
		},
		[]string{"outcome"},
	)
	impureResultsSameReference      = impureResultsTotal.WithLabelValues("same_reference")
	impureResultsDifferentReference = impureResultsTotal.WithLabelValues("different_reference")
	impureResultsDifferentKind      = impureResultsTotal.WithLabelValues("different_kind")
)

func registerImpureResultsMetrics() {
	impureResultsPrometheusMetrics.Do(func() {
		prometheus.MustRegister(impureResultsTotal)
	})
}

// receiveImpureResult is called when storage has processed the write
// of a graphlet or value of a key of a function that is not pure,
// providing the reference of the value that storage kept. If it
// differs from the one that was written, another build wrote a
// different value first. That build and subsequent builds obtain the
// other value, while this build continues to use its own.
//
// Storage may also keep an entry of another kind that was written
// without an epoch (e.g., a list of missing dependencies of another
// evaluation of the key), which results cannot replace. Such entries
// lead lookups elsewhere, as opposed to providing another value.
func (*RecursiveComputer[TReference, TMetadata]) receiveImpureResult(written, kept TReference, keptIsResult bool) {
	if bytes.Equal(written.GetRawReference(), kept.GetRawReference()) {
		impureResultsSameReference.Inc()
	} else if keptIsResult {
		impureResultsDifferentReference.Inc()
	} else {
		impureResultsDifferentKind.Inc()
	}
}
