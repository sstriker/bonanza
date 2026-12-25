package evaluation

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

// residentKeys holds the states of the keys of a RecursiveComputer, and
// decides which of them are kept in memory. Unless noted otherwise, its
// methods must be called with the RecursiveComputer's lock held.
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
	// reuseLocked is called when a key that has been evaluated is
	// requested again.
	reuseLocked(ks *KeyState[TReference, TMetadata])

	// finishEvaluation returns the value state to install for a key
	// whose evaluation is done, given the one that evaluate()
	// returned. It is called by the goroutine that evaluated the
	// key, without the lock held.
	finishEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) valueState[TReference, TMetadata]
	// completeLocked adds a key whose upload is done, or that does
	// not need to be uploaded, to the list of completed keys.
	completeLocked(ks *KeyState[TReference, TMetadata])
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

func (unboundedResidentKeys[TReference, TMetadata]) reuseLocked(ks *KeyState[TReference, TMetadata]) {
}

// finishEvaluation returns the value state as is. Graphlets are built
// once they are needed, from the direct dependencies of keys.
func (unboundedResidentKeys[TReference, TMetadata]) finishEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return vs
}

func (rk *unboundedResidentKeys[TReference, TMetadata]) completeLocked(ks *KeyState[TReference, TMetadata]) {
	rk.rc.completedKeys.pushLast(ks)
}

// boundedResidentKeys keeps the states of at most a given number of
// keys that are unevaluated, awaiting upload, uploading or completed.
// Once more are resident, the completed keys that were used least
// recently are forgotten: they are removed from the list of completed
// keys, so that the RecursiveComputer no longer refers to them. Keys
// that are forgotten are garbage collected once no other key refers to
// them, as the index refers to key states through weak pointers.
//
// Graphlets are built when keys are evaluated, so that the states of
// keys that are uploaded don't refer to their direct dependencies.
type boundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	rc                  *RecursiveComputer[TReference, TMetadata]
	maximumResidentKeys uint64

	// Key states by key reference.
	keys weakMap[object.LocalReference, KeyState[TReference, TMetadata]]
	// Keys that are overridden. They are not part of any list of
	// the RecursiveComputer, so they are referenced here to prevent
	// them from being garbage collected.
	overriddenKeys []*KeyState[TReference, TMetadata]
}

func newBoundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], maximumResidentKeys uint64) *boundedResidentKeys[TReference, TMetadata] {
	return &boundedResidentKeys[TReference, TMetadata]{
		rc:                  rc,
		maximumResidentKeys: maximumResidentKeys,
		keys:                newWeakMap[object.LocalReference, KeyState[TReference, TMetadata]](),
	}
}

func (rk *boundedResidentKeys[TReference, TMetadata]) lookupLocked(keyReference object.LocalReference) (*KeyState[TReference, TMetadata], bool) {
	ks := rk.keys.get(keyReference)
	return ks, ks != nil
}

// addUnevaluatedLocked adds a key state to the index and queues it. A
// key that is created once more after being forgotten yields the same
// results, as impure keys take the claims to which they are bound, and
// other keys find the results that were uploaded.
func (rk *boundedResidentKeys[TReference, TMetadata]) addUnevaluatedLocked(ks *KeyState[TReference, TMetadata]) {
	rk.keys.store(ks.keyReference, ks)
	rk.rc.enqueueForEvaluation(ks)
	rk.forgetCompletedKeysLocked()
}

func (rk *boundedResidentKeys[TReference, TMetadata]) addOverriddenLocked(ks *KeyState[TReference, TMetadata]) {
	rk.keys.store(ks.keyReference, ks)
	rk.overriddenKeys = append(rk.overriddenKeys, ks)
}

// reuseLocked moves a key that is completed to the front of the list
// of completed keys, so that keys that are used again are kept in
// memory the longest. A key that was forgotten while others still
// referred to it is put back on the list.
func (rk *boundedResidentKeys[TReference, TMetadata]) reuseLocked(ks *KeyState[TReference, TMetadata]) {
	rc := rk.rc
	switch ks.list {
	case keyListCompleted:
		rc.completedKeys.remove(ks)
		rc.completedKeys.pushFirst(ks)
	case keyListNone:
		if !ks.valueState.isOverridden() {
			rc.completedKeys.pushFirst(ks)
			rk.forgetCompletedKeysLocked()
		}
	}
}

func (rk *boundedResidentKeys[TReference, TMetadata]) completeLocked(ks *KeyState[TReference, TMetadata]) {
	rk.rc.completedKeys.pushFirst(ks)
	rk.forgetCompletedKeysLocked()
}

// forgetCompletedKeysLocked removes the least recently used keys from
// the list of completed keys, for as long as the number of keys that
// are unevaluated, awaiting upload, uploading or completed exceeds the
// bound.
func (rk *boundedResidentKeys[TReference, TMetadata]) forgetCompletedKeysLocked() {
	rc := rk.rc
	for rc.evaluatableKeysCount+rc.blockedKeys.count+rc.evaluatingKeys.count+rc.evaluatedKeys.count+rc.uploadingKeys.count+rc.completedKeys.count > rk.maximumResidentKeys && !rc.completedKeys.empty() {
		rc.completedKeys.remove(rc.completedKeys.head.previousKey)
	}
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
