package evaluation

import (
	"errors"

	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
)

// fanOutRole is the role of a RecursiveComputer in a build that is
// evaluated by multiple builders (see docs/fanout.md).
type fanOutRole int

const (
	// fanOutRoleNone means that all keys are evaluated by this
	// builder.
	fanOutRoleNone fanOutRole = iota
	// fanOutRoleTask means that this builder evaluates cut points
	// that were requested by another builder. It evaluates the keys
	// that are requested, and any key that is not a potential cut
	// point. All other potential cut points are only looked up in
	// the cache.
	fanOutRoleTask
	// fanOutRoleCoordinator means that this builder evaluates the
	// build, and may let other builders evaluate cut points.
	fanOutRoleCoordinator
)

// setFanOutRole sets the role of the RecursiveComputer. It must be called
// before requesting any keys.
func (rc *RecursiveComputer[TReference, TMetadata]) setFanOutRole(role fanOutRole) {
	rc.lock.Lock()
	defer rc.lock.Unlock()

	rc.fanOutRole = role
	for keyTypeName, properties := range rc.keyTypes {
		properties.isPotentialFanOutCutPoint = rc.base.IsPotentialFanOutCutPoint(keyTypeName)
	}
}

// requestTaskKeys requests that a set of keys is evaluated as part of a
// task. In contrast to other keys, these are evaluated by this builder
// even if they are potential cut points.
func (rc *RecursiveComputer[TReference, TMetadata]) requestTaskKeys(keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) ([]*KeyState[TReference, TMetadata], error) {
	keyStates := make([]*KeyState[TReference, TMetadata], 0, len(keys))
	for _, key := range keys {
		ks, err := rc.GetOrCreateKeyState(key)
		if err != nil {
			return nil, err
		}
		keyStates = append(keyStates, ks)
	}
	rc.lock.Lock()
	for _, ks := range keyStates {
		ks.evaluateCutPointLocally = true
	}
	rc.lock.Unlock()
	return keyStates, nil
}

// enqueueCutPointLocked is called before placing a potential cut point
// in its evaluation queue, unless this builder must evaluate it. It
// returns false if the cut point should be placed in its evaluation
// queue nonetheless.
func (rc *RecursiveComputer[TReference, TMetadata]) enqueueCutPointLocked(ks *KeyState[TReference, TMetadata]) bool {
	switch rc.fanOutRole {
	case fanOutRoleTask:
		rc.waitingKeys.pushLast(ks)
		return true
	case fanOutRoleCoordinator:
		return rc.enqueueCutPointForDelegationLocked(ks)
	default:
		panic("cut points should be evaluated by this builder")
	}
}

// errStalled is returned when an evaluation can't make any progress,
// because all keys that remain depend on cut points that need to be
// evaluated by other builders.
var errStalled = errors.New("evaluation depends on keys that need to be evaluated by other builders")

// stallLocked is called if no keys are queued or being evaluated, while
// there are potential cut points whose values were not present in the
// cache. This may happen repeatedly, as comparing outcomes can cause
// more keys to be evaluated.
func (rc *RecursiveComputer[TReference, TMetadata]) stallLocked() {
	if !rc.isStalled {
		rc.isStalled = true
		close(rc.stalled)
	}
}

// getNeededCutPoints returns for each of the provided keys that has not
// been evaluated which cut points need to be evaluated by other
// builders before evaluation of the key can continue. It should be
// called after WaitForEvaluation() returns errStalled.
//
// The set of cut points is empty if the key is part of a cycle, or is
// blocked on one. As the cut points that are missing may cause the
// cycle to no longer exist, this is not treated as a failure.
func (rc *RecursiveComputer[TReference, TMetadata]) getNeededCutPoints(keyStates []*KeyState[TReference, TMetadata]) map[*KeyState[TReference, TMetadata]]map[*KeyState[TReference, TMetadata]]struct{} {
	rc.lock.RLock()
	defer rc.lock.RUnlock()

	waiting := make(map[*KeyState[TReference, TMetadata]]struct{}, rc.waitingKeys.count)
	blockedOn := make(map[*KeyState[TReference, TMetadata]][]*KeyState[TReference, TMetadata], rc.blockedKeys.count)
	for ks := range rc.waitingKeys.all() {
		waiting[ks] = struct{}{}
		for _, ksBlocked := range ks.blocking {
			blockedOn[ksBlocked] = append(blockedOn[ksBlocked], ks)
		}
	}
	for ks := range rc.blockedKeys.all() {
		for _, ksBlocked := range ks.blocking {
			blockedOn[ksBlocked] = append(blockedOn[ksBlocked], ks)
		}
	}

	neededCutPoints := map[*KeyState[TReference, TMetadata]]map[*KeyState[TReference, TMetadata]]struct{}{}
	for _, ksRequested := range keyStates {
		if ksRequested.valueState.isEvaluated() {
			continue
		}
		needed := map[*KeyState[TReference, TMetadata]]struct{}{}
		visited := map[*KeyState[TReference, TMetadata]]struct{}{ksRequested: {}}
		for pending := []*KeyState[TReference, TMetadata]{ksRequested}; len(pending) > 0; {
			ks := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if _, ok := waiting[ks]; ok {
				needed[ks] = struct{}{}
			}
			for _, ksBlocker := range blockedOn[ks] {
				if _, ok := visited[ksBlocker]; !ok {
					visited[ksBlocker] = struct{}{}
					pending = append(pending, ksBlocker)
				}
			}
		}
		neededCutPoints[ksRequested] = needed
	}
	return neededCutPoints
}
