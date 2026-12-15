package evaluation

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	graphletHitIndexPrometheusMetrics sync.Once

	graphletHitIndexLookupsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "graphlet_hit_index_lookups_total",
			Help:      "Number of graphlet lookups for which the initial lookup result contained an index of graphlet hits, by outcome.",
		},
		[]string{"outcome"},
	)
	graphletHitIndexLookupsHit  = graphletHitIndexLookupsTotal.WithLabelValues("Hit")
	graphletHitIndexLookupsMiss = graphletHitIndexLookupsTotal.WithLabelValues("Miss")

	graphletHitIndexUpdatesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "graphlet_hit_index_updates_total",
			Help:      "Number of graphlet hits that were added to the index of graphlet hits after the cache confirmed that it kept them, by outcome.",
		},
		[]string{"outcome"},
	)
	graphletHitIndexUpdatesStored      = graphletHitIndexUpdatesTotal.WithLabelValues("Stored")
	graphletHitIndexUpdatesUnchanged   = graphletHitIndexUpdatesTotal.WithLabelValues("Unchanged")
	graphletHitIndexUpdatesRootChanged = graphletHitIndexUpdatesTotal.WithLabelValues("RootChanged")
	graphletHitIndexUpdatesFailed      = graphletHitIndexUpdatesTotal.WithLabelValues("Failed")
)

func registerGraphletHitIndexMetrics() {
	graphletHitIndexPrometheusMetrics.Do(func() {
		prometheus.MustRegister(graphletHitIndexLookupsTotal)
		prometheus.MustRegister(graphletHitIndexUpdatesTotal)
	})
}
