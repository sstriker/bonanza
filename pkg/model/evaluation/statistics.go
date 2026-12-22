package evaluation

import (
	"runtime"
	"runtime/metrics"
	"sync"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	statisticsPrometheusMetrics sync.Once

	evaluatedKeysTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "evaluated_keys_total",
			Help:      "Number of keys that were evaluated, partitioned by the type of the key, and whether the value was computed or obtained from the cache.",
		},
		[]string{"key_type", "source"},
	)

	keysCount = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "keys",
			Help:      "Number of keys that are held in memory by the current or most recent evaluation, partitioned by their state. This is updated periodically.",
		},
		[]string{"state"},
	)
	keysCountBlocked     = keysCount.WithLabelValues("blocked")
	keysCountEvaluatable = keysCount.WithLabelValues("evaluatable")
	keysCountEvaluating  = keysCount.WithLabelValues("evaluating")
	keysCountEvaluated   = keysCount.WithLabelValues("evaluated")
	keysCountUploading   = keysCount.WithLabelValues("uploading")
	keysCountCompleted   = keysCount.WithLabelValues("completed")
	keysCountWaiting     = keysCount.WithLabelValues("waiting")
	keysCountDelegated   = keysCount.WithLabelValues("delegated")
	keysCountOverridden  = keysCount.WithLabelValues("overridden")

	liveHeapBytes = prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "live_heap_bytes",
			Help:      "Amount of heap memory that was occupied by live objects at the end of the most recent garbage collection cycle.",
		},
		func() float64 { return float64(getLiveHeapBytes()) },
	)
)

func registerStatisticsMetrics() {
	statisticsPrometheusMetrics.Do(func() {
		prometheus.MustRegister(evaluatedKeysTotal)
		prometheus.MustRegister(keysCount)
		prometheus.MustRegister(liveHeapBytes)
	})
}

// getLiveHeapBytes returns the amount of memory that is occupied by
// objects on the heap that were reachable during the most recent garbage
// collection cycle. In contrast to runtime.ReadMemStats(), this does not
// stop the world.
func getLiveHeapBytes() uint64 {
	return readRuntimeMetric("/gc/heap/live:bytes")
}

// getHeapBytes returns the size of the heap as of the last garbage
// collection cycle. If requested, garbage is collected first.
func getHeapBytes(collectGarbage bool) uint64 {
	if collectGarbage {
		runtime.GC()
	}
	return getLiveHeapBytes()
}

// getGarbageCollectionCycles returns the number of garbage collection
// cycles that have been completed.
func getGarbageCollectionCycles() uint64 {
	return readRuntimeMetric("/gc/cycles/total:gc-cycles")
}

func readRuntimeMetric(name string) uint64 {
	samples := []metrics.Sample{{Name: name}}
	metrics.Read(samples)
	if samples[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return samples[0].Value.Uint64()
}

// keyTypeProperties contains the properties that all keys of a given
// type have in common. By storing these in a single place, only a single
// lookup needs to be performed when a KeyState is created.
type keyTypeProperties[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// Whether the keys belong to a function that is not pure.
	impure bool
	// Whether the keys are potential cut points, meaning that other
	// builders may evaluate them. This is only set if the build is
	// evaluated by multiple builders.
	isPotentialFanOutCutPoint bool

	computedKeysTotal prometheus.Counter
	cachedKeysTotal   prometheus.Counter

	// The queues in which keys are placed if they need to be
	// evaluated or looked up in the cache, respectively.
	evaluationQueue  *RecursiveComputerEvaluationQueue[TReference, TMetadata]
	cacheLookupQueue *RecursiveComputerEvaluationQueue[TReference, TMetadata]
}

func newKeyTypeProperties[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](keyTypeName string, evaluationQueuePicker RecursiveComputerEvaluationQueuePicker[TReference, TMetadata]) *keyTypeProperties[TReference, TMetadata] {
	return &keyTypeProperties[TReference, TMetadata]{
		computedKeysTotal: evaluatedKeysTotal.WithLabelValues(keyTypeName, "computed"),
		cachedKeysTotal:   evaluatedKeysTotal.WithLabelValues(keyTypeName, "cached"),
		evaluationQueue:   evaluationQueuePicker.PickQueue(keyTypeName, false),
		cacheLookupQueue:  evaluationQueuePicker.PickQueue(keyTypeName, true),
	}
}

// exportKeysCount updates the metrics on the number of keys that are
// held in memory.
func (rc *RecursiveComputer[TReference, TMetadata]) exportKeysCount() {
	rc.lock.RLock()
	defer rc.lock.RUnlock()

	keysCountBlocked.Set(float64(rc.blockedKeys.count))
	keysCountEvaluatable.Set(float64(rc.evaluatableKeysCount))
	keysCountEvaluating.Set(float64(rc.evaluatingKeys.count))
	keysCountEvaluated.Set(float64(rc.evaluatedKeys.count))
	keysCountUploading.Set(float64(rc.uploadingKeys.count))
	keysCountCompleted.Set(float64(rc.completedKeys.count))
	keysCountWaiting.Set(float64(rc.waitingKeys.count))
	keysCountDelegated.Set(float64(rc.getDelegatedKeysCountLocked()))
	keysCountOverridden.Set(float64(rc.overriddenKeysCount))
}
