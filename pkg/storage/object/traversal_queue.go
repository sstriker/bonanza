package object

import (
	"container/heap"
	"context"
	"sync"

	"bonanza.build/pkg/ds"
	pg_sync "bonanza.build/pkg/sync"
)

// TraversableObject is a constraint for the types of objects that can
// be placed in TraversalQueue.
type TraversableObject interface {
	GetLocalReference() LocalReference

	// HasUnfinalizedParents returns whether the object was reached
	// by traversing one or more of its parents. Processing of those
	// parents can't be completed until that of this object is,
	// unless they have failed in the meantime.
	HasUnfinalizedParents() bool
}

// TraversalQueue is a queue of objects that still need to be processed
// as part of the traversal of one or more graphs of objects. It places
// a limit on the number and total size of parent objects that have been
// dequeued, but whose processing has not been completed. This bounds
// the amount of memory that is used by the traversal.
//
// Objects are dequeued in order of increasing height, so that objects
// lower in the graph are given precedence. If the first object doesn't
// fit within the limit, it needs to wait for operations against other
// objects to complete, as these may cause capacity to be released.
//
// If there are no such operations, all capacity is used by parents that
// are waiting for objects underneath them. If those objects are placed
// behind one that doesn't fit, waiting any longer would cause a
// deadlock. Objects that have parents waiting for them are therefore
// permitted to overtake. If the parent that was dequeued last is waiting
// for any of them, at least that one fits. When it was dequeued, there
// was enough capacity to process everything underneath it. That capacity
// has been released since, and has not been acquired by other objects.
//
// TraversalQueue performs no locking of its own. Callers must hold a
// lock while calling any of its methods.
type TraversalQueue[T TraversableObject] struct {
	remainingParentsLimit Limit
	pendingObjects        pendingObjectsHeap[T]
	operationsCount       int
	wakeup                pg_sync.ConditionVariable

	// Objects that have been permitted to overtake others, but have
	// not been returned by TryDequeue() yet. The capacity needed to
	// process them has already been acquired.
	overtakingObjects []T
}

// NewTraversalQueue creates a TraversalQueue that is initially empty.
func NewTraversalQueue[T TraversableObject](parentsLimit Limit) TraversalQueue[T] {
	return TraversalQueue[T]{
		remainingParentsLimit: parentsLimit,
	}
}

// Enqueue an object, so that it may be returned by TryDequeue().
func (q *TraversalQueue[T]) Enqueue(o T) {
	heap.Push(&q.pendingObjects, o)
	q.Wakeup()
}

// IsEmpty returns whether there are no objects left to dequeue.
func (q *TraversalQueue[T]) IsEmpty() bool {
	return q.pendingObjects.Len() == 0 && len(q.overtakingObjects) == 0
}

// TryDequeue returns the next object to process, if any.
//
// Dequeueing an object not only acquires the capacity needed to process
// the object itself, but also that of all parents along any path
// underneath it. Otherwise we may dequeue too many objects stored at
// the top of the graph, preventing us from processing lower ones
// without exceeding the limit.
//
// ReleaseChildren() needs to be called once it has been determined
// which children of the object need to be processed, and these have been
// enqueued. ReleaseParent() needs to be called once the object has been
// processed completely.
func (q *TraversalQueue[T]) TryDequeue() (T, bool) {
	var none T
	if len(q.overtakingObjects) == 0 {
		if q.pendingObjects.Len() == 0 {
			return none, false
		}
		if q.remainingParentsLimit.AcquireParentAndChildren(q.pendingObjects.Slice[0].GetLocalReference()) {
			q.operationsCount++
			return heap.Pop(&q.pendingObjects).(T), true
		}
		if q.operationsCount > 0 {
			return none, false
		}
		q.selectOvertakingObjects()
		if len(q.overtakingObjects) == 0 {
			return none, false
		}
	}
	o := q.overtakingObjects[0]
	q.overtakingObjects[0] = none
	q.overtakingObjects = q.overtakingObjects[1:]
	return o, true
}

// selectOvertakingObjects removes all objects from the heap that have
// parents waiting for them, and that fit within the limit.
func (q *TraversalQueue[T]) selectOvertakingObjects() {
	objects := q.pendingObjects.Slice
	remainingObjects := objects[:0]
	for _, o := range objects {
		if o.HasUnfinalizedParents() && q.remainingParentsLimit.AcquireParentAndChildren(o.GetLocalReference()) {
			q.operationsCount++
			q.overtakingObjects = append(q.overtakingObjects, o)
		} else {
			remainingObjects = append(remainingObjects, o)
		}
	}
	if len(remainingObjects) < len(objects) {
		clear(objects[len(remainingObjects):])
		q.pendingObjects.Slice = remainingObjects
		heap.Init(&q.pendingObjects)
	}
}

// ReleaseChildren releases the capacity that was acquired by
// TryDequeue() for processing the children of an object.
func (q *TraversalQueue[T]) ReleaseChildren(reference LocalReference) {
	q.finishOperation()
	q.remainingParentsLimit.ReleaseChildren(reference)
	q.Wakeup()
}

// StartWriting needs to be called once all children of an object have
// been processed, if this requires the object to be written to storage.
// This indicates that calling ReleaseParent() no longer depends on
// other objects being dequeued.
func (q *TraversalQueue[T]) StartWriting() {
	q.operationsCount++
}

// FinishWriting needs to be called after an object has been written to
// storage, before calling ReleaseParent().
func (q *TraversalQueue[T]) FinishWriting() {
	q.finishOperation()
}

func (q *TraversalQueue[T]) finishOperation() {
	if q.operationsCount == 0 {
		panic("invalid operations count")
	}
	q.operationsCount--
}

// ReleaseParent releases the capacity that was acquired by TryDequeue()
// for processing the object itself.
func (q *TraversalQueue[T]) ReleaseParent(reference LocalReference) {
	q.remainingParentsLimit.ReleaseParent(reference)
	q.Wakeup()
}

// Wait until it is worth calling TryDequeue() again. Upon success, the
// provided lock will be reacquired. Upon failure, the lock will be left
// unlocked.
func (q *TraversalQueue[T]) Wait(ctx context.Context, l sync.Locker) error {
	return q.wakeup.Wait(ctx, l)
}

// Wakeup causes any pending calls to Wait() to return.
func (q *TraversalQueue[T]) Wakeup() {
	q.wakeup.Broadcast()
}

// pendingObjectsHeap is a binary heap of objects that still need to be
// processed.
type pendingObjectsHeap[T TraversableObject] struct {
	ds.Slice[T]
}

func (h pendingObjectsHeap[T]) Less(i, j int) bool {
	return h.Slice[i].GetLocalReference().CompareByHeight(h.Slice[j].GetLocalReference()) < 0
}
