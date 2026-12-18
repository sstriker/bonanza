package core

import (
	"context"
	"sync"

	"bonanza.build/pkg/encoding/protorecord"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	"bonanza.build/pkg/storage/object"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	objectCreatorPrometheusMetrics sync.Once

	objectCreatorObjectsCreated = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "object_creator",
			Name:      "objects_created_total",
			Help:      "Number of objects created, by type of contents.",
		},
		[]string{"type"},
	)
	objectCreatorObjectsWritten = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "object_creator",
			Name:      "objects_written_total",
			Help:      "Number of created objects whose contents were written to storage, because storage did not have them yet, by type of contents.",
		},
		[]string{"type"},
	)
	objectCreatorObjectsWrittenBytes = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "object_creator",
			Name:      "objects_written_bytes_total",
			Help:      "Combined size of created objects whose contents were written to storage, because storage did not have them yet, by type of contents.",
		},
		[]string{"type"},
	)
)

// DeterministicMessageObjectCreator creates objects containing messages
// of a given type, encoding them deterministically. It is the
// counterpart of MessageObjectReader: a creator is constructed once for
// a given message type and encoder, after which it can be used to
// create any number of objects.
//
// TMetadata only determines the signatures of the creator's methods.
// Creators can thus be converted to creators for other types of
// metadata (e.g., DeterministicMessageObjectCreator[TOther, TView](c)),
// which allows them to be stored in places that are not specific to a
// type of metadata.
//
// The creator counts the objects it creates in Prometheus metrics,
// labeled with the name of the message type (e.g.,
// "bonanza.model.command.Action"). Created objects carry a
// CreatedObjectMonitor through which capturers report which objects
// they wrote to storage.
type DeterministicMessageObjectCreator[TMetadata ReferenceMetadata, TView any] struct {
	referenceFormat object.ReferenceFormat
	encoder         model_encoding.DeterministicBinaryEncoder
	monitor         *metricsCreatedObjectMonitor
}

// NewDeterministicMessageObjectCreator creates a
// DeterministicMessageObjectCreator for messages of type TView, which
// uses the provided encoder.
func NewDeterministicMessageObjectCreator[
	TMetadata ReferenceMetadata,
	TView messagetype.TemplateArgument[TView],
](
	referenceFormat object.ReferenceFormat,
	encoder model_encoding.DeterministicBinaryEncoder,
) DeterministicMessageObjectCreator[TMetadata, TView] {
	var view TView
	return DeterministicMessageObjectCreator[TMetadata, TView]{
		referenceFormat: referenceFormat,
		encoder:         encoder,
		monitor:         newMetricsCreatedObjectMonitor(messagetype.Name(view.Type())),
	}
}

// GetReferenceSizeBytes returns the size of references to the objects
// created by the creator.
func (c DeterministicMessageObjectCreator[TMetadata, TView]) GetReferenceSizeBytes() int {
	return c.referenceFormat.GetReferenceSizeBytes()
}

// GetDecodingParametersSizeBytes returns the size of the decoding
// parameters of the objects created by the creator.
func (c DeterministicMessageObjectCreator[TMetadata, TView]) GetDecodingParametersSizeBytes() int {
	return c.encoder.GetDecodingParametersSizeBytes()
}

// CreateObject marshals and encodes a message, returning the resulting
// object without capturing it. This can be used if the object needs to
// be inspected before it is captured.
func (c DeterministicMessageObjectCreator[TMetadata, TView]) CreateObject(m PatchedMessage[protorecord.Built[TView], TMetadata]) (Decodable[CreatedObject[TMetadata]], error) {
	references, metadata := m.Patcher.SortAndSetReferences()
	referencesSizeBytes := len(references) * c.referenceFormat.GetReferenceSizeBytes()
	buf, err := marshalIntoObjectBuffer(m.Message, referencesSizeBytes, c.encoder)
	if err != nil {
		m.Discard()
		return Decodable[CreatedObject[TMetadata]]{}, err
	}
	encodedData, decodingParameters, err := c.encoder.EncodeBinary(buf, referencesSizeBytes)
	if err != nil {
		m.Discard()
		return Decodable[CreatedObject[TMetadata]]{}, err
	}
	contents, err := c.referenceFormat.NewContents(references, encodedData)
	if err != nil {
		m.Discard()
		return Decodable[CreatedObject[TMetadata]]{}, err
	}
	createdObject, err := NewDecodable(
		CreatedObject[TMetadata]{
			Contents: contents,
			Metadata: metadata,
			Monitor:  c.monitor,
		},
		decodingParameters,
	)
	if err != nil {
		m.Discard()
		return Decodable[CreatedObject[TMetadata]]{}, err
	}
	c.monitor.ReportCreated()
	return createdObject, nil
}

// WriteObject marshals and encodes a message, and captures the
// resulting object. The metadata entry that is returned can be passed
// to ReferencePatcher.AddDecodableReference() to let another message
// refer to the object.
func (c DeterministicMessageObjectCreator[TMetadata, TView]) WriteObject(
	ctx context.Context,
	capturer CreatedObjectCapturer[TMetadata],
	m PatchedMessage[protorecord.Built[TView], TMetadata],
) (Decodable[MetadataEntry[TMetadata]], error) {
	createdObject, err := c.CreateObject(m)
	if err != nil {
		return Decodable[MetadataEntry[TMetadata]]{}, err
	}
	metadataEntry, err := createdObject.Value.Capture(ctx, capturer)
	if err != nil {
		return Decodable[MetadataEntry[TMetadata]]{}, err
	}
	return CopyDecodable(createdObject, metadataEntry), nil
}

// KeyedMessageObjectCreator creates objects containing messages of a
// given type, encoding them using decoding parameters that are
// provided by the caller. This is needed when the decoding parameters
// of an object must be derivable from something other than its
// contents, as is the case for objects referenced by tags.
//
// Like DeterministicMessageObjectCreator, it counts the objects it
// creates.
type KeyedMessageObjectCreator[TMetadata ReferenceMetadata, TView any] struct {
	referenceFormat object.ReferenceFormat
	encoder         model_encoding.KeyedBinaryEncoder
	monitor         *metricsCreatedObjectMonitor
}

// NewKeyedMessageObjectCreator creates a KeyedMessageObjectCreator for
// messages of type TView, which uses the provided encoder.
func NewKeyedMessageObjectCreator[
	TMetadata ReferenceMetadata,
	TView messagetype.TemplateArgument[TView],
](
	referenceFormat object.ReferenceFormat,
	encoder model_encoding.KeyedBinaryEncoder,
) KeyedMessageObjectCreator[TMetadata, TView] {
	var view TView
	return KeyedMessageObjectCreator[TMetadata, TView]{
		referenceFormat: referenceFormat,
		encoder:         encoder,
		monitor:         newMetricsCreatedObjectMonitor(messagetype.Name(view.Type())),
	}
}

// CreateObject marshals and encodes a message using the provided
// decoding parameters, returning the resulting object without capturing
// it.
func (c KeyedMessageObjectCreator[TMetadata, TView]) CreateObject(m PatchedMessage[protorecord.Built[TView], TMetadata], decodingParameters []byte) (CreatedObject[TMetadata], error) {
	references, metadata := m.Patcher.SortAndSetReferences()
	referencesSizeBytes := len(references) * c.referenceFormat.GetReferenceSizeBytes()
	buf, err := marshalIntoObjectBuffer(m.Message, referencesSizeBytes, c.encoder)
	if err != nil {
		m.Discard()
		return CreatedObject[TMetadata]{}, err
	}
	encodedData, err := c.encoder.EncodeBinary(buf, referencesSizeBytes, decodingParameters)
	if err != nil {
		m.Discard()
		return CreatedObject[TMetadata]{}, err
	}
	contents, err := c.referenceFormat.NewContents(references, encodedData)
	if err != nil {
		m.Discard()
		return CreatedObject[TMetadata]{}, err
	}
	c.monitor.ReportCreated()
	return CreatedObject[TMetadata]{
		Contents: contents,
		Metadata: metadata,
		Monitor:  c.monitor,
	}, nil
}

// WriteObject marshals and encodes a message using the provided
// decoding parameters, and captures the resulting object.
func (c KeyedMessageObjectCreator[TMetadata, TView]) WriteObject(
	ctx context.Context,
	capturer CreatedObjectCapturer[TMetadata],
	m PatchedMessage[protorecord.Built[TView], TMetadata],
	decodingParameters []byte,
) (MetadataEntry[TMetadata], error) {
	createdObject, err := c.CreateObject(m, decodingParameters)
	if err != nil {
		return MetadataEntry[TMetadata]{}, err
	}
	return createdObject.Capture(ctx, capturer)
}

// metricsCreatedObjectMonitor is an implementation of
// CreatedObjectMonitor that counts objects in Prometheus metrics,
// labeled with the type of their contents.
type metricsCreatedObjectMonitor struct {
	created      prometheus.Counter
	written      prometheus.Counter
	writtenBytes prometheus.Counter
}

// NewMetricsCreatedObjectMonitor creates a CreatedObjectMonitor that
// counts objects whose contents are of a given type in Prometheus
// metrics. As this requires looking up the counters, it should be
// called once per type, instead of once per object.
// MessageObjectCreators construct one for their type of message. Other
// code that creates objects (e.g., chunks of files) may use it to have
// its objects counted in the same way.
func NewMetricsCreatedObjectMonitor(typeName string) CreatedObjectMonitor {
	return newMetricsCreatedObjectMonitor(typeName)
}

func newMetricsCreatedObjectMonitor(typeName string) *metricsCreatedObjectMonitor {
	objectCreatorPrometheusMetrics.Do(func() {
		prometheus.MustRegister(objectCreatorObjectsCreated)
		prometheus.MustRegister(objectCreatorObjectsWritten)
		prometheus.MustRegister(objectCreatorObjectsWrittenBytes)
	})
	return &metricsCreatedObjectMonitor{
		created:      objectCreatorObjectsCreated.WithLabelValues(typeName),
		written:      objectCreatorObjectsWritten.WithLabelValues(typeName),
		writtenBytes: objectCreatorObjectsWrittenBytes.WithLabelValues(typeName),
	}
}

func (m *metricsCreatedObjectMonitor) ReportCreated() {
	m.created.Inc()
}

func (m *metricsCreatedObjectMonitor) ReportWritten(sizeBytes int) {
	m.written.Inc()
	m.writtenBytes.Add(float64(sizeBytes))
}
