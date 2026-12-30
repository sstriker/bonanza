package object

import (
	"context"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"bonanza.build/pkg/proto/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type uploaderServer struct {
	uploader             Uploader[GlobalReference, []byte]
	clusterWatermark     *Watermark
	getWatermark         func() (time.Time, time.Time)
	objectStoreSemaphore *semaphore.Weighted
}

// NewUploaderServer creates a gRPC server object for exposing an
// Uploader. This is used by storage shards to make objects contained
// in their object store accessible to storage frontends.
//
// Requests are required to contain a lease validation context, which
// is processed by clusterWatermark. getWatermark is used to report the
// watermark of the storage shard to storage frontends, together with
// the current time.
//
// Every operation received through UploadObjects() holds a unit of
// objectStoreSemaphore from the moment it is received, until its result
// has been sent. The semaphore is shared by all streams, and may also
// be shared with other users of the object store. The uploader may
// temporarily release the unit while it is waiting, so that other
// operations can be performed in the meantime.
func NewUploaderServer(uploader Uploader[GlobalReference, []byte], clusterWatermark *Watermark, getWatermark func() (watermark, now time.Time), objectStoreSemaphore *semaphore.Weighted) object.UploaderServer {
	return &uploaderServer{
		uploader:             uploader,
		clusterWatermark:     clusterWatermark,
		getWatermark:         getWatermark,
		objectStoreSemaphore: objectStoreSemaphore,
	}
}

func (s *uploaderServer) UploadObjects(stream grpc.BidiStreamingServer[object.UploadObjectsRequest, object.UploadObjectsResponse]) error {
	// The first message is a handshake, providing the namespace to
	// which all operations apply.
	request, err := stream.Recv()
	if err != nil {
		if err == io.EOF {
			return status.Error(codes.InvalidArgument, "Did not receive initial message from client")
		}
		return err
	}
	handshake := request.GetHandshake()
	if handshake == nil {
		return status.Error(codes.InvalidArgument, "Initial message from client did not contain a handshake")
	}
	namespace, err := NewNamespace(handshake.GetNamespace())
	if err != nil {
		return util.StatusWrap(err, "Invalid namespace")
	}

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	results := uploadObjectsResults{
		wakeup: make(chan struct{}, 1),
		slots:  s.objectStoreSemaphore,
	}
	sendErr := make(chan error, 1)
	go func() { sendErr <- results.sendAll(ctx, cancel, stream) }()

	var workersWait sync.WaitGroup
	receiveErr := s.receiveOperations(ctx, stream, namespace, &results, &workersWait)
	if receiveErr != nil {
		cancel()
	}
	workersWait.Wait()
	results.close()
	err = <-sendErr
	if receiveErr != nil {
		return receiveErr
	}
	return err
}

// receiveOperations receives operations from an UploadObjects() stream
// and hands them to a pool of workers, until the client closes its side
// of the stream. Workers are started on demand and are kept until the
// stream ends, so that operations don't each pay for creating a
// goroutine and growing its stack.
//
// Every operation holds a slot from the moment it is received until
// its result has been sent. If all slots are taken, no further messages
// are read from the stream, causing gRPC's flow control to make the
// client wait. Counting results that have not been sent ensures that a
// client that does not read results can't make the server buffer them
// without bound.
//
// A worker is only started if the stream holds more slots than there
// are workers. As every operation that is being performed counts as
// holding a slot, even if the uploader temporarily released it, this
// guarantees that an existing worker will pick up the operation
// otherwise. The number of workers of a stream is thus bounded by the
// capacity of the semaphore, plus the number of slots that are
// temporarily released.
func (s *uploaderServer) receiveOperations(ctx context.Context, stream grpc.BidiStreamingServer[object.UploadObjectsRequest, object.UploadObjectsResponse], namespace Namespace, results *uploadObjectsResults, workersWait *sync.WaitGroup) error {
	operations := make(chan indexedOperation)
	defer close(operations)
	var workersCount int64
	var nextOperationIndex uint64
	for {
		request, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		performOperations := request.GetPerformOperations()
		if performOperations == nil {
			return status.Error(codes.InvalidArgument, "Client sent a message that does not contain operations")
		}

		if err := s.clusterWatermark.ProcessLeaseValidationContext(performOperations.GetLeaseValidationContext()); err != nil {
			errorStatus := status.Convert(util.StatusWrap(err, "Invalid lease validation context")).Proto()
			for range performOperations.GetOperations() {
				if err := results.acquireSlot(ctx); err != nil {
					return err
				}
				results.add(object.UploadObjectsResponse_Result_builder{
					OperationIndex: nextOperationIndex,
					Error:          errorStatus,
				}.Build())
				nextOperationIndex++
			}
			continue
		}

		for _, operation := range performOperations.GetOperations() {
			if err := results.acquireSlot(ctx); err != nil {
				return err
			}
			o := indexedOperation{
				index:     nextOperationIndex,
				operation: operation,
			}
			nextOperationIndex++

			// Hand the operation to an idle worker, or start a
			// new one if the limit has not been reached yet.
			select {
			case operations <- o:
				continue
			default:
			}
			if workersCount < results.getSlotsHeld() {
				workersCount++
				workersWait.Add(1)
				go func() {
					results.add(s.uploadObject(ctx, namespace, o))
					for o := range operations {
						results.add(s.uploadObject(ctx, namespace, o))
					}
					workersWait.Done()
				}()
				continue
			}
			select {
			case operations <- o:
			case <-ctx.Done():
				results.slots.Release(1)
				return util.StatusFromContext(ctx)
			}
		}
	}
}

// indexedOperation is an operation received through UploadObjects(),
// together with the index that was implicitly assigned to it.
type indexedOperation struct {
	index     uint64
	operation *object.UploadObjectsRequest_Operation
}

// uploadObject performs a single operation received through
// UploadObjects(), after the lease validation context has been
// processed.
func (s *uploaderServer) uploadObject(ctx context.Context, namespace Namespace, o indexedOperation) *object.UploadObjectsResponse_Result {
	result, err := s.getUploadObjectResult(ctx, namespace, o.operation)
	if err != nil {
		result = &object.UploadObjectsResponse_Result{}
		result.SetError(status.Convert(err).Proto())
	}
	result.SetOperationIndex(o.index)
	return result
}

func (s *uploaderServer) getUploadObjectResult(ctx context.Context, namespace Namespace, operation *object.UploadObjectsRequest_Operation) (*object.UploadObjectsResponse_Result, error) {
	reference, err := namespace.NewGlobalReference(operation.GetReference())
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid reference")
	}
	var contents *Contents
	if data := operation.GetContents(); len(data) > 0 {
		contents, err = NewContentsFromFullData(reference.LocalReference, data)
		if err != nil {
			return nil, util.StatusWrap(err, "Invalid object contents")
		}
	}

	degree := reference.GetDegree()
	if l := len(operation.GetOutgoingReferencesLeases()); l != 0 && l != degree {
		return nil, status.Errorf(codes.InvalidArgument, "Client provided %d leases, even though the object has a degree of %d", l, degree)
	}

	if operation.GetWantContentsIfIncomplete() {
		if contents != nil {
			return nil, status.Error(codes.InvalidArgument, "Client requested the object's contents, even though it is already in possession of them")
		}
		if degree == 0 {
			return nil, status.Error(codes.InvalidArgument, "Client requested the object's contents, even though the object does not have any outgoing references")
		}
	}

	result, err := s.uploader.UploadObject(
		ctx,
		reference,
		contents,
		operation.GetOutgoingReferencesLeases(),
		operation.GetWantContentsIfIncomplete(),
		operation.GetRenewLeases(),
	)
	if err != nil {
		return nil, err
	}

	response := &object.UploadObjectsResponse_Result{}
	switch resultData := result.(type) {
	case UploadObjectComplete[[]byte]:
		response.SetComplete(object.UploadObjectsResponse_Result_Complete_builder{
			Lease:      resultData.Lease,
			RenewalDue: resultData.RenewalDue,
		}.Build())
	case UploadObjectIncomplete[[]byte]:
		var contents []byte
		if resultData.Contents != nil {
			contents = resultData.Contents.GetFullData()
		}
		wantLeases := make([]uint32, 0, len(resultData.WantOutgoingReferencesLeases))
		for _, lease := range resultData.WantOutgoingReferencesLeases {
			wantLeases = append(wantLeases, uint32(lease))
		}
		response.SetIncomplete(object.UploadObjectsResponse_Result_Incomplete_builder{
			Contents:                     contents,
			WantOutgoingReferencesLeases: wantLeases,
		}.Build())
	case UploadObjectMissing[[]byte]:
		response.SetMissing(&emptypb.Empty{})
	default:
		panic("unexpected upload object result")
	}
	return response, nil
}

// uploadObjectsResults holds the results of operations received
// through UploadObjects() that have completed, but have not been sent
// to the client yet.
type uploadObjectsResults struct {
	lock    sync.Mutex
	results []*object.UploadObjectsResponse_Result
	closed  bool
	wakeup  chan struct{}

	// Slots shared by all streams. Every operation holds a slot from
	// the moment it is received, until its result has been sent or
	// discarded, except while the uploader has temporarily released
	// it. slotsAcquired is only accessed by the goroutine receiving
	// operations, while slotsReleased is only modified by the
	// goroutine sending results.
	slots         *semaphore.Weighted
	slotsAcquired int64
	slotsReleased atomic.Int64
}

// acquireSlot waits until a slot of the semaphore shared by all
// streams is available, and acquires it.
func (r *uploadObjectsResults) acquireSlot(ctx context.Context) error {
	if err := util.AcquireSemaphore(ctx, r.slots, 1); err != nil {
		return err
	}
	r.slotsAcquired++
	return nil
}

// getSlotsHeld returns the number of slots held by the stream, including
// ones that are temporarily released by the uploader. It may only be
// called by the goroutine receiving operations. The value may be lower
// than the actual number of slots held, but never higher, as slots are
// counted as released before they are actually released.
func (r *uploadObjectsResults) getSlotsHeld() int64 {
	return r.slotsAcquired - r.slotsReleased.Load()
}

func (r *uploadObjectsResults) add(result *object.UploadObjectsResponse_Result) {
	r.lock.Lock()
	r.results = append(r.results, result)
	r.lock.Unlock()
	r.wake()
}

// close indicates that no further results will be added.
func (r *uploadObjectsResults) close() {
	r.lock.Lock()
	r.closed = true
	r.lock.Unlock()
	r.wake()
}

func (r *uploadObjectsResults) wake() {
	select {
	case r.wakeup <- struct{}{}:
	default:
	}
}

// sendAll sends results to the client as they are added, until
// close() is called. Results that are added while previous ones are
// being sent are combined into a single message.
//
// If the stream fails, the remaining operations are canceled, and their
// results are discarded. Slots are still released, as operations that
// temporarily released theirs need to obtain one to complete.
func (r *uploadObjectsResults) sendAll(ctx context.Context, cancel context.CancelFunc, stream grpc.BidiStreamingServer[object.UploadObjectsRequest, object.UploadObjectsResponse]) error {
	var err error
	for {
		<-r.wakeup

		// Let workers that are about to complete operations add
		// their results first, so that they are sent in the same
		// message.
		runtime.Gosched()

		r.lock.Lock()
		results, closed := r.results, r.closed
		r.results = nil
		r.lock.Unlock()

		for len(results) > 0 {
			// Objects of the maximum size are guaranteed to fit
			// in a message, so keep messages below that size,
			// unless they consist of a single result.
			count, sizeBytes := 1, proto.Size(results[0])
			for count < len(results) {
				resultSizeBytes := proto.Size(results[count])
				if sizeBytes+resultSizeBytes > maximumObjectSizeBytes {
					break
				}
				sizeBytes += resultSizeBytes
				count++
			}
			if err == nil && ctx.Err() != nil {
				err = util.StatusFromContext(ctx)
			}
			if err == nil {
				if err = stream.Send(object.UploadObjectsResponse_builder{
					Results: results[:count],
				}.Build()); err != nil {
					cancel()
				}
			}
			r.slotsReleased.Add(int64(count))
			r.slots.Release(int64(count))
			results = results[count:]
		}
		if closed {
			return err
		}
	}
}

func (s *uploaderServer) GetWatermark(ctx context.Context, request *emptypb.Empty) (*object.GetWatermarkResponse, error) {
	watermark, obtainedAt := s.getWatermark()
	response := object.Watermark_builder{
		ObtainedAt: timestamppb.New(obtainedAt),
	}.Build()
	if !watermark.IsZero() {
		response.SetWatermark(timestamppb.New(watermark))
	}
	return object.GetWatermarkResponse_builder{
		Watermark:   response,
		Incarnation: s.clusterWatermark.GetIncarnation(),
	}.Build(), nil
}
