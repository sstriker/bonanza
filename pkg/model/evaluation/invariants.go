package evaluation

import (
	"fmt"
	"sync"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"
)

// checkInvariants enables checks of the invariants of publication
// order and settlement. It is only enabled by tests, as the checks are
// expensive.
var checkInvariants bool

var (
	// Keys whose values were consumed by a generation of a key.
	consumedForChecksLock sync.Mutex
	consumedForChecks     = map[any][]any{}

	settledKeysForChecksLock sync.Mutex
	settledKeysForChecks     = map[any]int{}
)

type settledKeyForChecks struct {
	keyState   any
	generation uint32
}

// checkWriteInvariants checks that all generations of keys whose values
// were consumed by a key are settled before its tags are written.
func checkWriteInvariants[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](us *keyUnsettledState[TReference, TMetadata]) {
	consumedForChecksLock.Lock()
	consumed := consumedForChecks[us]
	consumedForChecksLock.Unlock()
	for _, dusAny := range consumed {
		dus := dusAny.(*keyUnsettledState[TReference, TMetadata])
		dus.lock.Lock()
		settled := dus.settled
		dus.lock.Unlock()
		if !settled {
			panic(fmt.Sprintf("tags of key %s are written before key %s, whose value it consumed, is settled", us.keyState.keyReference, dus.keyState.keyReference))
		}
	}
}

// checkSettleInvariants checks that a key is only settled after all
// keys whose values it consumed are settled, and that every generation
// of a key is settled at most once.
func checkSettleInvariants[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](us *keyUnsettledState[TReference, TMetadata]) {
	checkWriteInvariants(us)
	if !us.valueIsStored && us.pendingResultTagsCount.Load() != 0 {
		panic(fmt.Sprintf("key %s is settled while result tags are not confirmed", us.keyState.keyReference))
	}
	settledKeysForChecksLock.Lock()
	defer settledKeysForChecksLock.Unlock()
	k := settledKeyForChecks{keyState: us.keyState, generation: us.generation}
	settledKeysForChecks[k]++
	if settledKeysForChecks[k] > 1 {
		panic(fmt.Sprintf("key %s is settled multiple times in generation %d", us.keyState.keyReference, us.generation))
	}
}

// recordConsumedForChecks records that a generation of a key consumed
// the value of another key that was not settled at the time.
func recordConsumedForChecks[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](us, dus *keyUnsettledState[TReference, TMetadata]) {
	consumedForChecksLock.Lock()
	consumedForChecks[us] = append(consumedForChecks[us], dus)
	consumedForChecksLock.Unlock()
}
