package evaluation

import (
	"context"
	"errors"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"
)

// ErrMissingDependency is an error that can be returned by
// Computer.Compute*Value() to indicate that a value could not be
// computed due to a dependent value being missing. Retrying the
// computation after the values of dependencies will allow further
// progress.
var ErrMissingDependency = errors.New("missing dependency")

// Computer of values belonging to keys. Keys are always provided in the
// form of a typed, encoded payload. Values are opaque to the evaluation
// framework. They are yielded by the computer in the form of a
// protorecord.PayloadBuilder. They are unmarshaled using an Unmarshaler that is
// provided by the caller of Environment.GetValue(), or by
// ComputeObject(), which is provided the format of the key to
// determine the type of the value.
//
// Values may have an object associated with them, consisting of an
// arbitrary Go value that is derived from the message. These are useful
// for values that are expensive to convert to the form in which they
// are used, or for which it is desirable that only a single instance
// exists. Objects are not written to the cache, and can't depend on
// anything other than the value.
//
// GetKeyProperties returns properties of a key that only depend on the
// key itself. They are returned together, so that the type of the key
// is only inspected once.
//
// GetIdentity returns what readers observe of a value of an impure key.
// Values of an impure key are interchangeable if they have the same
// identity. The environment provides the values of the dependencies
// that computing the value used.
//
// NarrowedFrom returns the key of the path containing a key that is a
// path in a tree, if its value is computed from the value of that key.
// Paths at the root of a tree are not narrowed from anything. It may
// only depend on the key.
type Computer[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], e Environment[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata], error)
	ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, TReference]) (any, error)
	GetKeyProperties(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) KeyProperties
	NarrowedFrom(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], bool)
	GetIdentity(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], value model_core.TopLevelMessage[[]byte, TReference], e Environment[TReference, TMetadata]) (IdentityKind, model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata], error)
}

// KeyProperties are the properties of a key that Computer reports.
type KeyProperties struct {
	// IsLookup indicates whether computing the value of the key is
	// trivial, given the values of its dependencies (e.g., because it
	// merely extracts a part of the value of a dependency). There is
	// no point in writing such values to the cache, as recomputing
	// them is about as expensive as looking them up. As it is used
	// both to decide whether to look up and to store the value, it
	// may only depend on the key. If the key is malformed, it is
	// false, so that ComputeValue() can report the error.
	IsLookup bool

	// IsImpure indicates whether the value of the key can differ
	// between evaluations whose dependencies have equal values (e.g.,
	// because it is the result of executing an action). The value of
	// such a key needs to be claimed in storage before it is used, so
	// that all builds use the same one.
	IsImpure bool

	// IdentifiesImpure indicates whether the key is the one through
	// which all readers of an impure key observe its value.
	IdentifiesImpure bool

	// IsTree indicates whether the key is a path in a tree, whose
	// value determines the values of the paths below it.
	IsTree bool

	// IsFootprintLeaf indicates whether the value of the key
	// summarizes everything it read, so that builds that use
	// footprints compare its value instead of what it read.
	IsFootprintLeaf bool
}

// IdentityKind describes what Computer.GetIdentity() returned.
type IdentityKind int

const (
	// IdentityIsValue indicates that the impure key identifies
	// itself: its readers observe the value as a whole.
	IdentityIsValue IdentityKind = iota
	// IdentityIsIdentifyingValue indicates that a message is
	// returned, which is the value of the identifying key.
	IdentityIsIdentifyingValue
	// IdentityIsUnknown indicates that the value of the identifying
	// key cannot be computed from the value (e.g., because the
	// action failed). Such an identity is only equal to another
	// unknown identity of the same value.
	IdentityIsUnknown
)

// ComputerForTesting is used to generate mocks that are used by
// RecursiveComputer's unit tests.
type ComputerForTesting Computer[object.LocalReference, model_core.ReferenceMetadata]
