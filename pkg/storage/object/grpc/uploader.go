package grpc

import (
	"context"
	"io"
	"runtime"
	"sync"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type uploader struct {
	client                       object_pb.UploaderClient
	leaseValidationContextSource object.LeaseValidationContextSource

	lock    sync.Mutex
	streams map[object.Namespace]*uploadObjectsStream
}

// NewUploader creates an object uploader that forwards requests to
// store objects to a storage shard using gRPC. This is used by storage
// frontends.
//
// All operations of a given namespace are sent over a single
// UploadObjects() stream, which is created when needed. Operations are
// sent as soon as possible.
// Operations that are issued while previous ones are being sent are
// combined into a single message.
//
// Lease validation contexts obtained from leaseValidationContextSource
// are attached to all requests. These allow storage shards to validate
// leases of objects against the watermark of the cluster they are part
// of.
//
// TODO: Streams are only ended when they fail. Storage shards that
// are configured to stop gracefully thus keep waiting for them, until
// they are terminated forcefully.
func NewUploader(client object_pb.UploaderClient, leaseValidationContextSource object.LeaseValidationContextSource) object.Uploader[object.GlobalReference, []byte] {
	return &uploader{
		client:                       client,
		leaseValidationContextSource: leaseValidationContextSource,
		streams:                      map[object.Namespace]*uploadObjectsStream{},
	}
}

func (u *uploader) UploadObject(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases [][]byte, wantContentsIfIncomplete, renewLeases bool) (object.UploadObjectResult[[]byte], error) {
	operation := object_pb.UploadObjectsRequest_Operation_builder{
		Reference: reference.GetRawReference(),
	}.Build()
	// TODO: Perform multiple operations if the combined size of all
	// leases exceeds gRPC's maximum message size.
	operation.SetOutgoingReferencesLeases(childrenLeases)
	operation.SetWantContentsIfIncomplete(wantContentsIfIncomplete)
	operation.SetRenewLeases(renewLeases)
	if contents != nil {
		if x := contents.GetFullData(); x != nil {
			operation.SetContents(x)
		} else {
			operation.SetContents(nil)
		}
	}

	result, err := object.CallWithLeaseValidationContext(
		ctx,
		u.leaseValidationContextSource,
		func(leaseValidationContext *object_pb.LeaseValidationContext) (*object_pb.UploadObjectsResponse_Result, error) {
			return u.performOperation(ctx, reference, operation, leaseValidationContext)
		},
	)
	if err != nil {
		return nil, err
	}

	switch result.WhichType() {
	case object_pb.UploadObjectsResponse_Result_Complete_case:
		lease := result.GetComplete().GetLease()
		if len(lease) == 0 {
			return nil, status.Error(codes.Internal, "Server returned an empty lease for a complete object")
		}
		return object.UploadObjectComplete[[]byte]{
			Lease:      lease,
			RenewalDue: result.GetComplete().GetRenewalDue(),
		}, nil
	case object_pb.UploadObjectsResponse_Result_Incomplete_case:
		var incomplete object.UploadObjectIncomplete[[]byte]
		if contents := result.GetIncomplete().GetContents(); wantContentsIfIncomplete {
			incomplete.Contents, err = object.NewContentsFromFullData(reference.LocalReference, contents)
			if err != nil {
				return nil, util.StatusWrapWithCode(err, codes.Internal, "Server returned invalid object contents")
			}
		} else {
			if contents != nil {
				return nil, status.Error(codes.Internal, "Server returned object contents, even though the client did not requested them")
			}
		}

		wantLeases := result.GetIncomplete().GetWantOutgoingReferencesLeases()
		if len(wantLeases) == 0 {
			return nil, status.Error(codes.Internal, "Server returned an empty list of outgoing references for which leases are expired")
		}
		for i := 1; i < len(wantLeases); i++ {
			if wantLeases[i-1] >= wantLeases[i] {
				return nil, status.Error(codes.Internal, "Server returned list of outgoing references for which leases are expired that is not properly sorted")
			}
		}
		if degree := uint32(reference.GetDegree()); wantLeases[len(wantLeases)-1] >= degree {
			return nil, status.Error(codes.Internal, "List of outgoing references for which leases are expired contains indices that exceed the object's degree")
		}
		incomplete.WantOutgoingReferencesLeases = make([]int, 0, len(wantLeases))
		for _, lease := range wantLeases {
			incomplete.WantOutgoingReferencesLeases = append(incomplete.WantOutgoingReferencesLeases, int(lease))
		}
		return incomplete, nil
	case object_pb.UploadObjectsResponse_Result_Missing_case:
		if contents != nil {
			return nil, status.Error(codes.Internal, "Server reported the object as missing, even though contents were provided")
		}
		return object.UploadObjectMissing[[]byte]{}, nil
	default:
		return nil, status.Error(codes.Internal, "Server returned a result of an unknown type")
	}
}

// performOperation sends a single operation over the UploadObjects()
// stream, and waits for its result. Results containing an error are
// converted to an error, so that CallWithLeaseValidationContext() can
// retry operations rejected due to an incarnation mismatch.
func (u *uploader) performOperation(ctx context.Context, reference object.GlobalReference, operation *object_pb.UploadObjectsRequest_Operation, leaseValidationContext *object_pb.LeaseValidationContext) (*object_pb.UploadObjectsResponse_Result, error) {
	p := &pendingOperation{
		ctx:                    ctx,
		reference:              reference,
		operation:              operation,
		leaseValidationContext: leaseValidationContext,
		done:                   make(chan struct{}),
	}

	// Queue the operation on the namespace's stream, creating the
	// stream if none exists. The operation is assigned an index once
	// it is sent, as indices are assigned in the order in which
	// operations are sent.
	namespace := reference.GetNamespace()
	u.lock.Lock()
	s, ok := u.streams[namespace]
	if !ok {
		s = &uploadObjectsStream{
			uploader:  u,
			namespace: namespace,
			wakeup:    make(chan struct{}, 1),
			pending:   map[uint64]*pendingOperation{},
		}
		u.streams[namespace] = s
		go s.run()
	}
	s.queue = append(s.queue, p)
	if len(s.queue) == 1 {
		// The sender only waits for a wakeup if the queue is
		// empty.
		select {
		case s.wakeup <- struct{}{}:
		default:
		}
	}
	u.lock.Unlock()

	select {
	case <-p.done:
		if p.err != nil {
			return nil, p.err
		}
		if p.result.WhichType() == object_pb.UploadObjectsResponse_Result_Error_case {
			err := status.ErrorProto(p.result.GetError())
			if status.Code(err) == codes.OK {
				return nil, status.Error(codes.Internal, "Server returned an error result without an error code")
			}
			return nil, err
		}
		return p.result, nil
	case <-ctx.Done():
		// The operation is discarded if it is still queued.
		// Release its contents, as the queue may grow while the
		// stream is being created. If the operation has already
		// been sent, this is harmless, as operations are
		// idempotent.
		u.lock.Lock()
		p.operation = nil
		u.lock.Unlock()
		return nil, util.StatusFromContext(ctx)
	}
}

// pendingOperation is an operation that has been queued for
// transmission over an UploadObjects() stream, and for which no result
// has been received yet.
type pendingOperation struct {
	ctx                    context.Context
	reference              object.GlobalReference
	leaseValidationContext *object_pb.LeaseValidationContext

	// Protected by the uploader's lock. Cleared once the caller is
	// no longer waiting.
	operation *object_pb.UploadObjectsRequest_Operation

	done   chan struct{}
	result *object_pb.UploadObjectsResponse_Result
	err    error
}

// uploadObjectsStream is the state of an UploadObjects() stream that
// is used by an uploader. Fields other than uploader, namespace and
// wakeup are protected by the uploader's lock.
type uploadObjectsStream struct {
	uploader  *uploader
	namespace object.Namespace
	wakeup    chan struct{}

	// Operations that have been sent, and for which no result has
	// been received yet, keyed by operation index.
	pending            map[uint64]*pendingOperation
	nextOperationIndex uint64

	// Operations that have not been sent yet.
	queue []*pendingOperation
}

// run creates the UploadObjects() stream, sends the handshake, and
// sends operations and receives their results until the stream fails.
// All operations that are queued or pending then fail.
//
// The stream is created in the background, so that callers respect
// their own deadlines while a connection is being established, and so
// that the uploader's lock is not held in the meantime. It uses a
// context that is independent of the callers, as it is shared by all
// operations.
//
// Whichever goroutine first observes that the stream fails detaches
// it, so that subsequent operations use a new stream instead of being
// queued on one that is being torn down.
func (s *uploadObjectsStream) run() {
	err := program.RunLocal(context.Background(), func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		client, err := s.uploader.client.UploadObjects(ctx)
		if err != nil {
			s.detach()
			return err
		}

		// Always call Recv() after we're done to ensure
		// resources associated with the stream are cleaned up.
		// This runs after the context is canceled, and after the
		// goroutines sending operations and receiving results
		// have returned.
		dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			<-ctx.Done()
			for {
				if _, err := client.Recv(); err != nil {
					return nil
				}
			}
		})

		if err := client.Send(object_pb.UploadObjectsRequest_builder{
			Handshake: object_pb.UploadObjectsRequest_Handshake_builder{
				Namespace: s.namespace.ToProto(),
			}.Build(),
		}.Build()); err != nil {
			s.detach()
			if err == io.EOF {
				// The reason of the failure is returned by
				// Recv().
				if _, err := client.Recv(); err != nil && err != io.EOF {
					return err
				}
				return status.Error(codes.Unavailable, "Server closed the stream")
			}
			return err
		}

		siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			return s.sendOperations(ctx, client)
		})
		siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			err := s.receiveResults(client)
			s.detach()
			return err
		})
		return nil
	})

	err = util.StatusWrap(err, "Stream of operations failed")
	u := s.uploader
	u.lock.Lock()
	for _, p := range s.pending {
		p.err = err
		close(p.done)
	}
	for _, p := range s.queue {
		p.err = err
		close(p.done)
	}
	s.pending = nil
	s.queue = nil
	u.lock.Unlock()
}

// sendOperations sends messages containing queued operations, until
// the context is canceled or sending fails.
func (s *uploadObjectsStream) sendOperations(ctx context.Context, client grpc.BidiStreamingClient[object_pb.UploadObjectsRequest, object_pb.UploadObjectsResponse]) error {
	u := s.uploader
	for {
		select {
		case <-s.wakeup:
		case <-ctx.Done():
			return nil
		}

		for {
			// Let goroutines that are about to queue
			// operations do so first, so that they are sent
			// in the same message.
			runtime.Gosched()

			// Combine queued operations that use the same
			// lease validation context into a single
			// message. Objects of the maximum size are
			// guaranteed to fit in a message, so keep
			// messages below that size, unless they consist
			// of a single operation.
			u.lock.Lock()
			var leaseValidationContext *object_pb.LeaseValidationContext
			var operations []*object_pb.UploadObjectsRequest_Operation
			sizeBytes := 0
			for len(s.queue) > 0 {
				p := s.queue[0]
				if p.ctx.Err() != nil {
					// Caller is no longer waiting.
					s.queue = s.queue[1:]
					continue
				}
				operationSizeBytes := proto.Size(p.operation)
				if len(operations) > 0 && (p.leaseValidationContext != leaseValidationContext ||
					sizeBytes+operationSizeBytes > p.reference.GetReferenceFormat().GetMaximumObjectSizeBytes()) {
					break
				}
				s.queue = s.queue[1:]
				s.pending[s.nextOperationIndex] = p
				s.nextOperationIndex++
				leaseValidationContext = p.leaseValidationContext
				operations = append(operations, p.operation)
				sizeBytes += operationSizeBytes
			}
			if len(s.queue) == 0 {
				// Release the memory of the backing array.
				s.queue = nil
			}
			u.lock.Unlock()
			if len(operations) == 0 {
				break
			}

			// The message is sent before indices are
			// assigned to operations of the next message, so
			// that the server assigns the same indices.
			if err := client.Send(object_pb.UploadObjectsRequest_builder{
				PerformOperations: object_pb.UploadObjectsRequest_PerformOperations_builder{
					LeaseValidationContext: leaseValidationContext,
					Operations:             operations,
				}.Build(),
			}.Build()); err != nil {
				s.detach()
				if err == io.EOF {
					// The reason of the failure is
					// returned by Recv().
					return nil
				}
				return err
			}
		}
	}
}

// receiveResults receives results of operations from the stream, until
// the stream fails or the server returns an invalid result.
func (s *uploadObjectsStream) receiveResults(client grpc.BidiStreamingClient[object_pb.UploadObjectsRequest, object_pb.UploadObjectsResponse]) error {
	u := s.uploader
	for {
		response, err := client.Recv()
		if err != nil {
			if err == io.EOF {
				return status.Error(codes.Unavailable, "Server closed the stream")
			}
			return err
		}

		u.lock.Lock()
		for _, result := range response.GetResults() {
			operationIndex := result.GetOperationIndex()
			p, ok := s.pending[operationIndex]
			if !ok {
				u.lock.Unlock()
				return status.Errorf(codes.Internal, "Server returned a result for operation with index %d, which is not pending", operationIndex)
			}
			delete(s.pending, operationIndex)
			p.result = result
			close(p.done)
		}
		u.lock.Unlock()
	}
}

// detach ensures that no further operations are queued on the stream.
// Subsequent operations cause a new stream to be created.
func (s *uploadObjectsStream) detach() {
	u := s.uploader
	u.lock.Lock()
	if u.streams[s.namespace] == s {
		delete(u.streams, s.namespace)
	}
	u.lock.Unlock()
}
