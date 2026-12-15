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

	// GetValueTolerantly is identical to GetValue(), except that the
	// failure of the key may be tolerated. This is only the case if
	// the action has keep_going set, and the failure was not caused
	// by storage or by the evaluator itself (see IsToleratedCode()).
	// The failure is then returned, and the caller may continue
	// without the value. The key being computed is then tainted,
	// meaning that neither its value nor the values of any keys
	// depending on it are written to the cache.
	//
	// In all other cases this method returns a nil error, and the
	// value is not set if the key failed or has not been evaluated.
	GetValueTolerantly(key model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata], valueUnmarshaler model_core.Unmarshaler[any]) (model_core.TopLevelMessage[any, TReference], error)
	ErrorTolerator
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
	// may not be reused by other evaluations (e.g., because it
	// records a failure of an action that needs to be retried). The
	// value is returned to keys that depend on it, but neither it
	// nor the values of any keys that depend on it are written to
	// the cache. This is identical to what happens if a failure of
	// a dependency is tolerated, regardless of whether the action
	// has keep_going set.
	TaintValue()
}

// ErrorTolerator is implemented by Environment, to let implementations
// of Computer report errors that they found in their input (e.g., a
// label referring to a target that does not exist).
type ErrorTolerator interface {
	// TolerateError reports an error that the evaluation function
	// found in the values of its dependencies. If the action has
	// keep_going set and the error does not have a status code that
	// indicates an infrastructure failure, nil is returned. The
	// evaluation function should then continue, and is expected to
	// include the error in its value. As the error follows from the
	// values of the dependencies, the key is not tainted.
	//
	// Otherwise, the error is returned, and the evaluation function
	// should fail with it.
	//
	// ErrMissingDependency may not be reported through this method,
	// as missing dependencies are never failures.
	TolerateError(err error) error
}
