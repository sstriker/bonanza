package dag

import (
	"context"
	"io"
	"sync"

	"bonanza.build/pkg/proto/storage/dag"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	pg_sync "bonanza.build/pkg/sync"

	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var (
	statusClientCanceledUpload = status.New(codes.Canceled, "Client canceled upload of object").Proto()
	statusChildUploadFailure   = status.New(codes.Canceled, "One or more child objects were not uploaded successfully").Proto()
	statusRootUploadFailure    = status.New(codes.Canceled, "Root object was not uploaded successfully").Proto()
	statusObjectWentMissing    = status.New(codes.Internal, "Object went missing before renewing of leases completed").Proto()
	statusNoLongerNeeded       = status.New(codes.Canceled, "Object is no longer needed by any of its parents").Proto()
)

type uploaderServer[TLease any] struct {
	objectUploader                 object.Uploader[object.GlobalReference, TLease]
	objectStoreSemaphore           *semaphore.Weighted
	tagResolver                    tag.Resolver[object.Namespace]
	tagUpdater                     tag.Updater[object.Namespace, TLease]
	leaseRenewalQueue              tag.LeaseRenewalQueue[object.Namespace]
	maximumUnfinalizedDAGsCount    uint32
	maximumUnfinalizedParentsLimit object.Limit
}

// NewUploaderServer creates a gRPC server that is capable of forwarding
// storage requests of the dag.Uploader API to instances of
// object.Uploader and tag.Updater.
//
// If checking the existence of an object yields that it is present,
// but that leases of one or more of its children are expired or about
// to expire, the server traverses into these children to renew their
// leases. This is done without involving the client, which may not be
// in possession of these objects. Only if traversal yields that an
// object underneath is absent, the client is requested to provide the
// objects along the path to it.
//
// Before a claim is written, its tag is resolved through tagResolver.
// This renews the lease of a claim that is stored and whose objects are
// present, so that the claim that is written does not replace it as
// having expired.
//
// Leases that are merely due for renewal are not renewed as part of the
// upload. If this is the case for objects referenced by a tag, the tag
// is placed in a queue to have its lease renewed at a later point in
// time.
func NewUploaderServer[TLease any](
	objectUploader object.Uploader[object.GlobalReference, TLease],
	objectStoreSemaphore *semaphore.Weighted,
	tagResolver tag.Resolver[object.Namespace],
	tagUpdater tag.Updater[object.Namespace, TLease],
	leaseRenewalQueue tag.LeaseRenewalQueue[object.Namespace],
	maximumUnfinalizedDAGsCount uint32,
	maximumUnfinalizedParentsLimit object.Limit,
) dag.UploaderServer {
	return &uploaderServer[TLease]{
		objectUploader:                 objectUploader,
		tagResolver:                    tagResolver,
		tagUpdater:                     tagUpdater,
		leaseRenewalQueue:              leaseRenewalQueue,
		objectStoreSemaphore:           objectStoreSemaphore,
		maximumUnfinalizedDAGsCount:    maximumUnfinalizedDAGsCount,
		maximumUnfinalizedParentsLimit: maximumUnfinalizedParentsLimit,
	}
}

// UploadDags can be used to upload objects contained in a DAG to
// object.Uploader. Upon success, it can optionally create tags pointing
// to the DAG's root object.
func (s *uploaderServer[TLease]) UploadDags(stream dag.Uploader_UploadDagsServer) error {
	// Perform handshake to negotiate the maximum amount of state
	// the client and server are willing to keep in memory.
	request, err := stream.Recv()
	if err != nil {
		if err == io.EOF {
			return status.Error(codes.InvalidArgument, "Did not receive initial message from client")
		}
		return err
	}
	handshakeRequest := request.GetHandshake()
	if handshakeRequest == nil {
		return status.Error(codes.InvalidArgument, "Initial message from client did not contain a handshake")
	}
	namespace, err := object.NewNamespace(handshakeRequest.GetNamespace())
	if err != nil {
		return util.StatusWrap(err, "Invalid namespace")
	}
	maximumUnfinalizedParentsLimit := s.maximumUnfinalizedParentsLimit
	if clientLimit := handshakeRequest.GetMaximumUnfinalizedParentsLimit(); clientLimit != nil {
		maximumUnfinalizedParentsLimit = maximumUnfinalizedParentsLimit.Min(object.NewLimit(clientLimit))
	}

	uh := dag.UploadDagsResponse_Handshake_builder{
		MaximumUnfinalizedDagsCount: s.maximumUnfinalizedDAGsCount,
	}.Build()
	udr := dag.UploadDagsResponse_builder{
		Handshake: proto.ValueOrDefault(uh),
	}.Build()
	if err := stream.Send(udr); err != nil {
		return err
	}

	// Process incoming replication requests.
	group, groupCtx := errgroup.WithContext(stream.Context())
	group.Go(func() error {
		r := dagReceiver[TLease]{
			server:                         s,
			stream:                         stream,
			group:                          group,
			context:                        groupCtx,
			namespace:                      namespace,
			maximumUnfinalizedParentsLimit: maximumUnfinalizedParentsLimit,

			objectsByReference: map[object.LocalReference]*objectState[TLease]{},
			pendingObjects:     object.NewTraversalQueue[*objectState[TLease]](maximumUnfinalizedParentsLimit),
			requestedObjects:   map[uint64]*objectState[TLease]{},
		}
		r.lastRequestedObject = &r.firstRequestedObject
		r.lastFinalizedObject = &r.firstFinalizedObject
		r.lastFinalizedTag = &r.firstFinalizedTag
		group.Go(r.processIncomingMessages)
		group.Go(r.processPendingObjects)
		group.Go(r.processOutgoingMessages)
		return nil
	})
	return group.Wait()
}

// objectState contains all state that needs to be tracked for a single
// object as part of UploadDags().
type objectState[TLease any] struct {
	reference object.LocalReference

	// If set, the FinalizeObject message that still needs to be
	// sent to the client to report whether or not an object was
	// successfully written to storage.
	//
	// This field may be set multiple times during the lifetime of
	// objectState. If an object has already been received by the
	// server and is in the process of being written to storage, it
	// may also appear in other DAGs, or other parts of the same
	// DAG. In that case a second FinalizeObject message still needs
	// to be sent to the client to release the reference index.
	finalizeObject *dag.UploadDagsResponse_FinalizeObject

	// If the RequestObjectContents or FinalizeObject message is
	// queued for transmission, the next object in the transmission
	// queue.
	nextRequestedOrFinalizedObject *objectState[TLease]

	// If set, the object is still in the process of its existence
	// being checked, transmitted to the server, or written into
	// object.Uploader.
	unfinalized *unfinalizedObjectState[TLease]

	// The number of times InitiateDag was called without specifying
	// a root tag, for which no FinalizeObject has been returned
	// yet.
	unfinalizedDAGsWithoutTagsCount uint32

	// When the object is finalized, the result of uploading it. It
	// contains the lease that needs to be provided to
	// UploadObject() when writing parent objects, and UpdateTag()
	// when writing tags.
	uploadResult object.UploadObjectComplete[TLease]

	// If set, the object is present in storage, but the leases of
	// one or more of its children need to be renewed. The server
	// traverses into these children without involving the client.
	// If it turns out that one or more objects underneath are
	// absent, a RequestObjectChildren message is sent to the client
	// to request reference indices for the object's children.
	//
	// This field contains the outgoing references of the object,
	// as stored in storage. These are used to determine which
	// objects the children refer to, as opposed to trusting the
	// client. Only the outgoing references are retained, so that
	// the contents of the object can be released.
	storedOutgoingReferences object.OutgoingReferences[object.LocalReference]

	// If set, the object is absent, or one or more objects
	// underneath it are absent. These objects can only be obtained
	// by requesting them from the client.
	//
	// If the object has been assigned a reference index,
	// RequestObjectContents or RequestObjectChildren is sent to the
	// client. Otherwise, the object was reached by traversing into
	// an object for the purpose of renewing leases, and this state
	// is propagated to its parents. Once the object is assigned a
	// reference index, the request is sent.
	needsClient bool
}

// needsChildren returns whether an object that is a parent of others is
// still waiting for those to be uploaded.
func (o *objectState[TLease]) needsChildren() bool {
	return o.unfinalized != nil && !o.unfinalized.hasUnfinalizedChildren.hasChildFailures
}

func (o *objectState[TLease]) GetLocalReference() object.LocalReference {
	return o.reference
}

func (o *objectState[TLease]) HasUnfinalizedParents() bool {
	return len(o.unfinalized.unfinalizedParents) > 0
}

// unfinalizedObjectState contains all state for a single object that is
// in the process of its existence being checked, transmitted to the
// server, or written into object.Uploader.
type unfinalizedObjectState[TLease any] struct {
	// If set, the object has been assigned a reference index, but
	// has neither been requested from the client, nor finalized. As
	// the client can't rule out that the object is still requested,
	// it may not close the stream for sending.
	isRequestable bool

	// If the object is the root of a DAG, the tag that needs to be
	// written into TagStore after upload has completed.
	tags []*unfinalizedTagState
	// If the object is a child, the list of parent objects that
	// can't be written to store yet, due to the child not being
	// stored yet.
	unfinalizedParents []unfinalizedParent[TLease]
	// If the object is a parent, the object's contents that should
	// be written to storage after all children have been stored.
	hasUnfinalizedChildren *hasUnfinalizedChildrenState[TLease]
}

type unfinalizedParent[TLease any] struct {
	object *objectState[TLease]
	lease  *TLease
}

// hasUnfinalizedChildrenState contains all state for a single object
// that has been sent by the client to the server, but cannot be written
// to storage yet, due to one or more children not being stored yet.
type hasUnfinalizedChildrenState[TLease any] struct {
	contents                 *object.Contents
	leases                   []TLease
	hasChildFailures         bool
	unfinalizedChildrenCount int
}

// unfinalizedTagState contains all state for a single tag that is in
// the process of being uploaded to storage.
type unfinalizedTagState struct {
	rootReferenceIndex uint64
	key                tag.Key
	signedValue        tag.SignedValue
}

// finalizedTagState contains all state for a single tag that has been
// written to storage, but for which a FinalizeTag message still needs
// to be sent back to the client.
type finalizedTagState struct {
	finalization     dag.UploadDagsResponse_FinalizeTag
	nextFinalizedTag *finalizedTagState
}

// dagReceiver contains all state that needs to be tracked during a call
// to UploadDags().
type dagReceiver[TLease any] struct {
	// Constant fields.
	server                         *uploaderServer[TLease]
	stream                         dag.Uploader_UploadDagsServer
	group                          *errgroup.Group
	context                        context.Context
	namespace                      object.Namespace
	maximumUnfinalizedParentsLimit object.Limit

	lock             sync.Mutex
	gracefulShutdown bool

	// Counter for limiting the maximum amount of parallelism.
	unfinalizedDAGsCount uint32

	objectsByReference map[object.LocalReference]*objectState[TLease]

	// Queue of objects that still need to be replicated.
	pendingObjects object.TraversalQueue[*objectState[TLease]]

	// The number of objects for which isRequestable is set.
	requestableObjectCount int
	// The number of objects that have been assigned a reference
	// index, but have not been finalized.
	unfinalizedObjectCount int

	// Queues for messages to be sent back to the client.
	firstRequestedObject   *objectState[TLease]
	lastRequestedObject    **objectState[TLease]
	requestedObjectCount   int
	firstFinalizedObject   *objectState[TLease]
	lastFinalizedObject    **objectState[TLease]
	firstFinalizedTag      *finalizedTagState
	lastFinalizedTag       **finalizedTagState
	outgoingMessagesWakeup pg_sync.ConditionVariable

	// Objects for which we have sent RequestObjectContents, but
	// still need to receive ProvideObjectContents.
	requestedObjects map[uint64]*objectState[TLease]
}

// getOrCreateObjectState looks up the state that is tracked by
// UploadDags() for a single object. If no state exists, it is created.
func (r *dagReceiver[TLease]) getOrCreateObjectState(reference object.LocalReference, referenceIndex uint64) *objectState[TLease] {
	o, ok := r.objectsByReference[reference]
	if ok {
		if o.finalizeObject == nil {
			uf := dag.UploadDagsResponse_FinalizeObject_builder{
				LowestReferenceIndex: referenceIndex,
			}.Build()
			o.finalizeObject = uf
			if o.unfinalized == nil {
				// An existing object appeared in
				// another (part of the) DAG, and we
				// have already sent a FinalizeObject
				// message back to the client. Schedule
				// the transmission of another
				// FinalizeObject message, indicating
				// that we don't want the client to send
				// the object's contents again.
				r.queueFinalizeObjectLocked(o, nil)
			} else {
				// The object was reached by traversing
				// into objects for the purpose of
				// renewing leases. If it was determined
				// to be absent, or to have absent
				// objects underneath it, it can be
				// requested from the client now that it
				// has a reference index.
				r.unfinalizedObjectCount++
				if o.needsClient {
					r.queueRequestObjectContentsLocked(o)
				} else {
					r.setRequestableLocked(o, true)
				}
			}
		} else {
			// A FinalizeObject message was already
			// scheduled to be transmitted. Make sure that
			// we send back a single FinalizeObject message
			// that acknowledges both reference indices at
			// the same time.
			o.finalizeObject.SetAdditionalReferenceIndices(o.finalizeObject.GetAdditionalReferenceIndices() + 1)
		}
	} else {
		// Object was not seen before, or its state has already
		// been purged in the meantime.
		uf := dag.UploadDagsResponse_FinalizeObject_builder{
			LowestReferenceIndex: referenceIndex,
		}.Build()
		o = &objectState[TLease]{
			reference:      reference,
			finalizeObject: uf,
			unfinalized:    &unfinalizedObjectState[TLease]{},
		}
		r.unfinalizedObjectCount++
		r.setRequestableLocked(o, true)
		r.objectsByReference[reference] = o
		r.pendingObjects.Enqueue(o)
	}
	return o
}

// getOrCreateTraversedObjectStateLocked looks up the state that is
// tracked by UploadDags() for a single object that is reached by
// traversing into an object for the purpose of renewing leases. If no
// state exists, it is created. As the client may not be in possession
// of the object, no reference index is assigned to it.
func (r *dagReceiver[TLease]) getOrCreateTraversedObjectStateLocked(reference object.LocalReference) *objectState[TLease] {
	o, ok := r.objectsByReference[reference]
	if !ok {
		o = &objectState[TLease]{
			reference:   reference,
			unfinalized: &unfinalizedObjectState[TLease]{},
		}
		r.objectsByReference[reference] = o
		r.pendingObjects.Enqueue(o)
	}
	return o
}

// setRequestableLocked updates whether an object is one for which the
// client is waiting for it to be either requested or finalized.
func (r *dagReceiver[TLease]) setRequestableLocked(o *objectState[TLease], isRequestable bool) {
	if o.unfinalized.isRequestable != isRequestable {
		o.unfinalized.isRequestable = isRequestable
		if isRequestable {
			r.requestableObjectCount++
		} else {
			r.requestableObjectCount--
		}
	}
}

// markNeedsClientLocked is called when an object is determined to be
// absent, or to have one or more absent objects underneath it. If the
// object has a reference index, it is requested from the client.
// Otherwise, its parents are marked as well, so that the client is
// requested to provide the objects along the path to it. If there are no
// parents left that need the object, it is finalized.
func (r *dagReceiver[TLease]) markNeedsClientLocked(o *objectState[TLease]) {
	if o.unfinalized == nil || o.needsClient {
		return
	}
	o.needsClient = true
	if o.finalizeObject != nil {
		r.setRequestableLocked(o, false)
		r.queueRequestObjectContentsLocked(o)
	} else {
		for _, unfinalizedParent := range o.unfinalized.unfinalizedParents {
			if unfinalizedParent.object.needsChildren() {
				r.markNeedsClientLocked(unfinalizedParent.object)
			}
		}
		r.finalizeIfNoLongerNeededLocked(o)
	}
}

// finalizeIfNoLongerNeededLocked finalizes an object that can only be
// obtained by requesting it from the client, if there is no way to do
// so. This is the case if the object has no reference index, and none
// of its parents need it any longer. Keeping it would cause the
// capacity that is reserved for it to never be released.
func (r *dagReceiver[TLease]) finalizeIfNoLongerNeededLocked(o *objectState[TLease]) {
	if o.unfinalized == nil || !o.needsClient || o.finalizeObject != nil {
		return
	}
	for _, unfinalizedParent := range o.unfinalized.unfinalizedParents {
		if unfinalizedParent.object.needsChildren() {
			return
		}
	}

	if o.storedOutgoingReferences == nil {
		// The object is absent, meaning that the capacity for
		// its children is still reserved.
		r.pendingObjects.ReleaseChildren(o.reference)
	}
	r.finalizeObjectLocked(o, object.UploadObjectComplete[TLease]{}, statusNoLongerNeeded)
}

// finalizeChildrenNoLongerNeededLocked is called when an object no
// longer needs its children to be uploaded. It finalizes the ones for
// which this means that they can no longer be obtained.
func (r *dagReceiver[TLease]) finalizeChildrenNoLongerNeededLocked(outgoingReferences object.OutgoingReferences[object.LocalReference]) {
	for i := 0; i < outgoingReferences.GetDegree(); i++ {
		if oChild, ok := r.objectsByReference[outgoingReferences.GetOutgoingReference(i)]; ok {
			r.finalizeIfNoLongerNeededLocked(oChild)
		}
	}
}

// detachObjectState removes the object state from the map of active
// objects. This function is either called when the object is fully
// processed, or if an error has occurred that prevents us from
// deduplicating requests to replicate.
func (r *dagReceiver[TLease]) detachObjectState(o *objectState[TLease]) {
	if r.objectsByReference[o.reference] == o {
		delete(r.objectsByReference, o.reference)
	}
}

// isDoneLocked returns whether the client has been informed of the
// outcome of uploading all of its objects and DAGs, and no more of them
// will follow. Any objects that are still pending don't need to be
// processed, as these can only be underneath objects whose upload was
// canceled or failed.
func (r *dagReceiver[TLease]) isDoneLocked() bool {
	return r.gracefulShutdown && r.unfinalizedDAGsCount == 0 && r.unfinalizedObjectCount == 0
}

// processIncomingMessages processes messages InitiateDag and
// ProvideObjectContents messages sent by the client.
func (r *dagReceiver[TLease]) processIncomingMessages() error {
	var nextReferenceIndex uint64
	for {
		request, err := r.stream.Recv()
		if err == io.EOF {
			r.lock.Lock()
			if a, b, c := r.requestableObjectCount, r.requestedObjectCount, len(r.requestedObjects); a != 0 || b != 0 || c != 0 {
				r.lock.Unlock()
				return status.Errorf(codes.InvalidArgument, "Client closed the request, even though the server had neither requested nor finalized %d objects, had %d object request messages queued, and was waiting for the contents of %d objects from the client", a, b, c)
			}

			// The client has finished sending all objects
			// belonging to the DAGs it wanted to upload.
			// The client can no longer send any
			// ProvideObjectContents messages without
			// sending another InitializeDag. Permit a
			// graceful shutdown.
			r.gracefulShutdown = true
			r.pendingObjects.Wakeup()
			r.outgoingMessagesWakeup.Broadcast()
			r.lock.Unlock()
			return nil
		} else if err != nil {
			return err
		}

		switch request.WhichType() {
		case dag.UploadDagsRequest_InitiateDag_case:
			initiateDAG := request.GetInitiateDag()
			rootReference, err := r.namespace.NewLocalReference(initiateDAG.GetRootReference())
			if err != nil {
				return util.StatusWrap(err, "Invalid root reference")
			}

			// Deny requests to upload DAGs that have an
			// excessive height or size. Queueing these
			// would be pointless, as getPendingObject()
			// wouldn't be willing to dequeue them.
			if !r.maximumUnfinalizedParentsLimit.CanAcquireParentAndChildren(rootReference) {
				return status.Error(codes.InvalidArgument, "Height or maximum total parents size of the object exceeds the limit that was established during handshaking")
			}

			var rootTag *unfinalizedTagState
			if rootTagMessage := initiateDAG.GetRootTag(); rootTagMessage != nil {
				key, err := tag.NewKeyFromProto(rootTagMessage.GetKey())
				if err != nil {
					return util.StatusWrap(err, "Invalid root tag key")
				}
				signedValue, err := tag.NewSignedValueFromProto(
					tag_pb.SignedValue_builder{
						Value: tag_pb.Value_builder{
							Reference: rootReference.GetRawReference(),
							Timestamp: rootTagMessage.GetTimestamp(),
							KeepFirst: rootTagMessage.GetKeepFirst(),
						}.Build(),
						Signature: rootTagMessage.GetSignature(),
					}.Build(),
					r.namespace.ReferenceFormat,
					key,
				)
				if err != nil {
					return util.StatusWrap(err, "Invalid root tag signed value")
				}
				rootTag = &unfinalizedTagState{
					rootReferenceIndex: nextReferenceIndex,
					key:                key,
					signedValue:        signedValue,
				}
			}

			// The client should respect the maximum number of
			// DAGs that the server is willing to process at once.
			r.lock.Lock()
			if r.unfinalizedDAGsCount == r.server.maximumUnfinalizedDAGsCount {
				r.lock.Unlock()
				return status.Error(codes.InvalidArgument, "Client did not respect the maximum unfinalized DAGs count that was established during handshaking")
			}
			r.unfinalizedDAGsCount++

			o := r.getOrCreateObjectState(rootReference, nextReferenceIndex)
			if rootTag == nil {
				// Because no tag was provided, we will
				// not send back FinalizeTag. This means
				// that FinalizeObject of the root
				// object concludes the transmission of
				// this DAG.
				o.unfinalizedDAGsWithoutTagsCount++
			} else if o.unfinalized == nil {
				// The provided DAG was already uploaded
				// previously. Simply write an
				// additional tag in TagStore.
				r.updateAndFinalizeTag(o.uploadResult, rootTag)
			} else {
				// DAG for which we don't know if it
				// exists yet.
				o.unfinalized.tags = append(o.unfinalized.tags, rootTag)
			}
			r.lock.Unlock()

			nextReferenceIndex++
		case dag.UploadDagsRequest_ProvideObjectContents_case:
			provideObjectContents := request.GetProvideObjectContents()
			r.lock.Lock()
			o, ok := r.requestedObjects[provideObjectContents.GetLowestReferenceIndex()]
			if !ok {
				r.lock.Unlock()
				return status.Errorf(codes.InvalidArgument, "Client provided object contents for lowest reference index %d, which was not expected", provideObjectContents.GetLowestReferenceIndex())
			}
			delete(r.requestedObjects, provideObjectContents.GetLowestReferenceIndex())

			if o.storedOutgoingReferences != nil {
				r.lock.Unlock()
				return status.Errorf(codes.InvalidArgument, "Client provided object contents for lowest reference index %d, even though its children were requested", provideObjectContents.GetLowestReferenceIndex())
			}
			o.needsClient = false

			if len(provideObjectContents.GetObjectContents()) == 0 {
				// Client left ObjectContents unset. This can
				// be used to clients to cancel the
				// transmission of DAGs without tearing down
				// the connection entirely.
				r.pendingObjects.ReleaseChildren(o.reference)
				r.finalizeObjectLocked(o, object.UploadObjectComplete[TLease]{}, statusClientCanceledUpload)
				r.lock.Unlock()
			} else {
				r.lock.Unlock()

				// Validate the contents of the provided object.
				contents, err := object.NewContentsFromFullData(o.reference, provideObjectContents.GetObjectContents())
				if err != nil {
					return util.StatusWrapf(err, "Invalid contents for object with reference %s", o.reference)
				}

				degree := o.reference.GetDegree()
				leases := make([]TLease, degree)
				unfinalizedChildrenCount := 0

				// Schedule replication of any children.
				r.lock.Lock()
				for i := 0; i < degree; i++ {
					oChild := r.getOrCreateObjectState(contents.GetOutgoingReference(i), nextReferenceIndex)
					if oChild.unfinalized == nil {
						// Child has already finished replicating.
						leases[i] = oChild.uploadResult.Lease
					} else {
						oChild.unfinalized.unfinalizedParents = append(
							oChild.unfinalized.unfinalizedParents,
							unfinalizedParent[TLease]{
								object: o,
								lease:  &leases[i],
							},
						)
						unfinalizedChildrenCount++
					}
					nextReferenceIndex++
				}

				if unfinalizedChildrenCount > 0 {
					// The object has one or more
					// children that still need to
					// be checked for existence
					// and/or replicated. This means
					// that the current object's
					// contents can't be written
					// just yet. Preserve them, so
					// that finalizeObjectLocked()
					// against the child object can
					// write them.
					o.unfinalized.hasUnfinalizedChildren = &hasUnfinalizedChildrenState[TLease]{
						contents:                 contents,
						leases:                   leases,
						unfinalizedChildrenCount: unfinalizedChildrenCount,
					}
				} else {
					r.pendingObjects.StartWriting()
				}

				// Now that all child objects have been
				// enqueued, release excess capacity
				// reserved by getPendingObject().
				r.pendingObjects.ReleaseChildren(o.reference)
				r.lock.Unlock()

				if unfinalizedChildrenCount == 0 {
					r.putObject(o, contents, leases)
				}
			}
		case dag.UploadDagsRequest_ProvideObjectChildren_case:
			provideObjectChildren := request.GetProvideObjectChildren()
			r.lock.Lock()
			o, ok := r.requestedObjects[provideObjectChildren.GetLowestReferenceIndex()]
			if !ok || o.storedOutgoingReferences == nil {
				r.lock.Unlock()
				return status.Errorf(codes.InvalidArgument, "Client provided object children for lowest reference index %d, which was not expected", provideObjectChildren.GetLowestReferenceIndex())
			}
			delete(r.requestedObjects, provideObjectChildren.GetLowestReferenceIndex())

			if provideObjectChildren.GetCancel() {
				// Client canceled the transmission of
				// DAGs containing this object.
				r.finalizeObjectLocked(o, object.UploadObjectComplete[TLease]{}, statusClientCanceledUpload)
				r.lock.Unlock()
				continue
			}

			outgoingReferences := o.storedOutgoingReferences
			o.storedOutgoingReferences = nil
			o.needsClient = false

			// Assign reference indices to all children.
			// Determine which objects they refer to based
			// on the contents of the object in storage.
			//
			// The object is only waiting for the children
			// that were traversed into while renewing
			// leases, as the leases of the other children
			// were still valid. The other children are
			// merely checked for existence, so that
			// FinalizeObject messages can be sent for them.
			for i := 0; i < outgoingReferences.GetDegree(); i++ {
				r.getOrCreateObjectState(outgoingReferences.GetOutgoingReference(i), nextReferenceIndex)
				nextReferenceIndex++
			}

			// If the children that were traversed into
			// have all been finalized in the meantime (e.g.,
			// because absent objects were provided by the
			// client as part of another DAG), finalizing the
			// object was deferred until now.
			if hasUnfinalizedChildren := o.unfinalized.hasUnfinalizedChildren; hasUnfinalizedChildren != nil && hasUnfinalizedChildren.unfinalizedChildrenCount == 0 {
				o.unfinalized.hasUnfinalizedChildren = nil
				r.finalizeParentLocked(o, hasUnfinalizedChildren)
			}
			r.lock.Unlock()
		default:
			return status.Error(codes.InvalidArgument, "Client sent a message of an unknown type")
		}
	}
}

// queueRequestObjectContentsLocked queues aeRequestObjectContents
// message for transmission back to the client.
func (r *dagReceiver[TLease]) queueRequestObjectContentsLocked(o *objectState[TLease]) {
	if o.nextRequestedOrFinalizedObject != nil || r.lastRequestedObject == &o.nextRequestedOrFinalizedObject || r.lastFinalizedObject == &o.nextRequestedOrFinalizedObject {
		panic("RequestObjectContents or FinalizeObject message is already requested for object")
	}
	*r.lastRequestedObject = o
	r.lastRequestedObject = &o.nextRequestedOrFinalizedObject
	r.requestedObjectCount++
	r.outgoingMessagesWakeup.Broadcast()
}

// queueFinalizeObjectLocked queues a FinalizeObject message for
// transmission back to the client.
func (r *dagReceiver[TLease]) queueFinalizeObjectLocked(o *objectState[TLease], status *statuspb.Status) {
	if o.finalizeObject == nil {
		panic("attempted to schedule FinalizeObject message for object that did not have an outstanding request")
	}
	o.finalizeObject.SetStatus(status)

	if o.nextRequestedOrFinalizedObject != nil || r.lastRequestedObject == &o.nextRequestedOrFinalizedObject || r.lastFinalizedObject == &o.nextRequestedOrFinalizedObject {
		panic("RequestObjectContents or FinalizeObject message is already requested for object")
	}
	*r.lastFinalizedObject = o
	r.lastFinalizedObject = &o.nextRequestedOrFinalizedObject
	r.outgoingMessagesWakeup.Broadcast()
}

// queueFinalizeTagLocked queues a FinalizeTag message for transmission
// back to the client. For claims that were written successfully, the
// value that the tag holds is provided as well.
func (r *dagReceiver[TLease]) queueFinalizeTagLocked(rootReferenceIndex uint64, status *statuspb.Status, signedValue *tag_pb.SignedValue) {
	t := &finalizedTagState{}
	t.finalization.SetRootReferenceIndex(rootReferenceIndex)
	t.finalization.SetStatus(status)
	t.finalization.SetSignedValue(signedValue)

	*r.lastFinalizedTag = t
	r.lastFinalizedTag = &t.nextFinalizedTag
	r.outgoingMessagesWakeup.Broadcast()
}

// getPendingObject returns the next object that needs to be checked for
// existence in object.Uploader.
func (r *dagReceiver[TLease]) getPendingObject() (*objectState[TLease], error) {
	r.lock.Lock()
	for {
		if r.isDoneLocked() {
			r.lock.Unlock()
			return nil, nil
		}
		if o, ok := r.pendingObjects.TryDequeue(); ok {
			r.lock.Unlock()
			return o, nil
		}

		if err := r.pendingObjects.Wait(r.context, &r.lock); err != nil {
			return nil, err
		}
	}
}

// processPendingObjects processes objects that have been queued to have
// their existence in object.Uploader checked.
func (r *dagReceiver[TLease]) processPendingObjects() error {
	for {
		o, err := r.getPendingObject()
		if o == nil {
			return err
		}

		if err := util.AcquireSemaphore(r.context, r.server.objectStoreSemaphore, 1); err != nil {
			return err
		}
		r.group.Go(func() error {
			result, err := r.server.objectUploader.UploadObject(
				r.context,
				r.namespace.WithLocalReference(o.reference),
				/* contents = */ nil,
				/* leases = */ nil,
				/* wantContentsIfIncomplete = */ o.reference.GetDegree() > 0,
				/* renewLeases = */ false,
			)
			r.server.objectStoreSemaphore.Release(1)

			r.lock.Lock()
			needsContents := false
			var putLeases []TLease
			if err == nil {
				switch resultType := result.(type) {
				case object.UploadObjectComplete[TLease]:
					// Object exists. No need to
					// request its contents.
					r.finalizeObjectLocked(o, resultType, nil)
				case object.UploadObjectIncomplete[TLease]:
					// Object exists, but the leases of
					// one or more of its children need
					// to be renewed. Traverse into them
					// without involving the client.
					putLeases = r.traverseIntoChildrenLocked(o, resultType.Contents, resultType.WantOutgoingReferencesLeases)
				case object.UploadObjectMissing[TLease]:
					// Object does not exist. Request
					// that the client uploads it.
					needsContents = true
					r.markNeedsClientLocked(o)
				default:
					panic("unknown upload object result type")
				}
			} else {
				// Internal error.
				r.finalizeObjectLocked(o, object.UploadObjectComplete[TLease]{}, status.Convert(err).Proto())
			}

			if putLeases != nil {
				r.pendingObjects.StartWriting()
			}

			// If we're not going to request the object's
			// contents, we're not going to receive a
			// ProvideObjectContents message from the
			// client. This means we're free to request
			// other objects.
			if !needsContents {
				r.pendingObjects.ReleaseChildren(o.reference)
			}
			r.lock.Unlock()

			if putLeases != nil {
				r.putObject(o, nil, putLeases)
			}
			return nil
		})
	}
}

// traverseIntoChildrenLocked is called when an object is present in
// storage, but the leases of one or more of its children need to be
// renewed. The children are checked for existence without assigning
// reference indices to them. Once all of them have been finalized, the
// leases of the object are updated.
//
// If none of the children need to be waited upon, the leases that need
// to be provided to putObject() are returned.
func (r *dagReceiver[TLease]) traverseIntoChildrenLocked(o *objectState[TLease], contents *object.Contents, wantOutgoingReferencesLeases []int) []TLease {
	o.storedOutgoingReferences = contents.DetachOutgoingReferences()

	// Leases of children that are not traversed into are left
	// at the zero value, meaning the leases that are currently
	// stored are retained.
	leases := make([]TLease, o.reference.GetDegree())
	unfinalizedChildrenCount := 0
	childNeedsClient := false
	for _, i := range wantOutgoingReferencesLeases {
		oChild := r.getOrCreateTraversedObjectStateLocked(o.storedOutgoingReferences.GetOutgoingReference(i))
		if oChild.unfinalized == nil {
			// Child has already finished replicating.
			leases[i] = oChild.uploadResult.Lease
		} else {
			oChild.unfinalized.unfinalizedParents = append(
				oChild.unfinalized.unfinalizedParents,
				unfinalizedParent[TLease]{
					object: o,
					lease:  &leases[i],
				},
			)
			unfinalizedChildrenCount++
			if oChild.needsClient && oChild.finalizeObject == nil {
				childNeedsClient = true
			}
		}
	}

	if unfinalizedChildrenCount == 0 {
		o.storedOutgoingReferences = nil
		return leases
	}
	o.unfinalized.hasUnfinalizedChildren = &hasUnfinalizedChildrenState[TLease]{
		leases:                   leases,
		unfinalizedChildrenCount: unfinalizedChildrenCount,
	}
	if childNeedsClient {
		r.markNeedsClientLocked(o)
	}
	return nil
}

// finalizeObjectLocked is called when an object has finished
// replicating, or after an error occurred in the process.
func (r *dagReceiver[TLease]) finalizeObjectLocked(o *objectState[TLease], uploadResult object.UploadObjectComplete[TLease], status *statuspb.Status) {
	r.setRequestableLocked(o, false)
	unfinalized := o.unfinalized
	storedOutgoingReferences := o.storedOutgoingReferences
	o.unfinalized = nil
	o.storedOutgoingReferences = nil
	o.needsClient = false

	// Upon success, don't detach the object state immediately. This
	// allows us to hold on to the lease a bit longer. That way we
	// need to do fewer lookups against storage, and may send fewer
	// FinalizeObject messages back to the client.
	//
	// Objects that were reached by traversing into objects for the
	// purpose of renewing leases don't have a reference index, so
	// no FinalizeObject message needs to be sent. Detach these
	// immediately, so that traversing large DAGs doesn't cause
	// state to accumulate.
	hasFailure := status.GetCode() != 0
	if o.finalizeObject == nil {
		r.detachObjectState(o)
	} else {
		r.unfinalizedObjectCount--
		r.queueFinalizeObjectLocked(o, status)
		if hasFailure {
			r.detachObjectState(o)
		} else {
			o.uploadResult = uploadResult
		}
	}
	if hasFailure && storedOutgoingReferences != nil {
		r.finalizeChildrenNoLongerNeededLocked(storedOutgoingReferences)
	}

	for _, unfinalizedParent := range unfinalized.unfinalizedParents {
		// Propagate the lease of the object to the parents, so
		// that they can provide it to object.Uploader when
		// writing.
		*unfinalizedParent.lease = uploadResult.Lease
		oParent := unfinalizedParent.object
		if oParent.unfinalized == nil {
			// Parent was already finalized, due to the
			// client canceling its upload.
			continue
		}
		hasUnfinalizedChildren := oParent.unfinalized.hasUnfinalizedChildren

		// If an error occurred replicating an object, place any
		// parents in a dead state. This ensures that they don't
		// get written to storage.
		if hasFailure && !hasUnfinalizedChildren.hasChildFailures {
			hasUnfinalizedChildren.contents = nil
			hasUnfinalizedChildren.leases = nil
			hasUnfinalizedChildren.hasChildFailures = true
			r.detachObjectState(oParent)

			// This must be done after detaching the parent, as
			// failures of its children may propagate back to
			// parents of the parent.
			if oParent.storedOutgoingReferences != nil {
				r.finalizeChildrenNoLongerNeededLocked(oParent.storedOutgoingReferences)
			}
		}

		// If finalizing this object means that the parent
		// object is no longer waiting for any children to be
		// replicated, finalize the parent.
		hasUnfinalizedChildren.unfinalizedChildrenCount--
		if hasUnfinalizedChildren.unfinalizedChildrenCount == 0 {
			if oParent.needsClient {
				if oParent.finalizeObject != nil {
					// RequestObjectChildren has
					// been sent to the client, or
					// is queued for transmission.
					// Finalizing the parent must
					// be deferred until the client
					// has responded.
					continue
				}
				// The absent objects underneath the
				// parent have been provided by the
				// client as part of another (part of
				// the) DAG.
				oParent.needsClient = false
			}
			oParent.unfinalized.hasUnfinalizedChildren = nil
			r.finalizeParentLocked(oParent, hasUnfinalizedChildren)
		}
	}

	// If the object is the root of a DAG, write tags into TagStore
	// and send FinalizeTag messages back to the client.
	for _, tag := range unfinalized.tags {
		if hasFailure {
			r.queueFinalizeTagLocked(tag.rootReferenceIndex, statusRootUploadFailure, nil)
		} else {
			r.updateAndFinalizeTag(uploadResult, tag)
		}
	}

	r.pendingObjects.ReleaseParent(o.reference)
}

// finalizeParentLocked is called when an object is no longer waiting
// for any of its children to be finalized. It either finalizes the
// object with an error, or writes it to storage.
func (r *dagReceiver[TLease]) finalizeParentLocked(o *objectState[TLease], hasUnfinalizedChildren *hasUnfinalizedChildrenState[TLease]) {
	if hasUnfinalizedChildren.hasChildFailures {
		r.finalizeObjectLocked(o, object.UploadObjectComplete[TLease]{}, statusChildUploadFailure)
	} else {
		r.pendingObjects.StartWriting()
		r.lock.Unlock()
		r.putObject(o, hasUnfinalizedChildren.contents, hasUnfinalizedChildren.leases)
		r.lock.Lock()
	}
}

// updateAndFinalizeTag writes tags into TagStore and sends a
// FinalizeTag messages back to the client.
func (r *dagReceiver[TLease]) updateAndFinalizeTag(rootUploadResult object.UploadObjectComplete[TLease], rootTag *unfinalizedTagState) {
	r.group.Go(func() error {
		var err error
		var keptSignedValue *tag_pb.SignedValue
		renewalDue := rootUploadResult.RenewalDue
		if rootTag.signedValue.Value.KeepFirst {
			var kept tag.SignedValue
			kept, err = r.claimTag(rootUploadResult.Lease, rootTag)
			if err == nil {
				keptSignedValue = kept.ToProto()
				// The lease only applies to the claim
				// that was provided.
				renewalDue = renewalDue && kept.Equal(rootTag.signedValue)
			}
		} else {
			err = r.server.tagUpdater.UpdateTag(
				r.context,
				r.namespace,
				rootTag.key,
				rootTag.signedValue,
				rootUploadResult.Lease,
			)
		}
		if err == nil && renewalDue {
			r.server.leaseRenewalQueue.EnqueueLeaseRenewal(r.namespace, rootTag.key, rootTag.signedValue)
		}

		r.lock.Lock()
		r.queueFinalizeTagLocked(rootTag.rootReferenceIndex, status.Convert(err).Proto(), keptSignedValue)
		r.lock.Unlock()
		return nil
	})
}

// claimTag writes a claim into TagStore, returning the value that the
// tag holds afterwards.
//
// The tag is resolved first. If a claim is stored whose lease is about
// to expire, this renews its lease if its objects are still present.
// The stored claim is then not replaced as having expired. Only
// resolving renews leases, as storage shards can't check whether the
// objects of a claim are present.
//
// TODO: This costs one resolve per claim that is written. If storage
// shards reported that the stored claim is incomplete instead of
// deciding, the tag would only need to be resolved in that case.
func (r *dagReceiver[TLease]) claimTag(rootLease TLease, rootTag *unfinalizedTagState) (tag.SignedValue, error) {
	if _, _, _, err := r.server.tagResolver.ResolveTag(r.context, r.namespace, rootTag.key, nil); err != nil && status.Code(err) != codes.NotFound {
		var badSignedValue tag.SignedValue
		return badSignedValue, util.StatusWrap(err, "Failed to resolve claim that is stored")
	}
	return r.server.tagUpdater.ClaimTag(
		r.context,
		r.namespace,
		rootTag.key,
		rootTag.signedValue,
		rootLease,
	)
}

// putObject writes an object into object.Uploader, after all of its
// children have been written as well. The caller must have called
// pendingObjects.StartWriting().
func (r *dagReceiver[TLease]) putObject(o *objectState[TLease], contents *object.Contents, childrenLeases []TLease) {
	if err := util.AcquireSemaphore(r.context, r.server.objectStoreSemaphore, 1); err != nil {
		return
	}
	r.group.Go(func() error {
		result, err := r.server.objectUploader.UploadObject(
			r.context,
			r.namespace.WithLocalReference(o.reference),
			contents,
			childrenLeases,
			/* wantContentsIfIncomplete = */ false,
			/* renewLeases = */ false,
		)
		r.server.objectStoreSemaphore.Release(1)

		r.lock.Lock()
		r.pendingObjects.FinishWriting()
		if err == nil {
			switch resultType := result.(type) {
			case object.UploadObjectComplete[TLease]:
				// Successfully uploaded object.
				r.finalizeObjectLocked(o, resultType, nil)
			case object.UploadObjectIncomplete[TLease]:
				// Client took long to upload the
				// children of the object. This is fine.
				// It just means that the leases of the
				// DAG still need to be renewed.
				r.finalizeObjectLocked(o, object.UploadObjectComplete[TLease]{RenewalDue: true}, nil)
			case object.UploadObjectMissing[TLease]:
				// Leases of an object that is already
				// stored are updated without providing
				// its contents. The object may have
				// been removed in the meantime.
				r.finalizeObjectLocked(o, object.UploadObjectComplete[TLease]{}, statusObjectWentMissing)
			default:
				panic("unknown upload object result type")
			}
		} else {
			// Internal error.
			r.finalizeObjectLocked(o, object.UploadObjectComplete[TLease]{}, status.Convert(err).Proto())
		}
		r.lock.Unlock()
		return nil
	})
}

// processOutgoingMessages sends RequestObjectContents, FinalizeObject,
// and FinalizeTag messages to the client.
func (r *dagReceiver[TLease]) processOutgoingMessages() error {
	for {
		// Wait for one or more UploadDagsResponse messages be sent.
		r.lock.Lock()
		for r.firstFinalizedObject == nil && r.firstFinalizedTag == nil && r.firstRequestedObject == nil {
			if r.isDoneLocked() {
				r.pendingObjects.Wakeup()
				r.lock.Unlock()
				return nil
			}
			if err := r.outgoingMessagesWakeup.Wait(r.context, &r.lock); err != nil {
				return err
			}
		}

		// The order of preference in which we send messages is
		// chosen intentionally, so that resources are released
		// prior to acquiring them.
		if r.firstFinalizedObject != nil {
			// There are one or more objects that were
			// written to storage, or were already
			// determined to exist. Send a FinalizeObject
			// message to the client.
			o := r.firstFinalizedObject
			r.firstFinalizedObject = o.nextRequestedOrFinalizedObject
			if r.firstFinalizedObject == nil {
				r.lastFinalizedObject = &r.firstFinalizedObject
			}
			o.nextRequestedOrFinalizedObject = nil

			// Detach the existing FinalizeObject message.
			// This ensures that if we see this object being
			// referenced later on, we release those
			// reference indices as well by sending
			// additional FinalizeObject messages.
			finalizeObject := o.finalizeObject
			o.finalizeObject = nil
			if o.unfinalized == nil {
				r.detachObjectState(o)
			}

			// If this object is the root of a DAG for which
			// no tag was provided, this concludes the
			// transmission. Allow the transmission of
			// additional DAGs to be initiated.
			if r.unfinalizedDAGsCount < o.unfinalizedDAGsWithoutTagsCount {
				panic("invalid unfinalized DAGs count")
			}
			r.unfinalizedDAGsCount -= o.unfinalizedDAGsWithoutTagsCount
			r.lock.Unlock()

			udr := dag.UploadDagsResponse_builder{
				FinalizeObject: proto.ValueOrDefault(finalizeObject),
			}.Build()
			if err := r.stream.Send(udr); err != nil {
				return err
			}
		} else if r.firstFinalizedTag != nil {
			// There is a tag that has just been written to
			// storage. Send a FinalizeTag message to the
			// client.
			//
			// Make sure that this is only done after all
			// FinalizeObject are messages are sent, so that
			// the client only receives FinalizeTag after it
			// has purged all object state belonging to that
			// DAG.
			d := r.firstFinalizedTag
			r.firstFinalizedTag = d.nextFinalizedTag
			if r.firstFinalizedTag == nil {
				r.lastFinalizedTag = &r.firstFinalizedTag
			}
			d.nextFinalizedTag = nil

			if r.unfinalizedDAGsCount == 0 {
				panic("invalid unfinalized DAGs count")
			}
			r.unfinalizedDAGsCount--
			r.lock.Unlock()

			udr := dag.UploadDagsResponse_builder{
				FinalizeTag: &d.finalization,
			}.Build()
			if err := r.stream.Send(udr); err != nil {
				return err
			}
		} else {
			// There are one or more objects for which we've
			// determined they are absent. Send a
			// RequestObjectContents message to the client.
			o := r.firstRequestedObject
			r.firstRequestedObject = o.nextRequestedOrFinalizedObject
			if r.firstRequestedObject == nil {
				r.lastRequestedObject = &r.firstRequestedObject
			}
			if r.requestedObjectCount == 0 {
				panic("invalid requested object count")
			}
			r.requestedObjectCount--
			o.nextRequestedOrFinalizedObject = nil

			lowestReferenceIndex := o.finalizeObject.GetLowestReferenceIndex()
			r.requestedObjects[lowestReferenceIndex] = o
			ur := dag.UploadDagsResponse_RequestObjectContents_builder{
				LowestReferenceIndex: lowestReferenceIndex,
			}.Build()
			response := dag.UploadDagsResponse_builder{
				RequestObjectContents: proto.ValueOrDefault(ur),
			}.Build()
			if o.storedOutgoingReferences != nil {
				ur2 := dag.UploadDagsResponse_RequestObjectChildren_builder{
					LowestReferenceIndex: lowestReferenceIndex,
				}.Build()
				response = &dag.UploadDagsResponse{}
				response.SetRequestObjectChildren(proto.ValueOrDefault(ur2))
			}
			r.lock.Unlock()

			if err := r.stream.Send(response); err != nil {
				return err
			}
		}
	}
}
