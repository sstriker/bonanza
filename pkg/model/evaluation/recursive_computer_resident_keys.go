package evaluation

import (
	"container/heap"
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

// residentKeys holds the states of the keys of a RecursiveComputer. It
// decides which of them are kept in memory, and in which order the keys
// in a queue are evaluated. Unless noted otherwise, its methods must be
// called with the RecursiveComputer's lock held.
type residentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	// lookupLocked returns the state of a key, if it is held in
	// memory.
	lookupLocked(keyReference object.LocalReference) (*KeyState[TReference, TMetadata], bool)
	// addUnevaluatedLocked adds the state of a key that has been
	// created, and queues it for evaluation. If the key is
	// requested by another key, that key is provided.
	addUnevaluatedLocked(ks, requester *KeyState[TReference, TMetadata])
	// addOverriddenLocked adds the state of a key that is
	// overridden.
	addOverriddenLocked(ks *KeyState[TReference, TMetadata])
	// reuseLocked is called when a key that has been evaluated is
	// requested again.
	reuseLocked(ks *KeyState[TReference, TMetadata])

	// pushQueuedLocked adds a key to a queue.
	pushQueuedLocked(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata], ks *KeyState[TReference, TMetadata])
	// popQueuedLocked removes the key that should be evaluated next
	// from a queue that is not empty.
	popQueuedLocked(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) *KeyState[TReference, TMetadata]
	// blockLocked is called when a key becomes blocked on missing
	// dependencies.
	blockLocked(ks *KeyState[TReference, TMetadata], missingDependencies []*KeyState[TReference, TMetadata])

	// finishEvaluation returns the value state to install for a key
	// whose evaluation is done, given the one that evaluate()
	// returned. It is called by the goroutine that evaluated the
	// key, without the lock held.
	finishEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) valueState[TReference, TMetadata]
	// evaluatedLocked is called when a key has been evaluated.
	evaluatedLocked(ks *KeyState[TReference, TMetadata])
	// completeLocked adds a key whose upload is done, or that does
	// not need to be uploaded, to the list of completed keys.
	completeLocked(ks *KeyState[TReference, TMetadata])
}

// unboundedResidentKeys keeps the states of all keys that have been
// requested, and evaluates the keys in a queue in the order in which
// they were queued.
type unboundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	rc   *RecursiveComputer[TReference, TMetadata]
	keys map[object.LocalReference]*KeyState[TReference, TMetadata]
}

func (rk *unboundedResidentKeys[TReference, TMetadata]) lookupLocked(keyReference object.LocalReference) (*KeyState[TReference, TMetadata], bool) {
	ks, ok := rk.keys[keyReference]
	return ks, ok
}

func (rk *unboundedResidentKeys[TReference, TMetadata]) addUnevaluatedLocked(ks, requester *KeyState[TReference, TMetadata]) {
	rk.keys[ks.keyReference] = ks
	rk.rc.enqueueForEvaluation(ks)
}

func (rk *unboundedResidentKeys[TReference, TMetadata]) addOverriddenLocked(ks *KeyState[TReference, TMetadata]) {
	rk.keys[ks.keyReference] = ks
}

func (unboundedResidentKeys[TReference, TMetadata]) reuseLocked(ks *KeyState[TReference, TMetadata]) {
}

func (unboundedResidentKeys[TReference, TMetadata]) pushQueuedLocked(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) {
	rceq.queuedKeys.pushLast(ks)
}

func (unboundedResidentKeys[TReference, TMetadata]) popQueuedLocked(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) *KeyState[TReference, TMetadata] {
	return rceq.queuedKeys.popFirst()
}

func (unboundedResidentKeys[TReference, TMetadata]) blockLocked(ks *KeyState[TReference, TMetadata], missingDependencies []*KeyState[TReference, TMetadata]) {
}

// finishEvaluation returns the value state as is. Graphlets are built
// once they are needed, from the direct dependencies of keys.
func (unboundedResidentKeys[TReference, TMetadata]) finishEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return vs
}

func (unboundedResidentKeys[TReference, TMetadata]) evaluatedLocked(ks *KeyState[TReference, TMetadata]) {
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
//
// Once half of the bound has been created, keys are evaluated newest
// requests first. This keeps the number of unevaluated keys low, as the
// dependencies of keys that have been evaluated partially are evaluated
// before keys that have not been started.
type boundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	rc                  *RecursiveComputer[TReference, TMetadata]
	maximumResidentKeys uint64

	// Key states by key reference.
	keys weakMap[object.LocalReference, KeyState[TReference, TMetadata]]
	// Keys that are overridden. They are not part of any list of
	// the RecursiveComputer, so they are referenced here to prevent
	// them from being garbage collected.
	overriddenKeys []*KeyState[TReference, TMetadata]
	// Impure keys whose values are tainted. As these are neither
	// claimed nor uploaded, evaluating them once more could yield
	// another value. They are referenced here, so that all keys in
	// the build use the same one.
	taintedImpureKeys []*KeyState[TReference, TMetadata]

	// The number of key states created for evaluation, including
	// ones that are created once more after being forgotten.
	createdKeysCount uint64
	// The queues to which keys have been added, until keys are
	// evaluated newest requests first.
	queues map[*RecursiveComputerEvaluationQueue[TReference, TMetadata]]struct{}
	// Whether keys are evaluated newest requests first. From then
	// on, order describes the unevaluated keys, and queues keep
	// them in heaps instead of lists.
	newestFirst bool
	order       map[*KeyState[TReference, TMetadata]]*keyOrder[TReference, TMetadata]
	// The priority of the key that last became blocked, which is
	// the highest priority given so far.
	highestPriority uint64
	// The number of times keys have been queued since keys are
	// evaluated newest requests first.
	queueSequence uint64
}

func newBoundedResidentKeys[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], maximumResidentKeys uint64) *boundedResidentKeys[TReference, TMetadata] {
	return &boundedResidentKeys[TReference, TMetadata]{
		rc:                  rc,
		maximumResidentKeys: maximumResidentKeys,
		keys:                newWeakMap[object.LocalReference, KeyState[TReference, TMetadata]](),
		queues:              map[*RecursiveComputerEvaluationQueue[TReference, TMetadata]]struct{}{},
	}
}

func (rk *boundedResidentKeys[TReference, TMetadata]) lookupLocked(keyReference object.LocalReference) (*KeyState[TReference, TMetadata], bool) {
	ks := rk.keys.get(keyReference)
	return ks, ks != nil
}

// addUnevaluatedLocked adds a key state to the index and queues it. A
// key that is created once more after being forgotten yields the same
// results, as impure keys take the claims to which they are bound, and
// other keys find the results that were uploaded. Impure keys whose
// values are tainted have neither, and are never forgotten. In builds
// that evaluate keys newest requests first, the key inherits the
// priority of the key requesting it.
func (rk *boundedResidentKeys[TReference, TMetadata]) addUnevaluatedLocked(ks, requester *KeyState[TReference, TMetadata]) {
	rk.keys.store(ks.keyReference, ks)
	rk.createdKeysCount++
	if !rk.newestFirst && rk.createdKeysCount >= rk.maximumResidentKeys/2 {
		rk.switchToNewestFirstLocked()
	}
	if rk.newestFirst {
		o := &keyOrder[TReference, TMetadata]{ks: ks, priority: rk.highestPriority}
		if oRequester, ok := rk.order[requester]; ok {
			o.priority = oRequester.priority
		}
		rk.order[ks] = o
	}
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
			hoistingValueState: hoistingValueState[TReference, TMetadata]{
				directVariableDependencies: computedValueState.directVariableDependencies,
			},
			err: util.StatusWrap(err, "Failed to build graphlet"),
		}
	}
	if !variableDependenciesWritesValueOnUpload(ks, marshaledValueState.valueIsCached) {
		// The direct dependencies are only needed to upload
		// the value.
		marshaledValueState.directVariableDependencies = nil
	}
	return &marshaledValueState
}

func (rk *boundedResidentKeys[TReference, TMetadata]) evaluatedLocked(ks *KeyState[TReference, TMetadata]) {
	delete(rk.order, ks)
	if ks.isImpure && isTainted(ks.valueState) {
		rk.taintedImpureKeys = append(rk.taintedImpureKeys, ks)
	}
}

// keyOrder describes the position of an unevaluated key in the order
// in which keys are evaluated, newest requests first.
type keyOrder[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	ks *KeyState[TReference, TMetadata]
	// The priority of the key that last became blocked on this key
	// or on one of the keys requesting it. Keys with the highest
	// priority are evaluated first.
	priority uint64
	// The order in which keys were queued, which breaks ties.
	sequence uint64
	// The queue whose heap contains the key, and the index of the
	// key in it, if the key is queued.
	queue     *RecursiveComputerEvaluationQueue[TReference, TMetadata]
	heapIndex int
}

// keyOrderHeap is a heap of keys that are queued, which yields the key
// with the highest priority first. Ties are broken by yielding the key
// that was queued last.
type keyOrderHeap[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] []*keyOrder[TReference, TMetadata]

func (h keyOrderHeap[TReference, TMetadata]) Len() int {
	return len(h)
}

func (h keyOrderHeap[TReference, TMetadata]) Less(i, j int) bool {
	if h[i].priority != h[j].priority {
		return h[i].priority > h[j].priority
	}
	return h[i].sequence > h[j].sequence
}

func (h keyOrderHeap[TReference, TMetadata]) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIndex = i
	h[j].heapIndex = j
}

func (h *keyOrderHeap[TReference, TMetadata]) Push(x any) {
	o := x.(*keyOrder[TReference, TMetadata])
	o.heapIndex = len(*h)
	*h = append(*h, o)
}

func (h *keyOrderHeap[TReference, TMetadata]) Pop() any {
	old := *h
	n := len(old)
	o := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return o
}

// switchToNewestFirstLocked causes keys to be evaluated newest requests
// first from now on. Every unevaluated key is given an entry in the
// order, and the keys of every queue move from its list into its heap,
// keeping the order in which they were queued.
func (rk *boundedResidentKeys[TReference, TMetadata]) switchToNewestFirstLocked() {
	rc := rk.rc
	rk.newestFirst = true
	rk.order = map[*KeyState[TReference, TMetadata]]*keyOrder[TReference, TMetadata]{}
	addKeys := func(ksl *keyStateList[TReference, TMetadata]) {
		for ks := ksl.head.nextKey; ks != &ksl.head; ks = ks.nextKey {
			rk.order[ks] = &keyOrder[TReference, TMetadata]{ks: ks}
		}
	}
	addKeys(&rc.blockedKeys)
	addKeys(&rc.evaluatingKeys)
	for rceq := range rk.queues {
		for !rceq.queuedKeys.empty() {
			ks := rceq.queuedKeys.popFirst()
			rk.order[ks] = &keyOrder[TReference, TMetadata]{ks: ks}
			rk.pushQueuedLocked(rceq, ks)
		}
	}
	rk.queues = nil
}

func (rk *boundedResidentKeys[TReference, TMetadata]) pushQueuedLocked(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) {
	if !rk.newestFirst {
		rceq.queuedKeys.pushLast(ks)
		rk.queues[rceq] = struct{}{}
		return
	}
	o := rk.order[ks]
	o.sequence = rk.queueSequence
	rk.queueSequence++
	o.queue = rceq
	heap.Push(&rceq.queuedKeysHeap, o)
}

func (rk *boundedResidentKeys[TReference, TMetadata]) popQueuedLocked(rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) *KeyState[TReference, TMetadata] {
	if !rk.newestFirst {
		return rceq.queuedKeys.popFirst()
	}
	o := heap.Pop(&rceq.queuedKeysHeap).(*keyOrder[TReference, TMetadata])
	o.queue = nil
	return o.ks
}

// blockLocked gives a key that became blocked on dependencies the
// highest priority so far, and raises the priorities of the ones that
// are unevaluated to it. This causes the dependencies of keys that have
// been evaluated partially to be evaluated first.
func (rk *boundedResidentKeys[TReference, TMetadata]) blockLocked(ks *KeyState[TReference, TMetadata], missingDependencies []*KeyState[TReference, TMetadata]) {
	if !rk.newestFirst {
		return
	}
	rk.highestPriority++
	rk.order[ks].priority = rk.highestPriority
	for _, ksDep := range missingDependencies {
		rk.raiseLocked(ksDep, rk.highestPriority)
	}
}

// raiseLocked raises the priority of an unevaluated key and of its
// unevaluated dependencies to at least a given value.
//
// TODO: As every block takes a priority above all others, this walks
// all unevaluated keys that the missing dependencies of the blocked key
// depend on, with the lock held. If many keys block on the same key
// that is in progress, its dependencies are walked once for each of
// them. Measure how long the lock is held. If needed, only raise the
// missing dependencies, and let keys take the priority of the keys
// requesting them when they are picked.
func (rk *boundedResidentKeys[TReference, TMetadata]) raiseLocked(ks *KeyState[TReference, TMetadata], priority uint64) {
	o, ok := rk.order[ks]
	if !ok || o.priority >= priority {
		return
	}
	o.priority = priority
	if o.queue != nil {
		heap.Fix(&o.queue.queuedKeysHeap, o.heapIndex)
	}
	for _, ksDep := range ks.valueState.getAttemptDependencies() {
		rk.raiseLocked(ksDep, priority)
	}
}
