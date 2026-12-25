package evaluation

import (
	"context"
	"errors"
	"weak"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"
)

// GetImpureKeysForTesting returns the references of the impure keys of
// the graphlet of a key that has been evaluated. These are the keys
// whose claims are listed when the graphlet is written.
func (rc *RecursiveComputer[TReference, TMetadata]) GetImpureKeysForTesting(ks *KeyState[TReference, TMetadata]) []object.LocalReference {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	impureKeys := ks.valueState.getImpureKeys().getClaims()
	keyReferences := make([]object.LocalReference, 0, len(impureKeys))
	for _, claim := range impureKeys {
		keyReferences = append(keyReferences, claim.keyReference)
	}
	return keyReferences
}

// EvaluateRestartingIfSupersededForTesting performs a build in the same
// way as the executor does, restarting it if it is superseded. It
// returns the number of attempts.
func EvaluateRestartingIfSupersededForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	newRecursiveComputer func(verifyListedClaims bool) (*RecursiveComputer[TReference, TMetadata], RecursiveComputerEvaluationQueues[TReference, TMetadata], []*KeyState[TReference, TMetadata]),
) (int, error) {
	attempts := 0
	_, errAttempt, err := evaluateRestartingIfSuperseded(
		ctx,
		func(verifyListedClaims bool) (evaluationAttempt[TReference, TMetadata], error) {
			attempts++
			recursiveComputer, queues, requestedKeyStates := newRecursiveComputer(verifyListedClaims)
			return evaluationAttempt[TReference, TMetadata]{
				recursiveComputer:  recursiveComputer,
				queues:             queues,
				requestedKeyStates: requestedKeyStates,
			}, nil
		},
		func(ctx context.Context, attempt evaluationAttempt[TReference, TMetadata]) error {
			return evaluateAndUpload(ctx, attempt, 1, func(ctx context.Context) error {
				<-ctx.Done()
				return nil
			})
		},
		func(ctx context.Context) error { return nil },
	)
	if err != nil {
		return attempts, err
	}
	return attempts, errAttempt
}

// IsAwaitingUploadForTesting returns whether a key has been evaluated,
// and is waiting for its results to be uploaded.
func (rc *RecursiveComputer[TReference, TMetadata]) IsAwaitingUploadForTesting(ks *KeyState[TReference, TMetadata]) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return ks.list == keyListEvaluated
}

// GetAwaitingUploadKeysCountForTesting returns the number of keys that
// have been evaluated, and are waiting for their results to be uploaded
// or are being uploaded.
func (rc *RecursiveComputer[TReference, TMetadata]) GetAwaitingUploadKeysCountForTesting() uint64 {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return rc.evaluatedKeys.count + rc.uploadingKeys.count
}

// HoldsDirectDependenciesForTesting returns whether the state of a key
// refers to the key's direct dependencies.
func (rc *RecursiveComputer[TReference, TMetadata]) HoldsDirectDependenciesForTesting(ks *KeyState[TReference, TMetadata]) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	switch vs := ks.valueState.(type) {
	case *variableDependenciesComputedValueState[TReference, TMetadata]:
		return len(vs.directVariableDependencies) > 0
	case *variableDependenciesMarshaledValueState[TReference, TMetadata]:
		return len(vs.directVariableDependencies) > 0
	case *evaluationFailedValueState[TReference, TMetadata]:
		return len(vs.directVariableDependencies) > 0
	}
	return false
}

// GetDependenciesOfComputingKeyForTesting returns the dependencies that
// the previous attempt to compute the value of a key obtained.
func (rc *RecursiveComputer[TReference, TMetadata]) GetDependenciesOfComputingKeyForTesting(ks *KeyState[TReference, TMetadata]) []*KeyState[TReference, TMetadata] {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return ks.valueState.(*computingValueState[TReference, TMetadata]).dependencies
}

// GetWeakKeyStatesForTesting returns weak pointers to all key states
// that are indexed, in a build with a bound on resident keys.
func (rc *RecursiveComputer[TReference, TMetadata]) GetWeakKeyStatesForTesting() []weak.Pointer[KeyState[TReference, TMetadata]] {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	rk := rc.residentKeys.(*boundedResidentKeys[TReference, TMetadata])
	keyStates := make([]weak.Pointer[KeyState[TReference, TMetadata]], 0, len(rk.keys.entries))
	for _, ks := range rk.keys.entries {
		keyStates = append(keyStates, ks)
	}
	return keyStates
}

// getResidentKeyStatesLocked returns the key states that are held in
// memory. In builds with a bound on resident keys, key states that are
// no longer referenced are returned until they are garbage collected.
func (rc *RecursiveComputer[TReference, TMetadata]) getResidentKeyStatesLocked() []*KeyState[TReference, TMetadata] {
	var keyStates []*KeyState[TReference, TMetadata]
	switch rk := rc.residentKeys.(type) {
	case *unboundedResidentKeys[TReference, TMetadata]:
		for _, ks := range rk.keys {
			keyStates = append(keyStates, ks)
		}
	case *boundedResidentKeys[TReference, TMetadata]:
		for _, ks := range rk.keys.entries {
			if ks := ks.Value(); ks != nil {
				keyStates = append(keyStates, ks)
			}
		}
	default:
		panic("unknown type of resident keys")
	}
	return keyStates
}

// GetResidentKeyStatesCountForTesting returns the number of key states
// that are held in memory. In builds with a bound on resident keys, key
// states that are no longer referenced are counted until they are
// garbage collected.
func (rc *RecursiveComputer[TReference, TMetadata]) GetResidentKeyStatesCountForTesting() int {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return len(rc.getResidentKeyStatesLocked())
}

// CheckKeyStatesForTesting checks invariants of the key states that
// are in memory: a key names a list if and only if it is linked by
// one, keys that are not linked by any list have been uploaded unless
// they are unevaluated or overridden, and every unevaluated key is
// queued, blocked or being evaluated.
func (rc *RecursiveComputer[TReference, TMetadata]) CheckKeyStatesForTesting() error {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	unevaluatedKeysCount := uint64(0)
	for _, ks := range rc.getResidentKeyStatesLocked() {
		if (ks.list == keyListNone) != (ks.previousKey == nil && ks.nextKey == nil) {
			return errors.New("key names a list without being linked by one, or is linked by a list without naming one")
		}
		if !ks.valueState.isEvaluated() {
			unevaluatedKeysCount++
		} else if ks.list == keyListNone && !ks.valueState.isOverridden() && ks.valueState.writesOnUpload(rc, ks, ks.mustUploadGraphlet) {
			return errors.New("key is not linked by any list, even though it has not been uploaded")
		}
	}
	if unevaluatedKeysCount != rc.evaluatableKeysCount+rc.blockedKeys.count+rc.evaluatingKeys.count {
		return errors.New("number of unevaluated keys does not match the number of keys that are queued, blocked or being evaluated")
	}
	return nil
}

// HasKeyStateForTesting returns whether the state of a key is held in
// memory.
func (rc *RecursiveComputer[TReference, TMetadata]) HasKeyStateForTesting(keyReference object.LocalReference) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	_, ok := rc.residentKeys.lookupLocked(keyReference)
	return ok
}

// IsCompletedForTesting returns whether a key is on the list of
// completed keys.
func (rc *RecursiveComputer[TReference, TMetadata]) IsCompletedForTesting(ks *KeyState[TReference, TMetadata]) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return ks.list == keyListCompleted
}

// IsForgottenForTesting returns whether a key has been evaluated, and
// has been forgotten, meaning that it is no longer on the list of
// completed keys.
func (rc *RecursiveComputer[TReference, TMetadata]) IsForgottenForTesting(ks *KeyState[TReference, TMetadata]) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return ks.list == keyListNone && ks.valueState.isEvaluated()
}

// EvaluateNewestRequestsFirstForTesting causes a RecursiveComputer with
// a bound on resident keys to evaluate keys newest requests first right
// away, instead of once half of the bound has been created.
func (rc *RecursiveComputer[TReference, TMetadata]) EvaluateNewestRequestsFirstForTesting() {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	rc.residentKeys.(*boundedResidentKeys[TReference, TMetadata]).switchToNewestFirstLocked()
}
