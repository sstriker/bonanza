package evaluation

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

// residentKeys holds and indexes the states of the keys of a
// RecursiveComputer. Unless noted otherwise, its methods must be called
// with the RecursiveComputer's lock held.
type residentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	// lookupLocked returns the state of a key, if it is held in
	// memory.
	lookupLocked(keyReference object.LocalReference) (*KeyState[TReference, TMetadata], bool)
	// addUnevaluatedLocked adds the state of a key that has been
	// created, and queues it for evaluation.
	addUnevaluatedLocked(ks *KeyState[TReference, TMetadata])
	// addOverriddenLocked adds the state of a key that is
	// overridden.
	addOverriddenLocked(ks *KeyState[TReference, TMetadata])

	// finishEvaluation returns the value state to install for a key
	// whose evaluation is done, given the one that evaluate()
	// returned. It is called by the goroutine that evaluated the
	// key, without the lock held.
	finishEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) valueState[TReference, TMetadata]
}

// unboundedResidentKeys keeps the states of all keys that have been
// requested.
type unboundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	rc   *RecursiveComputer[TReference, TMetadata]
	keys map[object.LocalReference]*KeyState[TReference, TMetadata]
}

func (rk *unboundedResidentKeys[TReference, TMetadata]) lookupLocked(keyReference object.LocalReference) (*KeyState[TReference, TMetadata], bool) {
	ks, ok := rk.keys[keyReference]
	return ks, ok
}

func (rk *unboundedResidentKeys[TReference, TMetadata]) addUnevaluatedLocked(ks *KeyState[TReference, TMetadata]) {
	rk.keys[ks.keyReference] = ks
	rk.rc.enqueueForEvaluation(ks)
}

func (rk *unboundedResidentKeys[TReference, TMetadata]) addOverriddenLocked(ks *KeyState[TReference, TMetadata]) {
	rk.keys[ks.keyReference] = ks
}

// finishEvaluation returns the value state as is. Graphlets are built
// once they are needed, from the direct dependencies of keys.
func (unboundedResidentKeys[TReference, TMetadata]) finishEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return vs
}

// boundedResidentKeys keeps the states of keys in builds with a bound
// on resident keys. The index refers to key states through weak
// pointers, so that the ones that the RecursiveComputer no longer
// refers to otherwise can be garbage collected. As the lists of the
// RecursiveComputer refer to every key, no key is garbage collected
// yet.
//
// Graphlets are built when keys are evaluated, so that the states of
// keys that are uploaded don't refer to their direct dependencies.
type boundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	rc *RecursiveComputer[TReference, TMetadata]

	// Key states by key reference.
	keys weakMap[object.LocalReference, KeyState[TReference, TMetadata]]
	// Keys that are overridden. They are not part of any list of
	// the RecursiveComputer, so they are referenced here to prevent
	// them from being garbage collected.
	overriddenKeys []*KeyState[TReference, TMetadata]
}

func newBoundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata]) *boundedResidentKeys[TReference, TMetadata] {
	return &boundedResidentKeys[TReference, TMetadata]{
		rc:   rc,
		keys: newWeakMap[object.LocalReference, KeyState[TReference, TMetadata]](),
	}
}

func (rk *boundedResidentKeys[TReference, TMetadata]) lookupLocked(keyReference object.LocalReference) (*KeyState[TReference, TMetadata], bool) {
	ks := rk.keys.get(keyReference)
	return ks, ks != nil
}

func (rk *boundedResidentKeys[TReference, TMetadata]) addUnevaluatedLocked(ks *KeyState[TReference, TMetadata]) {
	rk.keys.store(ks.keyReference, ks)
	rk.rc.enqueueForEvaluation(ks)
}

func (rk *boundedResidentKeys[TReference, TMetadata]) addOverriddenLocked(ks *KeyState[TReference, TMetadata]) {
	rk.keys.store(ks.keyReference, ks)
	rk.overriddenKeys = append(rk.overriddenKeys, ks)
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
