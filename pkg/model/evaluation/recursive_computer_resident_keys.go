package evaluation

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

// residentKeys decides how the keys of a RecursiveComputer are
// evaluated, depending on whether there is a bound on the number of
// keys whose states are kept in memory.
type residentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	// finishEvaluation returns the value state to install for a key
	// whose evaluation is done, given the one that evaluate()
	// returned. It is called by the goroutine that evaluated the
	// key, without the lock held.
	finishEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) valueState[TReference, TMetadata]
}

// unboundedResidentKeys is used in builds without a bound on resident
// keys, which keep the states of all keys that have been requested.
type unboundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct{}

// finishEvaluation returns the value state as is. Graphlets are built
// once they are needed, from the direct dependencies of keys.
func (unboundedResidentKeys[TReference, TMetadata]) finishEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return vs
}

// boundedResidentKeys is used in builds with a bound on resident keys.
// Graphlets are built when keys are evaluated, so that the states of
// keys that are uploaded don't refer to their direct dependencies.
type boundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	rc *RecursiveComputer[TReference, TMetadata]
}

// finishEvaluation builds the graphlet of a key while the goroutine
// that evaluated it still refers to its dependencies, so that the key
// no longer needs to once it has been uploaded. Building graphlets
// acquires the lock and may read storage, which is why this cannot be
// done by evaluatedKeyState().
func (rk *boundedResidentKeys[TReference, TMetadata]) finishEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) valueState[TReference, TMetadata] {
	computedValueState, ok := vs.(*variableDependenciesComputedValueState[TReference, TMetadata])
	if !ok {
		return vs
	}
	marshaledValueState, _, err := computedValueState.buildGraphlet(ctx, rk.rc, ks, computedValueState.value)
	if err != nil {
		return &evaluationFailedValueState[TReference, TMetadata]{
			err:                        util.StatusWrap(err, "Failed to build graphlet"),
			directVariableDependencies: computedValueState.directVariableDependencies,
		}
	}
	if !variableDependenciesWritesValueOnUpload(ks, marshaledValueState.valueIsCached) {
		// The direct dependencies are only needed to upload
		// the value.
		marshaledValueState.directVariableDependencies = nil
	}
	return &marshaledValueState
}
