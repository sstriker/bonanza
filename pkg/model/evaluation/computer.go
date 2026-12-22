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
// IsLookup returns whether computing the value of a key is trivial,
// given the values of its dependencies (e.g., because it merely extracts
// a part of the value of a dependency). There is no point in writing such
// values to the cache, as recomputing them is about as expensive as
// looking them up. As the result is used both to decide whether to look
// up and to store the value, it may only depend on the key. If the key is
// malformed, false is returned, so that ComputeValue() can report the
// error.
type Computer[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], e Environment[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata], error)
	ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, TReference]) (any, error)
	IsLookup(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) bool

	// CompareOutcomes compares the value of a key that was computed
	// against a different one that storage kept in its place. It is
	// called for keys of functions that are not pure, whose values
	// may also record how the outcome was obtained (e.g., which
	// worker executed a command). The environment only provides
	// access to keys on which the computation of the value depended.
	//
	// OutcomeSame may only be returned if all keys depending on the
	// key obtain identical values, regardless of which of both
	// values they are provided. The evaluation then adopts the value
	// that storage kept.
	CompareOutcomes(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], own, kept model_core.TopLevelMessage[[]byte, TReference], e Environment[TReference, TMetadata]) (OutcomeComparison, error)
}

// OutcomeComparison is the result of Computer.CompareOutcomes().
type OutcomeComparison int

const (
	// OutcomeDifferent indicates that both values describe different
	// outcomes.
	OutcomeDifferent OutcomeComparison = iota
	// OutcomeSame indicates that both values describe the same
	// outcome.
	OutcomeSame
	// OutcomeKeptFailure indicates that the value that was computed
	// describes a successful outcome, while the one that was kept
	// describes a failure that may be transient.
	OutcomeKeptFailure
)

// ComputerForTesting is used to generate mocks that are used by
// RecursiveComputer's unit tests.
type ComputerForTesting Computer[object.LocalReference, model_core.ReferenceMetadata]
