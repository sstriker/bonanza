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

	CyclicDependencyTolerator
}

// CyclicDependencyTolerator is provided to implementations of Computer
// for functions that need to handle dependencies on keys that take
// part in, or depend on, a cycle, instead of failing along with them.
type CyclicDependencyTolerator interface {
	// ToleratingCyclicDependencies calls a function. While it runs,
	// a key requested through the environment that failed because
	// it takes part in, or depends on, a cycle does not cause the
	// current key to fail. Instead, no value is returned for it,
	// and no dependency on it is recorded. The return value
	// indicates whether this happened for any of the keys that
	// were requested.
	ToleratingCyclicDependencies(f func()) bool
}
