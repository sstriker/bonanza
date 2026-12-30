package grpc_test

import (
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	object_grpc "bonanza.build/pkg/storage/object/grpc"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.uber.org/mock/gomock"
)

// sentOperations contains the operations of a message sent over an
// UploadObjects() stream, and the index of the first of them.
type sentOperations struct {
	operations          []*object_pb.UploadObjectsRequest_Operation
	firstOperationIndex uint64
}

// channelUploadObjectsClient is an UploadObjects() stream whose
// messages are exchanged through channels, so that tests can control
// when operations are sent and results are returned.
type channelUploadObjectsClient struct {
	grpc.ClientStream

	handshake          *object_pb.UploadObjectsRequest_Handshake
	handshakeErr       error
	nextOperationIndex uint64
	requests           chan sentOperations
	responses          chan *object_pb.UploadObjectsResponse
	err                error
	drainedOnce        sync.Once
	drained            chan struct{}
}

func newChannelUploadObjectsClient() *channelUploadObjectsClient {
	return &channelUploadObjectsClient{
		requests:  make(chan sentOperations),
		responses: make(chan *object_pb.UploadObjectsResponse),
		drained:   make(chan struct{}),
	}
}

func (s *channelUploadObjectsClient) Send(request *object_pb.UploadObjectsRequest) error {
	if s.handshake == nil {
		s.handshake = request.GetHandshake()
		if s.handshake == nil {
			panic("Initial message does not contain a handshake")
		}
		return s.handshakeErr
	}
	operations := request.GetPerformOperations().GetOperations()
	sent := sentOperations{
		operations:          operations,
		firstOperationIndex: s.nextOperationIndex,
	}
	s.nextOperationIndex += uint64(len(operations))
	s.requests <- sent
	return nil
}

func (s *channelUploadObjectsClient) Recv() (*object_pb.UploadObjectsResponse, error) {
	response, ok := <-s.responses
	if !ok {
		s.drainedOnce.Do(func() { close(s.drained) })
		return nil, s.err
	}
	return response, nil
}

// fail causes Recv() to return an error once all responses have been
// received.
func (s *channelUploadObjectsClient) fail(err error) {
	s.err = err
	close(s.responses)
}

// requireDrained requires that Recv() is called after the stream's
// context is canceled, and that it is called again after returning a
// response, until it returns an error.
func (s *channelUploadObjectsClient) requireDrained(t *testing.T, streamCtx context.Context) {
	select {
	case <-streamCtx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Stream was not canceled")
	}
	select {
	case s.responses <- &object_pb.UploadObjectsResponse{}:
	case <-time.After(10 * time.Second):
		t.Fatal("Recv() was not called after the stream was canceled")
	}
	s.fail(status.Error(codes.Canceled, "context canceled"))
	select {
	case <-s.drained:
	case <-time.After(10 * time.Second):
		t.Fatal("Recv() was not called until it returned an error")
	}
}

// expectUploadObjects lets the next call to UploadObjects() return
// a stream, and provides the context of the stream.
func expectUploadObjects(client *MockUploaderClient, stream *channelUploadObjectsClient) <-chan context.Context {
	streamCtx := make(chan context.Context, 1)
	client.EXPECT().UploadObjects(gomock.Any()).DoAndReturn(
		func(ctx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[object_pb.UploadObjectsRequest, object_pb.UploadObjectsResponse], error) {
			streamCtx <- ctx
			return stream, nil
		},
	)
	return streamCtx
}

// respond returns a result of type 'complete' for an operation.
func (s *channelUploadObjectsClient) respond(operationIndex uint64, lease byte) {
	s.responses <- object_pb.UploadObjectsResponse_builder{
		Results: []*object_pb.UploadObjectsResponse_Result{
			object_pb.UploadObjectsResponse_Result_builder{
				OperationIndex: operationIndex,
				Complete: object_pb.UploadObjectsResponse_Result_Complete_builder{
					Lease: []byte{lease},
				}.Build(),
			}.Build(),
		},
	}.Build()
}

func newTestReference(i int) object.GlobalReference {
	return object.MustNewSHA256V1GlobalReference("hello/world", fmt.Sprintf("%064x", i+1), 100, 0, 0, 0)
}

type uploadObjectOutcome struct {
	result object.UploadObjectResult[[]byte]
	err    error
}

// startUploadObject performs an existence check in the background.
func startUploadObject(ctx context.Context, uploader object.Uploader[object.GlobalReference, []byte], reference object.GlobalReference) <-chan uploadObjectOutcome {
	outcome := make(chan uploadObjectOutcome, 1)
	go func() {
		result, err := uploader.UploadObject(ctx, reference, nil, nil, false, false)
		outcome <- uploadObjectOutcome{result: result, err: err}
	}()
	return outcome
}

// waitForOperationCounts waits until the uploader has the provided
// number of queued and pending operations.
func waitForOperationCounts(t *testing.T, uploader object.Uploader[object.GlobalReference, []byte], queued, pending int) {
	require.Eventually(t, func() bool {
		q, p := object_grpc.GetUploaderOperationCounts(uploader)
		return q == queued && p == pending
	}, time.Minute, time.Millisecond)
}

func TestUploaderStream(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	t.Run("OutOfOrderResults", func(t *testing.T) {
		// Results may be returned in any order. A slow
		// operation should not delay the results of others.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		request1 := <-stream.requests
		require.Len(t, request1.operations, 1)
		require.Equal(t, uint64(0), request1.firstOperationIndex)
		outcome2 := startUploadObject(ctx, uploader, newTestReference(2))
		request2 := <-stream.requests
		require.Len(t, request2.operations, 1)
		require.Equal(t, uint64(1), request2.firstOperationIndex)

		stream.respond(1, 2)
		require.Equal(t, uploadObjectOutcome{result: object.UploadObjectComplete[[]byte]{Lease: []byte{2}}}, <-outcome2)
		stream.respond(0, 1)
		require.Equal(t, uploadObjectOutcome{result: object.UploadObjectComplete[[]byte]{Lease: []byte{1}}}, <-outcome1)
	})

	t.Run("Coalescing", func(t *testing.T) {
		// Operations that are issued while a message is being
		// sent should be combined into a single message.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		waitForOperationCounts(t, uploader, 0, 1)
		outcome2 := startUploadObject(ctx, uploader, newTestReference(2))
		outcome3 := startUploadObject(ctx, uploader, newTestReference(3))
		waitForOperationCounts(t, uploader, 2, 3)

		request1 := <-stream.requests
		require.Len(t, request1.operations, 1)
		request2 := <-stream.requests
		require.Len(t, request2.operations, 2)

		require.Equal(t, uint64(1), request2.firstOperationIndex)

		stream.respond(0, 1)
		stream.respond(1, 2)
		stream.respond(2, 3)
		for _, outcome := range []<-chan uploadObjectOutcome{outcome1, outcome2, outcome3} {
			o := <-outcome
			require.NoError(t, o.err)
			require.IsType(t, object.UploadObjectComplete[[]byte]{}, o.result)
		}
	})

	t.Run("CanceledWhileQueued", func(t *testing.T) {
		// Operations whose callers are no longer waiting by the
		// time they are sent should be discarded.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		waitForOperationCounts(t, uploader, 0, 1)
		ctx2, cancel2 := context.WithCancel(ctx)
		outcome2 := startUploadObject(ctx2, uploader, newTestReference(2))
		waitForOperationCounts(t, uploader, 1, 2)
		cancel2()
		o := <-outcome2
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), o.err)

		request1 := <-stream.requests
		require.Len(t, request1.operations, 1)
		stream.respond(0, 1)
		require.NoError(t, (<-outcome1).err)

		// The discarded operation was not assigned an index.
		outcome3 := startUploadObject(ctx, uploader, newTestReference(3))
		request3 := <-stream.requests
		require.Equal(t, newTestReference(3).GetRawReference(), request3.operations[0].GetReference())
		require.Len(t, request3.operations, 1)
		require.Equal(t, uint64(1), request3.firstOperationIndex)
		stream.respond(1, 3)
		require.NoError(t, (<-outcome3).err)
	})

	t.Run("StreamFailure", func(t *testing.T) {
		// If the stream fails, all pending operations should
		// fail. Subsequent operations should use a new stream.
		client := NewMockUploaderClient(ctrl)
		stream1 := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream1, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		<-stream1.requests
		stream1.fail(status.Error(codes.Unavailable, "Server offline"))
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Stream of operations failed: Server offline"), (<-outcome1).err)

		stream2 := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream2, nil)
		// Operation indices of the new stream start at zero.
		outcome2 := startUploadObject(ctx, uploader, newTestReference(2))
		request2 := <-stream2.requests
		require.Equal(t, uint64(0), request2.firstOperationIndex)
		stream2.respond(0, 2)
		require.NoError(t, (<-outcome2).err)
	})

	t.Run("ServerClosedStream", func(t *testing.T) {
		// If the server ends the stream, pending operations
		// should fail.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome := startUploadObject(ctx, uploader, newTestReference(1))
		<-stream.requests
		stream.fail(io.EOF)
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Stream of operations failed: Server closed the stream"), (<-outcome).err)
	})

	t.Run("UnknownOperationIndex", func(t *testing.T) {
		// If the server returns a result for an operation that
		// is not pending, the stream is canceled and all
		// pending operations fail. Recv() must still be called
		// until it returns an error, as resources associated
		// with the stream are otherwise not released.
		client := NewMockUploaderClient(ctrl)
		stream1 := newChannelUploadObjectsClient()
		streamCtx1 := expectUploadObjects(client, stream1)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		<-stream1.requests
		stream1.respond(1, 1)
		streamCtx := <-streamCtx1
		select {
		case <-streamCtx.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("Stream was not canceled")
		}

		// Operations issued while the stream is being torn
		// down should use a new stream.
		stream2 := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream2, nil)
		outcome2 := startUploadObject(ctx, uploader, newTestReference(2))
		request2 := <-stream2.requests
		require.Equal(t, uint64(0), request2.firstOperationIndex)

		stream1.requireDrained(t, streamCtx)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Stream of operations failed: Server returned a result for operation with index 1, which is not pending"), (<-outcome1).err)
		stream2.respond(0, 2)
		require.NoError(t, (<-outcome2).err)
	})

	t.Run("HandshakeFailure", func(t *testing.T) {
		// If sending the handshake fails, the stream is
		// canceled and operations fail. Recv() must still be
		// called until it returns an error.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		stream.handshakeErr = status.Error(codes.Internal, "Failed to marshal message")
		streamCtx := expectUploadObjects(client, stream)
		uploader := object_grpc.NewUploader(client, nil)

		outcome := startUploadObject(ctx, uploader, newTestReference(1))
		stream.requireDrained(t, <-streamCtx)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Stream of operations failed: Failed to marshal message"), (<-outcome).err)
	})

	t.Run("HandshakeEOF", func(t *testing.T) {
		// If the server closes the stream before the handshake
		// is sent, the reason is returned by Recv().
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		stream.handshakeErr = io.EOF
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome := startUploadObject(ctx, uploader, newTestReference(1))
		stream.fail(status.Error(codes.Unavailable, "Server offline"))
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Stream of operations failed: Server offline"), (<-outcome).err)
	})

	t.Run("SlowStreamCreation", func(t *testing.T) {
		// Creating the stream blocks, e.g. because the
		// connection to the server is still being established.
		// Callers must still respect their own deadlines, as
		// opposed to waiting for the stream indefinitely, or
		// for the lock held by the caller creating it.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		allowStreamCreation := make(chan struct{})
		var allowOnce sync.Once
		allow := func() { allowOnce.Do(func() { close(allowStreamCreation) }) }
		defer allow()
		client.EXPECT().UploadObjects(gomock.Any()).DoAndReturn(
			func(ctx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[object_pb.UploadObjectsRequest, object_pb.UploadObjectsResponse], error) {
				<-allowStreamCreation
				return stream, nil
			},
		).Times(1)
		uploader := object_grpc.NewUploader(client, nil)

		const callersCount = 3
		outcomes := make([]<-chan uploadObjectOutcome, 0, callersCount)
		for i := range callersCount {
			operationCtx, cancelOperation := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancelOperation()
			outcomes = append(outcomes, startUploadObject(operationCtx, uploader, newTestReference(i)))
		}
		for _, outcome := range outcomes {
			select {
			case o := <-outcome:
				require.Equal(t, codes.DeadlineExceeded, status.Code(o.err))
			case <-time.After(10 * time.Second):
				t.Fatal("Caller did not respect its deadline while the stream was being created")
			}
		}

		// Once the stream has been created, it is used by
		// subsequent operations.
		allow()
		outcome := startUploadObject(ctx, uploader, newTestReference(callersCount))
		request := <-stream.requests
		require.Len(t, request.operations, 1)
		stream.respond(0, 1)
		require.Equal(t, uploadObjectOutcome{result: object.UploadObjectComplete[[]byte]{Lease: []byte{1}}}, <-outcome)
	})

	t.Run("StreamPerNamespace", func(t *testing.T) {
		// All operations sent over a stream apply to the
		// namespace provided in the handshake. Operations
		// against different namespaces should thus use
		// different streams.
		client := NewMockUploaderClient(ctrl)
		stream1 := newChannelUploadObjectsClient()
		stream2 := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream1, nil)
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream2, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		request1 := <-stream1.requests
		outcome2 := startUploadObject(ctx, uploader, object.MustNewSHA256V1GlobalReference("other", fmt.Sprintf("%064x", 2), 100, 0, 0, 0))
		request2 := <-stream2.requests
		require.Equal(t, "hello/world", stream1.handshake.GetNamespace().GetInstanceName())
		require.Equal(t, "other", stream2.handshake.GetNamespace().GetInstanceName())
		require.Len(t, request1.operations, 1)
		require.Equal(t, uint64(0), request1.firstOperationIndex)
		require.Len(t, request2.operations, 1)
		require.Equal(t, uint64(0), request2.firstOperationIndex)

		stream2.respond(0, 2)
		require.Equal(t, uploadObjectOutcome{result: object.UploadObjectComplete[[]byte]{Lease: []byte{2}}}, <-outcome2)
		stream1.respond(0, 1)
		require.Equal(t, uploadObjectOutcome{result: object.UploadObjectComplete[[]byte]{Lease: []byte{1}}}, <-outcome1)

		// Subsequent operations reuse the existing streams.
		outcome3 := startUploadObject(ctx, uploader, newTestReference(3))
		request3 := <-stream1.requests
		require.Equal(t, uint64(1), request3.firstOperationIndex)
		stream1.respond(1, 3)
		require.Equal(t, uploadObjectOutcome{result: object.UploadObjectComplete[[]byte]{Lease: []byte{3}}}, <-outcome3)
	})
}
