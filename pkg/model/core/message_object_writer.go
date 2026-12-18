package core

import (
	"context"

	"bonanza.build/pkg/encoding/protorecord"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	"bonanza.build/pkg/storage/object"
)

// MessageObjectWriter creates objects containing messages of a given
// type, encoding them deterministically. It is the counterpart of
// MessageObjectReader: a writer is created once for a given message
// type and encoder, after which it can be used to create any number of
// objects.
//
// TMetadata only determines the signatures of the writer's methods.
// Writers can thus be converted to writers for other types of metadata
// (e.g., MessageObjectWriter[TOther, TView](w)), which allows them to be
// stored in places that are not specific to a type of metadata.
//
// The writer counts the objects it creates in Prometheus metrics,
// labeled with the name of the message type (e.g.,
// "bonanza.model.command.Action"). Created objects refer to these
// counters, so that capturers can report which objects they wrote to
// storage.
type MessageObjectWriter[TMetadata ReferenceMetadata, TView any] struct {
	referenceFormat object.ReferenceFormat
	encoder         model_encoding.DeterministicBinaryEncoder
	metrics         *ObjectWriterMetrics
}

// NewMessageObjectWriter creates a MessageObjectWriter for messages of
// type TView, which uses the provided encoder.
func NewMessageObjectWriter[
	TMetadata ReferenceMetadata,
	TView messagetype.TemplateArgument[TView],
](
	referenceFormat object.ReferenceFormat,
	encoder model_encoding.DeterministicBinaryEncoder,
) MessageObjectWriter[TMetadata, TView] {
	var view TView
	return MessageObjectWriter[TMetadata, TView]{
		referenceFormat: referenceFormat,
		encoder:         encoder,
		metrics:         NewObjectWriterMetrics(messagetype.Name(view.Type())),
	}
}

// GetReferenceSizeBytes returns the size of references to the objects
// created by the writer.
func (w MessageObjectWriter[TMetadata, TView]) GetReferenceSizeBytes() int {
	return w.referenceFormat.GetReferenceSizeBytes()
}

// GetDecodingParametersSizeBytes returns the size of the decoding
// parameters of the objects created by the writer.
func (w MessageObjectWriter[TMetadata, TView]) GetDecodingParametersSizeBytes() int {
	return w.encoder.GetDecodingParametersSizeBytes()
}

// EncodeObject marshals and encodes a message, returning the resulting
// object without capturing it. This can be used if the object needs to
// be inspected before it is captured.
func (w MessageObjectWriter[TMetadata, TView]) EncodeObject(m PatchedMessage[protorecord.Built[TView], TMetadata]) (Decodable[CreatedObject[TMetadata]], error) {
	createdObject, err := marshalAndEncodeDeterministic(m, w.referenceFormat, w.encoder)
	if err != nil {
		return Decodable[CreatedObject[TMetadata]]{}, err
	}
	createdObject.Value.WriterMetrics = w.metrics
	w.metrics.ReportCreated()
	return createdObject, nil
}

// WriteObject marshals and encodes a message, and captures the
// resulting object. The metadata entry that is returned can be passed
// to ReferencePatcher.AddDecodableReference() to let another message
// refer to the object.
func (w MessageObjectWriter[TMetadata, TView]) WriteObject(
	ctx context.Context,
	capturer CreatedObjectCapturer[TMetadata],
	m PatchedMessage[protorecord.Built[TView], TMetadata],
) (Decodable[MetadataEntry[TMetadata]], error) {
	createdObject, err := w.EncodeObject(m)
	if err != nil {
		return Decodable[MetadataEntry[TMetadata]]{}, err
	}
	metadataEntry, err := createdObject.Value.Capture(ctx, capturer)
	if err != nil {
		return Decodable[MetadataEntry[TMetadata]]{}, err
	}
	return CopyDecodable(createdObject, metadataEntry), nil
}

// KeyedMessageObjectWriter creates objects containing messages of a
// given type, encoding them using decoding parameters that are
// provided by the caller. This is needed when the decoding parameters
// of an object must be derivable from something other than its
// contents, as is the case for objects referenced by tags.
//
// Like MessageObjectWriter, it counts the objects it creates.
type KeyedMessageObjectWriter[TMetadata ReferenceMetadata, TView any] struct {
	referenceFormat object.ReferenceFormat
	encoder         model_encoding.KeyedBinaryEncoder
	metrics         *ObjectWriterMetrics
}

// NewKeyedMessageObjectWriter creates a KeyedMessageObjectWriter for
// messages of type TView, which uses the provided encoder.
func NewKeyedMessageObjectWriter[
	TMetadata ReferenceMetadata,
	TView messagetype.TemplateArgument[TView],
](
	referenceFormat object.ReferenceFormat,
	encoder model_encoding.KeyedBinaryEncoder,
) KeyedMessageObjectWriter[TMetadata, TView] {
	var view TView
	return KeyedMessageObjectWriter[TMetadata, TView]{
		referenceFormat: referenceFormat,
		encoder:         encoder,
		metrics:         NewObjectWriterMetrics(messagetype.Name(view.Type())),
	}
}

// EncodeObject marshals and encodes a message using the provided
// decoding parameters, returning the resulting object without capturing
// it.
func (w KeyedMessageObjectWriter[TMetadata, TView]) EncodeObject(m PatchedMessage[protorecord.Built[TView], TMetadata], decodingParameters []byte) (CreatedObject[TMetadata], error) {
	createdObject, err := marshalAndEncodeKeyed(m, w.referenceFormat, w.encoder, decodingParameters)
	if err != nil {
		return CreatedObject[TMetadata]{}, err
	}
	createdObject.WriterMetrics = w.metrics
	w.metrics.ReportCreated()
	return createdObject, nil
}

// WriteObject marshals and encodes a message using the provided
// decoding parameters, and captures the resulting object.
func (w KeyedMessageObjectWriter[TMetadata, TView]) WriteObject(
	ctx context.Context,
	capturer CreatedObjectCapturer[TMetadata],
	m PatchedMessage[protorecord.Built[TView], TMetadata],
	decodingParameters []byte,
) (MetadataEntry[TMetadata], error) {
	createdObject, err := w.EncodeObject(m, decodingParameters)
	if err != nil {
		return MetadataEntry[TMetadata]{}, err
	}
	return createdObject.Capture(ctx, capturer)
}
