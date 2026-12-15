package evaluation

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	recursiveComputerPrometheusMetrics sync.Once

	resultTagUpdatesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "result_updates_total",
			Help:      "Number of graphlets and values of keys written to the evaluation cache, partitioned by which value storage kept.",
		},
		[]string{"outcome"},
	)
	resultTagUpdatesStored                 = resultTagUpdatesTotal.WithLabelValues("stored")
	resultTagUpdatesKeptSameReference      = resultTagUpdatesTotal.WithLabelValues("kept_same_reference")
	resultTagUpdatesKeptDifferentReference = resultTagUpdatesTotal.WithLabelValues("kept_different_reference")
	resultTagUpdatesNotReported            = resultTagUpdatesTotal.WithLabelValues("not_reported")
	resultTagUpdatesReplaced               = resultTagUpdatesTotal.WithLabelValues("replaced")

	evaluationAdoptionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "adoptions_total",
			Help:      "Number of keys for which a value stored by another build was adopted, partitioned by the cache in which the value was stored.",
		},
		[]string{"layer"},
	)
	evaluationAdoptionsEvaluationCache = evaluationAdoptionsTotal.WithLabelValues("evaluation_cache")

	evaluationFlakesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "flakes_total",
			Help:      "Number of keys for which both a success and a failure were observed, as builds computed different values, partitioned by which of the two was stored in the cache first.",
		},
		[]string{"direction", "key_type"},
	)

	evaluationNeverCachedKeysTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "never_cached_keys_total",
			Help:      "Number of evaluated keys whose types are never cached, for which no cache entries were written.",
		},
	)

	evaluationRestartedKeysTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "restarted_keys_total",
			Help:      "Number of keys that were evaluated again, because another build stored a different value for a key whose value they consumed.",
		},
	)

	evaluationRestartAbortsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "restart_aborts_total",
			Help:      "Number of evaluations that were aborted, because values stored by other builds kept changing, partitioned by the limit that was exceeded.",
		},
		[]string{"reason"},
	)
	evaluationRestartAbortsAdoptedTwice = evaluationRestartAbortsTotal.WithLabelValues("adopted_twice")
	evaluationRestartAbortsRestartLimit = evaluationRestartAbortsTotal.WithLabelValues("restart_limit")
)

func registerRecursiveComputerPrometheusMetrics() {
	recursiveComputerPrometheusMetrics.Do(func() {
		prometheus.MustRegister(resultTagUpdatesTotal)
		prometheus.MustRegister(evaluationAdoptionsTotal)
		prometheus.MustRegister(evaluationFlakesTotal)
		prometheus.MustRegister(evaluationRestartedKeysTotal)
		prometheus.MustRegister(evaluationNeverCachedKeysTotal)
		prometheus.MustRegister(evaluationRestartAbortsTotal)
	})
}
