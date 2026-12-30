package leaserenewing

import (
	"container/heap"
	"context"
	"fmt"
	"sync"

	"bonanza.build/pkg/ds"
	"bonanza.build/pkg/storage/object"
	pg_sync "bonanza.build/pkg/sync"

	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Reference is a constraint for the types of references that are used
// by GraphRenewer.
type Reference[T any] interface {
	comparable
	fmt.Stringer
	object.BasicReference

	WithLocalReference(localReference object.LocalReference) T
}

// GraphRenewer obtains leases for objects by traversing into the parts
// of the graph underneath them for which leases are expired or about to
// expire, and renewing the leases of the objects that are contained
// within.
//
// Traversal is managed centrally, meaning that concurrent calls to
// RenewLease() for overlapping graphs only renew leases of the objects
// they have in common once. The amount of memory used is bounded by a
// limit on the number and total size of parent objects that are being
// processed.
type GraphRenewer[TReference Reference[TReference], TLease any] struct {
	objectUploader                 object.Uploader[TReference, TLease]
	objectStoreSemaphore           *semaphore.Weighted
	maximumUnfinalizedParentsLimit object.Limit
	renewLeases                    bool

	// Fields protected by lock.
	lock                             sync.Mutex
	remainingUnfinalizedParentsLimit object.Limit
	objectsByReference               map[TReference]*objectState[TReference, TLease]
	pendingObjects                   pendingObjectsHeap[TReference, TLease]
	pendingObjectsWakeup             pg_sync.ConditionVariable
}

// NewGraphRenewer creates a GraphRenewer that does not have any objects
// queued. ProcessSingleObject() needs to be called repeatedly to
// process the objects whose leases need to be renewed.
//
// If renewLeases is set, all leases that are due for renewal are
// renewed. If not, this is only done for the ones that prevent the graph
// from being complete.
func NewGraphRenewer[TReference Reference[TReference], TLease any](
	objectUploader object.Uploader[TReference, TLease],
	objectStoreSemaphore *semaphore.Weighted,
	maximumUnfinalizedParentsLimit object.Limit,
	renewLeases bool,
) *GraphRenewer[TReference, TLease] {
	return &GraphRenewer[TReference, TLease]{
		objectUploader:                 objectUploader,
		objectStoreSemaphore:           objectStoreSemaphore,
		maximumUnfinalizedParentsLimit: maximumUnfinalizedParentsLimit,
		renewLeases:                    renewLeases,

		remainingUnfinalizedParentsLimit: maximumUnfinalizedParentsLimit,
		objectsByReference:               map[TReference]*objectState[TReference, TLease]{},
	}
}

// RenewLease obtains a lease for an object, renewing the leases of
// objects underneath it if needed. If the object or any of the objects
// underneath it are absent, nil is returned.
func (gr *GraphRenewer[TReference, TLease]) RenewLease(ctx context.Context, reference TReference) (*object.UploadObjectComplete[TLease], error) {
	localReference := reference.GetLocalReference()
	if localReference.GetDegree() == 0 {
		// Leaf objects have no leases of children that need
		// to be renewed.
		if err := util.AcquireSemaphore(ctx, gr.objectStoreSemaphore, 1); err != nil {
			return nil, err
		}
		result, err := gr.objectUploader.UploadObject(
			ctx,
			reference,
			/* contents = */ nil,
			/* childrenLeases = */ nil,
			/* wantContentsIfIncomplete = */ false,
			gr.renewLeases,
		)
		gr.objectStoreSemaphore.Release(1)
		if err != nil {
			return nil, err
		}
		switch resultType := result.(type) {
		case object.UploadObjectComplete[TLease]:
			return &resultType, nil
		case object.UploadObjectMissing[TLease]:
			return nil, nil
		default:
			return nil, status.Errorf(codes.Internal, "Storage reported leaf object with reference %s as being incomplete", reference)
		}
	}

	// Deny requests for objects that are too big to fit within
	// the limit. getPendingObject() would not be willing to
	// dequeue them.
	if !gr.maximumUnfinalizedParentsLimit.CanAcquireParentAndChildren(localReference) {
		return nil, status.Error(codes.InvalidArgument, "Height or maximum total parents size of the object exceeds the configured limit")
	}

	// Enqueue the object for lease renewal, or join an existing
	// attempt to renew its lease.
	gr.lock.Lock()
	o := gr.getOrCreateObjectStateLocked(reference)
	if o.hasCallers == nil {
		o.hasCallers = &hasCallersState[TLease]{
			done: make(chan struct{}),
		}
	}
	hasCallers := o.hasCallers
	gr.lock.Unlock()

	select {
	case <-hasCallers.done:
		return hasCallers.result, hasCallers.err
	case <-ctx.Done():
		// Renewing continues in the background, so that
		// subsequent calls may still benefit from it.
		return nil, util.StatusFromContext(ctx)
	}
}

// getOrCreateObjectStateLocked looks up the state that is tracked for a
// single object whose lease is being renewed. If no state exists, it is
// created and the object is queued for processing.
func (gr *GraphRenewer[TReference, TLease]) getOrCreateObjectStateLocked(reference TReference) *objectState[TReference, TLease] {
	o, ok := gr.objectsByReference[reference]
	if !ok {
		o = &objectState[TReference, TLease]{
			reference: reference,
		}
		gr.objectsByReference[reference] = o
		heap.Push(&gr.pendingObjects, o)
		gr.pendingObjectsWakeup.Broadcast()
	}
	return o
}

// detachObjectStateLocked removes the object state from the map of
// active objects. This function is either called when the object is
// finalized, or if an error has occurred that prevents us from renewing
// its lease successfully. In the latter case, subsequent calls start a
// new attempt.
func (gr *GraphRenewer[TReference, TLease]) detachObjectStateLocked(o *objectState[TReference, TLease]) {
	if gr.objectsByReference[o.reference] == o {
		delete(gr.objectsByReference, o.reference)
	}
}

// getPendingObject returns the next object for which leases need to be
// renewed. Objects are only dequeued if doing so doesn't cause the
// limit on the number and total size of parent objects to be exceeded.
func (gr *GraphRenewer[TReference, TLease]) getPendingObject(ctx context.Context) (*objectState[TReference, TLease], error) {
	gr.lock.Lock()
	for {
		// Processing objects may cause more of them to be
		// queued. Don't continue until none are left if the
		// context is canceled.
		if ctx.Err() != nil {
			gr.lock.Unlock()
			return nil, util.StatusFromContext(ctx)
		}
		if len(gr.pendingObjects.Slice) > 0 && gr.remainingUnfinalizedParentsLimit.AcquireParentAndChildren(gr.pendingObjects.Slice[0].reference.GetLocalReference()) {
			o := heap.Pop(&gr.pendingObjects).(*objectState[TReference, TLease])
			gr.lock.Unlock()
			return o, nil
		}
		// Upon failure, Wait() returns with the lock released.
		if err := gr.pendingObjectsWakeup.Wait(ctx, &gr.lock); err != nil {
			return nil, err
		}
	}
}

// ProcessSingleObject needs to be invoked repeatedly to ensure that
// GraphRenewer renews leases of objects that are queued. It returns false
// once the provided context is canceled.
func (gr *GraphRenewer[TReference, TLease]) ProcessSingleObject(ctx context.Context) bool {
	o, err := gr.getPendingObject(ctx)
	if err != nil {
		return false
	}

	// Calls against storage are not associated with the context
	// of any of the callers, as multiple callers may depend on the
	// outcome.
	if util.AcquireSemaphore(ctx, gr.objectStoreSemaphore, 1) != nil {
		return false
	}
	go func() {
		localReference := o.reference.GetLocalReference()
		result, err := gr.objectUploader.UploadObject(
			context.Background(),
			o.reference,
			/* contents = */ nil,
			/* childrenLeases = */ nil,
			/* wantContentsIfIncomplete = */ localReference.GetDegree() > 0,
			gr.renewLeases,
		)
		gr.objectStoreSemaphore.Release(1)

		gr.lock.Lock()
		if err == nil {
			switch resultType := result.(type) {
			case object.UploadObjectComplete[TLease]:
				gr.finalizeObjectLocked(o, &resultType, nil)
			case object.UploadObjectIncomplete[TLease]:
				// The leases of one or more children
				// need to be renewed. Queue them. Only
				// retain the outgoing references of
				// the object, so that its contents can
				// be released.
				wantOutgoingReferencesLeases := resultType.WantOutgoingReferencesLeases
				outgoingReferences := resultType.Contents.DetachOutgoingReferences()
				o.hasUnfinalizedChildren = &hasUnfinalizedChildrenState[TLease]{
					leases:                   make([]TLease, localReference.GetDegree()),
					unfinalizedChildrenCount: len(wantOutgoingReferencesLeases),
				}
				for _, i := range wantOutgoingReferencesLeases {
					oChild := gr.getOrCreateObjectStateLocked(o.reference.WithLocalReference(outgoingReferences.GetOutgoingReference(i)))
					oChild.unfinalizedParents = append(oChild.unfinalizedParents, unfinalizedParent[TReference, TLease]{
						object:     o,
						leaseIndex: i,
					})
				}
			case object.UploadObjectMissing[TLease]:
				gr.finalizeObjectLocked(o, nil, nil)
			default:
				panic("unknown upload object result type")
			}
		} else {
			gr.finalizeObjectLocked(o, nil, util.StatusWrapf(err, "Failed to obtain lease for object with reference %s", o.reference))
		}

		// Now that all children have been queued, release the
		// capacity that was reserved for them.
		gr.remainingUnfinalizedParentsLimit.ReleaseChildren(localReference)
		gr.pendingObjectsWakeup.Broadcast()
		gr.lock.Unlock()
	}()
	return true
}

// finalizeObjectLocked is called when the lease of an object has been
// obtained, or when it has been determined that no valid lease can be
// obtained. A nil result indicates that the object or one or more
// objects underneath it are absent.
func (gr *GraphRenewer[TReference, TLease]) finalizeObjectLocked(o *objectState[TReference, TLease], result *object.UploadObjectComplete[TLease], err error) {
	gr.detachObjectStateLocked(o)

	// Unblock callers of RenewLease() waiting for this object.
	if hasCallers := o.hasCallers; hasCallers != nil {
		hasCallers.result = result
		hasCallers.err = err
		close(hasCallers.done)
	}

	// Propagate the outcome to the parents.
	for _, unfinalizedParent := range o.unfinalizedParents {
		oParent := unfinalizedParent.object
		hasUnfinalizedChildren := oParent.hasUnfinalizedChildren
		if result == nil {
			hasUnfinalizedChildren.missingChildrenCount++
		} else {
			hasUnfinalizedChildren.leases[unfinalizedParent.leaseIndex] = result.Lease
		}
		if err != nil && hasUnfinalizedChildren.childErr == nil {
			// Prevent subsequent callers from joining an
			// attempt that is going to fail.
			hasUnfinalizedChildren.childErr = err
			gr.detachObjectStateLocked(oParent)
		}

		hasUnfinalizedChildren.unfinalizedChildrenCount--
		if hasUnfinalizedChildren.unfinalizedChildrenCount == 0 {
			oParent.hasUnfinalizedChildren = nil
			gr.finalizeParentLocked(oParent, hasUnfinalizedChildren)
		}
	}

	gr.remainingUnfinalizedParentsLimit.ReleaseParent(o.reference.GetLocalReference())
	gr.pendingObjectsWakeup.Broadcast()
}

// finalizeParentLocked is called when an object is no longer waiting
// for the leases of any of its children to be renewed. Unless an error
// occurred, the object is updated to use the leases that were obtained.
func (gr *GraphRenewer[TReference, TLease]) finalizeParentLocked(o *objectState[TReference, TLease], hasUnfinalizedChildren *hasUnfinalizedChildrenState[TLease]) {
	if err := hasUnfinalizedChildren.childErr; err != nil {
		gr.finalizeObjectLocked(o, nil, err)
		return
	}

	// Update the leases of the object. Leases of children that
	// were not renewed are left at the zero value, meaning that
	// the ones that are currently stored are retained.
	//
	// This is also done if one or more children are absent, as
	// this reduces the amount of work that needs to be performed
	// when retrying after the absent objects have been uploaded.
	go func() {
		if err := util.AcquireSemaphore(context.Background(), gr.objectStoreSemaphore, 1); err != nil {
			panic(err)
		}
		result, err := gr.objectUploader.UploadObject(
			context.Background(),
			o.reference,
			/* contents = */ nil,
			hasUnfinalizedChildren.leases,
			/* wantContentsIfIncomplete = */ false,
			gr.renewLeases,
		)
		gr.objectStoreSemaphore.Release(1)

		gr.lock.Lock()
		defer gr.lock.Unlock()
		if err != nil {
			gr.finalizeObjectLocked(o, nil, util.StatusWrapf(err, "Failed to update leases for object with reference %s", o.reference))
			return
		}
		if hasUnfinalizedChildren.missingChildrenCount > 0 {
			// One or more objects underneath are absent.
			gr.finalizeObjectLocked(o, nil, nil)
			return
		}
		switch resultType := result.(type) {
		case object.UploadObjectComplete[TLease]:
			gr.finalizeObjectLocked(o, &resultType, nil)
		case object.UploadObjectIncomplete[TLease]:
			// The leases we obtained were not accepted, or
			// objects that were previously complete became
			// incomplete. This shouldn't happen under
			// normal conditions. Return a transient error,
			// so that the object isn't erroneously reported
			// as being incomplete.
			gr.finalizeObjectLocked(o, nil, status.Errorf(codes.Internal, "Leases of children of object with reference %s expired before renewing leases completed", o.reference))
		case object.UploadObjectMissing[TLease]:
			gr.finalizeObjectLocked(o, nil, status.Errorf(codes.Internal, "Object with reference %s went missing before renewing of leases completed", o.reference))
		default:
			panic("unknown upload object result type")
		}
	}()
}

// objectState contains all of the state associated with an object
// whose lease is in the process of being renewed.
type objectState[TReference Reference[TReference], TLease any] struct {
	reference TReference

	// If set, one or more calls to RenewLease() are waiting for
	// the lease of this object to be renewed.
	hasCallers *hasCallersState[TLease]

	// Objects that are waiting for the lease of this object to be
	// renewed.
	unfinalizedParents []unfinalizedParent[TReference, TLease]

	// If set, the object is waiting for the leases of one or more
	// of its children to be renewed.
	hasUnfinalizedChildren *hasUnfinalizedChildrenState[TLease]
}

// hasCallersState is attached to the state of an object that has one or
// more callers waiting for renewal of leases of that object to
// complete.
type hasCallersState[TLease any] struct {
	done   chan struct{}
	result *object.UploadObjectComplete[TLease]
	err    error
}

type unfinalizedParent[TReference Reference[TReference], TLease any] struct {
	object     *objectState[TReference, TLease]
	leaseIndex int
}

// hasUnfinalizedChildrenState contains all state for a single object
// that is waiting for the leases of one or more of its children to be
// renewed.
type hasUnfinalizedChildrenState[TLease any] struct {
	leases                   []TLease
	missingChildrenCount     int
	childErr                 error
	unfinalizedChildrenCount int
}

// pendingObjectsHeap is a binary heap of objects whose leases still
// need to be renewed. Objects are processed in order of increasing
// height, so that objects lower in the graph are given precedence.
// This ensures that the limit on the number and total size of parent
// objects can't be exhausted by objects higher up in the graph.
type pendingObjectsHeap[TReference Reference[TReference], TLease any] struct {
	ds.Slice[*objectState[TReference, TLease]]
}

func (h pendingObjectsHeap[TReference, TLease]) Less(i, j int) bool {
	ri, rj := h.Slice[i].reference.GetLocalReference(), h.Slice[j].reference.GetLocalReference()
	return ri.CompareByHeight(rj) < 0
}
