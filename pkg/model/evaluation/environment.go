package evaluation

import (
	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
)

// Environment that is provided to Computer.Compute*Value() to obtain
// access to values of other keys, and to attach Merkle tree nodes to
// computed keys and values.
type Environment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ObjectManager[TReference, TMetadata]

	// Methods that implementations of Computer can invoke to get
	// access to the value of another key, or the object derived from it.
	//
	// As values are stored without type information, callers of
	// GetValue() need to provide an unmarshaler for the value
	// belonging to the key. Objects are computed by
	// Computer.ComputeObject(), which is responsible for
	// unmarshaling the value itself.
	GetValue(key model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata], valueUnmarshaler model_core.Unmarshaler[any]) model_core.TopLevelMessage[any, TReference]
	GetObject(key model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata]) (any, bool)
	ValueTainter

	// ReportProgress can be invoked by implementations of Computer to
	// publish the progress of evaluating the current key (e.g., the
	// number of bytes downloaded). Each call replaces the progress
	// that was reported previously. Progress is discarded when the
	// evaluation function returns.
	//
	// The message is returned to clients without type information,
	// meaning that its type must be implied by the type of the key.
	// The message may not contain any references to objects.
	ReportProgress(progress protorecord.PayloadBuilder)
}

// ValueTainter is implemented by Environment, to let implementations
// of Computer declare that the value they compute must not be written
// to the cache.
type ValueTainter interface {
	// TaintValue declares that the value of the key being computed
	// must not be reused by subsequent builds (e.g., because it
	// records a failure of an action that needs to be retried). The
	// value is returned to keys that depend on it, but neither it
	// nor the values of any keys that depend on it are written to
	// the cache.
	//
	// It only applies to the attempt to compute the value in which
	// it is called. It is thus discarded if that attempt returns
	// ErrMissingDependency.
	TaintValue()
}
