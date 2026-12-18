package core

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	objectWriterPrometheusMetrics sync.Once

	objectWriterObjectsCreated = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "object_writer",
			Name:      "objects_created_total",
			Help:      "Number of objects created, by type of contents.",
		},
		[]string{"type"},
	)
	objectWriterObjectsProvided = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "object_writer",
			Name:      "objects_provided_total",
			Help:      "Number of created objects whose contents storage requested from the buffered object pool, meaning storage did not have them yet, by type of contents.",
		},
		[]string{"type"},
	)
	objectWriterObjectsProvidedBytes = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "object_writer",
			Name:      "objects_provided_bytes_total",
			Help:      "Combined size of created objects whose contents storage requested from the buffered object pool, by type of contents.",
		},
		[]string{"type"},
	)
)

// ObjectWriterMetrics holds the Prometheus counters of the objects
// created by a writer. Objects refer to the counters of their writer,
// so that capturers can report which objects they wrote to storage.
type ObjectWriterMetrics struct {
	created       prometheus.Counter
	provided      prometheus.Counter
	providedBytes prometheus.Counter
}

// NewObjectWriterMetrics creates the counters of objects whose contents
// are of a given type. As this requires looking up the counters, it
// should be called once per writer, instead of once per object.
func NewObjectWriterMetrics(typeName string) *ObjectWriterMetrics {
	objectWriterPrometheusMetrics.Do(func() {
		prometheus.MustRegister(objectWriterObjectsCreated)
		prometheus.MustRegister(objectWriterObjectsProvided)
		prometheus.MustRegister(objectWriterObjectsProvidedBytes)
	})
	return &ObjectWriterMetrics{
		created:       objectWriterObjectsCreated.WithLabelValues(typeName),
		provided:      objectWriterObjectsProvided.WithLabelValues(typeName),
		providedBytes: objectWriterObjectsProvidedBytes.WithLabelValues(typeName),
	}
}

// ReportCreated reports that the writer created an object.
func (m *ObjectWriterMetrics) ReportCreated() {
	m.created.Inc()
}

// ReportProvided reports that the contents of an object created by the
// writer were provided to storage. Objects that were not created by a
// writer have no counters, in which case this is a no-op.
func (m *ObjectWriterMetrics) ReportProvided(sizeBytes int) {
	if m != nil {
		m.provided.Inc()
		m.providedBytes.Add(float64(sizeBytes))
	}
}
