package evaluation

import (
	"bytes"
	"sync"

	model_tag "bonanza.build/pkg/model/tag"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	impureResultsPrometheusMetrics sync.Once

	impureResultsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "impure_results_total",
			Help:      "Number of values of keys of functions that are not pure that were written to the cache, partitioned by whether storage kept a value having the same reference, a different value that another build wrote first, or a cache entry of a different kind, or rejected the value.",
		},
		[]string{"outcome"},
	)
	impureResultsSameReference      = impureResultsTotal.WithLabelValues("same_reference")
	impureResultsDifferentReference = impureResultsTotal.WithLabelValues("different_reference")
	impureResultsDifferentKind      = impureResultsTotal.WithLabelValues("different_kind")
	impureResultsRejected           = impureResultsTotal.WithLabelValues("rejected")
)

func registerImpureResultsMetrics() {
	impureResultsPrometheusMetrics.Do(func() {
		prometheus.MustRegister(impureResultsTotal)
	})
}

// recordImpureResult records the reference of the LookupResult
// containing the value of a key of a function that is not pure, right
// after obtaining it from the cache or before writing it. If one was
// recorded for the same tag previously, it is retained.
func (rc *RecursiveComputer[TReference, TMetadata]) recordImpureResult(tagKeyHash model_tag.DecodableKeyHash, reference TReference) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if _, ok := rc.impureResults[tagKeyHash.Value]; !ok {
		rc.impureResults[tagKeyHash.Value] = reference
	}
}

// receiveImpureResult is called when storage has processed a write of
// the value of a key of a function that is not pure. If storage kept a
// value that another build wrote first, subsequent builds obtain that
// one, while this evaluation continues to use its own.
//
// Storage may also keep a list of missing dependencies that was written
// by an evaluation having a different set of dependencies, as described
// at uploadLookupResultChain(). Such entries don't provide another
// value for the key.
func (rc *RecursiveComputer[TReference, TMetadata]) receiveImpureResult(tagKeyHash model_tag.DecodableKeyHash, kept TReference, keptIsResult bool, err error) {
	if err != nil {
		impureResultsRejected.Inc()
		return
	}
	if !keptIsResult {
		impureResultsDifferentKind.Inc()
		return
	}
	rc.lock.RLock()
	own := rc.impureResults[tagKeyHash.Value]
	rc.lock.RUnlock()
	if bytes.Equal(own.GetRawReference(), kept.GetRawReference()) {
		impureResultsSameReference.Inc()
	} else {
		impureResultsDifferentReference.Inc()
	}
}
