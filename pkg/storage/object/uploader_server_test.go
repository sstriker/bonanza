package object_test

import (
	"context"
	"io"
	"sort"
	"sync"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.uber.org/mock/gomock"
)

// fakeUploadObjectsServer is an UploadObjects() stream on which the
// client sends a fixed list of requests, after which it closes its side
// of the stream.
type fakeUploadObjectsServer struct {
	grpc.ServerStream

	ctx      context.Context
	requests []*object_pb.UploadObjectsRequest

	lock      sync.Mutex
	responses []*object_pb.UploadObjectsResponse
}

func (s *fakeUploadObjectsServer) Context() context.Context {
	return s.ctx
}

func (s *fakeUploadObjectsServer) Recv() (*object_pb.UploadObjectsRequest, error) {
	if len(s.requests) == 0 {
		return nil, io.EOF
	}
	request := s.requests[0]
	s.requests = s.requests[1:]
	return request, nil
}

func (s *fakeUploadObjectsServer) Send(response *object_pb.UploadObjectsResponse) error {
	s.lock.Lock()
	s.responses = append(s.responses, response)
	s.lock.Unlock()
	return nil
}

// unreadUploadObjectsServer is an UploadObjects() stream on which the
// client sends requests through a channel, but never reads any
// results.
type unreadUploadObjectsServer struct {
	grpc.ServerStream

	ctx      context.Context
	requests chan *object_pb.UploadObjectsRequest
}

func (s *unreadUploadObjectsServer) Context() context.Context {
	return s.ctx
}

func (s *unreadUploadObjectsServer) Recv() (*object_pb.UploadObjectsRequest, error) {
	select {
	case request := <-s.requests:
		return request, nil
	case <-s.ctx.Done():
		return nil, util.StatusFromContext(s.ctx)
	}
}

func (s *unreadUploadObjectsServer) Send(response *object_pb.UploadObjectsResponse) error {
	<-s.ctx.Done()
	return util.StatusFromContext(s.ctx)
}

var testHandshake = object_pb.UploadObjectsRequest_builder{
	Handshake: object_pb.UploadObjectsRequest_Handshake_builder{
		Namespace: object_pb.Namespace_builder{
			InstanceName:    "hello/world",
			ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
		}.Build(),
	}.Build(),
}.Build()

func newPerformOperationsRequest(leaseValidationContext *object_pb.LeaseValidationContext, operations ...*object_pb.UploadObjectsRequest_Operation) *object_pb.UploadObjectsRequest {
	return object_pb.UploadObjectsRequest_builder{
		PerformOperations: object_pb.UploadObjectsRequest_PerformOperations_builder{
			LeaseValidationContext: leaseValidationContext,
			Operations:             operations,
		}.Build(),
	}.Build()
}

// uploadObjects calls UploadObjects() against namespace "hello/world"
// with the provided requests, and returns the results of all
// operations, sorted by operation index.
func uploadObjects(ctx context.Context, t *testing.T, server object_pb.UploaderServer, requests ...*object_pb.UploadObjectsRequest) []*object_pb.UploadObjectsResponse_Result {
	stream := &fakeUploadObjectsServer{
		ctx:      ctx,
		requests: append([]*object_pb.UploadObjectsRequest{testHandshake}, requests...),
	}
	require.NoError(t, server.UploadObjects(stream))
	var results []*object_pb.UploadObjectsResponse_Result
	for _, response := range stream.responses {
		results = append(results, response.GetResults()...)
	}
	sort.Slice(results, func(i, j int) bool { return results[i].GetOperationIndex() < results[j].GetOperationIndex() })
	return results
}

// uploadObject performs a single operation, and returns its result, or
// the error contained in it.
func uploadObject(ctx context.Context, t *testing.T, server object_pb.UploaderServer, leaseValidationContext *object_pb.LeaseValidationContext, operation *object_pb.UploadObjectsRequest_Operation) (*object_pb.UploadObjectsResponse_Result, error) {
	results := uploadObjects(ctx, t, server, newPerformOperationsRequest(leaseValidationContext, operation))
	require.Len(t, results, 1)
	if results[0].WhichType() == object_pb.UploadObjectsResponse_Result_Error_case {
		return nil, status.ErrorProto(results[0].GetError())
	}
	return results[0], nil
}

func TestUploaderServer(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().Return(time.Unix(1700001000, 0)).AnyTimes()
	uploader := NewMockUploaderForTestingBytes(ctrl)
	server := object.NewUploaderServer(
		uploader,
		object.NewWatermark(clock, time.Minute, []byte("incarnation"), []byte("hash"), func() {}),
		func() (time.Time, time.Time) { return time.Unix(1700000000, 0), time.Unix(1700001000, 0) },
		/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
	)
	leaseValidationContext := object_pb.LeaseValidationContext_builder{
		Watermark: object_pb.Watermark_builder{
			ObtainedAt: &timestamppb.Timestamp{Seconds: 1700001000},
		}.Build(),
		IncarnationsHash:    []byte("hash"),
		ExpectedIncarnation: []byte("incarnation"),
	}.Build()

	t.Run("InvalidReference", func(t *testing.T) {
		_, err := uploadObject(ctx, t, server, leaseValidationContext, object_pb.UploadObjectsRequest_Operation_builder{
			Reference: []byte{
				// SHA-256 hash.
				0x59, 0x6b, 0x9a, 0x92, 0x27, 0xec, 0xbe, 0xd4,
				0x41, 0xa4, 0x3f, 0x76, 0x0d, 0x88, 0x97, 0x47,
				0xfa, 0x98, 0x82, 0x82, 0x6e, 0xad, 0x60, 0x97,
				0x5a, 0x23, 0xcf, 0xb2, 0x4a, 0xa3, 0x21, 0xa7,
				// Size in bytes.
				0xe9, 0xd4, 0x00,
				// Height.
				0x01,
				// Degree.
				0x00, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x00,
			},
		}.Build())
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid reference: Degree is 0 and height is 1, while both either have to be zero or non-zero"), err)
	})

	t.Run("InvalidContents", func(t *testing.T) {
		_, err := uploadObject(ctx, t, server, leaseValidationContext, object_pb.UploadObjectsRequest_Operation_builder{
			Reference: []byte{
				// SHA-256 hash.
				0x0d, 0x85, 0x7e, 0x7a, 0xfd, 0xe4, 0x4e, 0x5c,
				0x40, 0x1d, 0x51, 0x0e, 0xe2, 0x53, 0x02, 0xa0,
				0xf7, 0xd0, 0x9d, 0xc7, 0x25, 0xff, 0x68, 0x42,
				0x31, 0xc9, 0x58, 0x7c, 0x79, 0xeb, 0x1f, 0x5b,
				// Size in bytes.
				0x05, 0x00, 0x00,
				// Height.
				0x00,
				// Degree.
				0x00, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x00,
			},
			Contents: []byte("Hello"),
		}.Build())
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid object contents: Data has SHA-256 hash 185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969, while 0d857e7afde44e5c401d510ee25302a0f7d09dc725ff684231c9587c79eb1f5b was expected"), err)
	})

	t.Run("InvalidLeasesCount", func(t *testing.T) {
		_, err := uploadObject(ctx, t, server, leaseValidationContext, object_pb.UploadObjectsRequest_Operation_builder{
			Reference: []byte{
				// SHA-256 hash.
				0xba, 0xec, 0x0e, 0xab, 0x58, 0x9d, 0x71, 0xd8,
				0xfb, 0x2b, 0x46, 0x98, 0x74, 0xe2, 0x12, 0x6b,
				0xc7, 0xc9, 0x5e, 0x27, 0x1c, 0x26, 0xe0, 0x91,
				0x62, 0xf5, 0x2b, 0xfc, 0xde, 0x8b, 0x27, 0xd7,
				// Size in bytes.
				0x8a, 0x99, 0x00,
				// Height.
				0x01,
				// Degree.
				0x0c, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x00,
			},
			OutgoingReferencesLeases: [][]byte{
				nil,
				{1, 2, 3},
			},
		}.Build())
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Client provided 2 leases, even though the object has a degree of 12"), err)
	})

	t.Run("UnnecessaryWantContentsIfIncomplete", func(t *testing.T) {
		// It doesn't make sense for a client to provide the
		// object's contents as part of UploadObject(), and at
		// the same time ask for a copy of the contents when the
		// object is incomplete. This only wastes bandwidth.
		_, err := uploadObject(ctx, t, server, leaseValidationContext, object_pb.UploadObjectsRequest_Operation_builder{
			Reference: []byte{
				// SHA-256 hash.
				0x8b, 0x5a, 0xaa, 0xd9, 0x0e, 0x51, 0x1b, 0x29,
				0x05, 0x13, 0x89, 0x30, 0xa9, 0xdd, 0x29, 0x45,
				0xbc, 0x0f, 0xd6, 0xa1, 0x5e, 0x37, 0xc3, 0x20,
				0xc0, 0x98, 0x9d, 0x2e, 0xc6, 0xed, 0x27, 0x6f,
				// Size in bytes.
				0x2d, 0x00, 0x00,
				// Height.
				0x01,
				// Degree.
				0x01, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x00,
			},
			Contents: []byte{
				// SHA-256 hash.
				0x51, 0xa5, 0x99, 0x83, 0x0e, 0x11, 0x4d, 0x67,
				0x7e, 0x97, 0xc8, 0x42, 0x0a, 0x80, 0xf7, 0x93,
				0xac, 0x78, 0x80, 0xe1, 0xa1, 0xdc, 0xe0, 0x4c,
				0x6d, 0xf2, 0x0a, 0x67, 0x6e, 0xab, 0x80, 0x28,
				// Size in bytes.
				0xc0, 0xfe, 0x00,
				// Height.
				0x00,
				// Degree.
				0x00, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x00,

				// Payload.
				0x48, 0x65, 0x6c, 0x6c, 0x6f,
			},
			WantContentsIfIncomplete: true,
		}.Build())
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Client requested the object's contents, even though it is already in possession of them"), err)
	})

	t.Run("WantContentsIfIncompleteAgainstLeaf", func(t *testing.T) {
		// Objects that don't have any outgoing references can't
		// go into an incomplete state, as they don't depend on
		// any leases. This means that setting
		// want_contents_if_incomplete is meaningless.
		_, err := uploadObject(ctx, t, server, leaseValidationContext, object_pb.UploadObjectsRequest_Operation_builder{
			Reference: []byte{
				// SHA-256 hash.
				0x47, 0x9a, 0x9e, 0x91, 0x76, 0x71, 0x22, 0x06,
				0x6f, 0xf6, 0x53, 0xfa, 0xdc, 0xc9, 0x8f, 0x57,
				0x46, 0xa8, 0x8f, 0x2f, 0x68, 0xfd, 0xfc, 0x43,
				0x0e, 0xb4, 0x3a, 0x1b, 0x9a, 0xca, 0x8f, 0xbd,
				// Size in bytes.
				0x51, 0x3e, 0x00,
				// Height.
				0x00,
				// Degree.
				0x00, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x00,
			},
			WantContentsIfIncomplete: true,
		}.Build())
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Client requested the object's contents, even though the object does not have any outgoing references"), err)
	})

	t.Run("SuccessComplete", func(t *testing.T) {
		uploader.EXPECT().UploadObject(
			gomock.Any(),
			object.MustNewSHA256V1GlobalReference("hello/world", "8693e433b985caef948beeb9e124c0bcb09803f6d8d0c16a9b6f450a179aac8e", 28532, 3, 2, 256),
			/* contents = */ nil,
			/* childrenLeases = */ [][]byte{
				{1, 2, 3},
				{4, 5, 6},
			},
			/* wantContentsIfIncomplete = */ false,
			/* renewLeases = */ true,
		).Return(object.UploadObjectComplete[[]byte]{
			Lease:      []byte{7, 8, 9},
			RenewalDue: true,
		}, nil)

		response, err := uploadObject(ctx, t, server, leaseValidationContext, object_pb.UploadObjectsRequest_Operation_builder{
			Reference: []byte{
				// SHA-256 hash.
				0x86, 0x93, 0xe4, 0x33, 0xb9, 0x85, 0xca, 0xef,
				0x94, 0x8b, 0xee, 0xb9, 0xe1, 0x24, 0xc0, 0xbc,
				0xb0, 0x98, 0x03, 0xf6, 0xd8, 0xd0, 0xc1, 0x6a,
				0x9b, 0x6f, 0x45, 0x0a, 0x17, 0x9a, 0xac, 0x8e,
				// Size in bytes.
				0x74, 0x6f, 0x00,
				// Height.
				0x03,
				// Degree.
				0x02, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x01,
			},
			OutgoingReferencesLeases: [][]byte{
				{1, 2, 3},
				{4, 5, 6},
			},
			RenewLeases: true,
		}.Build())
		require.NoError(t, err)
		testutil.RequireEqualProto(t, object_pb.UploadObjectsResponse_Result_builder{
			Complete: object_pb.UploadObjectsResponse_Result_Complete_builder{
				Lease:      []byte{7, 8, 9},
				RenewalDue: true,
			}.Build(),
		}.Build(), response)
	})

	t.Run("SuccessIncompleteWithoutContents", func(t *testing.T) {
		uploader.EXPECT().UploadObject(
			gomock.Any(),
			object.MustNewSHA256V1GlobalReference("hello/world", "2046e13faa09ceb376fe9ff31be9c3a592880c1fe345e222a8442459acb0b014", 28532, 3, 2, 256),
			/* contents = */ nil,
			/* childrenLeases = */ nil,
			/* wantContentsIfIncomplete = */ false,
			/* renewLeases = */ false,
		).Return(object.UploadObjectIncomplete[[]byte]{
			WantOutgoingReferencesLeases: []int{0, 1},
		}, nil)

		response, err := uploadObject(ctx, t, server, leaseValidationContext, object_pb.UploadObjectsRequest_Operation_builder{
			Reference: []byte{
				// SHA-256 hash.
				0x20, 0x46, 0xe1, 0x3f, 0xaa, 0x09, 0xce, 0xb3,
				0x76, 0xfe, 0x9f, 0xf3, 0x1b, 0xe9, 0xc3, 0xa5,
				0x92, 0x88, 0x0c, 0x1f, 0xe3, 0x45, 0xe2, 0x22,
				0xa8, 0x44, 0x24, 0x59, 0xac, 0xb0, 0xb0, 0x14,
				// Size in bytes.
				0x74, 0x6f, 0x00,
				// Height.
				0x03,
				// Degree.
				0x02, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x01,
			},
		}.Build())
		require.NoError(t, err)
		testutil.RequireEqualProto(t, object_pb.UploadObjectsResponse_Result_builder{
			Incomplete: object_pb.UploadObjectsResponse_Result_Incomplete_builder{
				WantOutgoingReferencesLeases: []uint32{0, 1},
			}.Build(),
		}.Build(), response)
	})

	t.Run("SuccessIncompleteWithContents", func(t *testing.T) {
		uploader.EXPECT().UploadObject(
			gomock.Any(),
			object.MustNewSHA256V1GlobalReference("hello/world", "78464d06cd7fa7086884c31c04e85679c2f03813d0f7cea6e4dc83b0b97abeda", 45, 1, 1, 0),
			/* contents = */ nil,
			/* childrenLeases = */ nil,
			/* wantContentsIfIncomplete = */ true,
			/* renewLeases = */ false,
		).Return(object.UploadObjectIncomplete[[]byte]{
			WantOutgoingReferencesLeases: []int{0},
			Contents: object.MustNewContents(
				object_pb.ReferenceFormat_SHA256_V1,
				[]object.LocalReference{
					object.MustNewSHA256V1LocalReference("41b16120a7fd00408e2a133fe29e878e510b48aecb0ea1edadd02588d9bf4c04", 9652, 0, 0, 0),
				},
				[]byte("Hello"),
			),
		}, nil)

		response, err := uploadObject(ctx, t, server, leaseValidationContext, object_pb.UploadObjectsRequest_Operation_builder{
			Reference: []byte{
				// SHA-256 hash.
				0x78, 0x46, 0x4d, 0x06, 0xcd, 0x7f, 0xa7, 0x08,
				0x68, 0x84, 0xc3, 0x1c, 0x04, 0xe8, 0x56, 0x79,
				0xc2, 0xf0, 0x38, 0x13, 0xd0, 0xf7, 0xce, 0xa6,
				0xe4, 0xdc, 0x83, 0xb0, 0xb9, 0x7a, 0xbe, 0xda,
				// Size in bytes.
				0x2d, 0x00, 0x00,
				// Height.
				0x01,
				// Degree.
				0x01, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x00,
			},
			WantContentsIfIncomplete: true,
		}.Build())
		require.NoError(t, err)
		testutil.RequireEqualProto(t, object_pb.UploadObjectsResponse_Result_builder{
			Incomplete: object_pb.UploadObjectsResponse_Result_Incomplete_builder{
				Contents: []byte{
					// SHA-256 hash.
					0x41, 0xb1, 0x61, 0x20, 0xa7, 0xfd, 0x00, 0x40,
					0x8e, 0x2a, 0x13, 0x3f, 0xe2, 0x9e, 0x87, 0x8e,
					0x51, 0x0b, 0x48, 0xae, 0xcb, 0x0e, 0xa1, 0xed,
					0xad, 0xd0, 0x25, 0x88, 0xd9, 0xbf, 0x4c, 0x04,
					// Size in bytes.
					0xb4, 0x25, 0x00,
					// Height.
					0x00,
					// Degree.
					0x00, 0x00,
					// Maximum parents total size in bytes.
					0x00, 0x00,

					// Payload.
					0x48, 0x65, 0x6c, 0x6c, 0x6f,
				},
				WantOutgoingReferencesLeases: []uint32{0},
			}.Build(),
		}.Build(), response)
	})

	t.Run("SuccessMissing", func(t *testing.T) {
		// UploadObjectMissing results should get translated to
		// results of type 'missing'.
		uploader.EXPECT().UploadObject(
			gomock.Any(),
			object.MustNewSHA256V1GlobalReference("hello/world", "a966f39598fc9a54634a928879f543ec0043f4b6acf587bc32cb431fe0a47f86", 29890, 0, 0, 0),
			/* contents = */ nil,
			/* childrenLeases = */ nil,
			/* wantContentsIfIncomplete = */ false,
			/* renewLeases = */ false,
		).Return(object.UploadObjectMissing[[]byte]{}, nil)

		result, err := uploadObject(ctx, t, server, leaseValidationContext, object_pb.UploadObjectsRequest_Operation_builder{
			Reference: []byte{
				// SHA-256 hash.
				0xa9, 0x66, 0xf3, 0x95, 0x98, 0xfc, 0x9a, 0x54,
				0x63, 0x4a, 0x92, 0x88, 0x79, 0xf5, 0x43, 0xec,
				0x00, 0x43, 0xf4, 0xb6, 0xac, 0xf5, 0x87, 0xbc,
				0x32, 0xcb, 0x43, 0x1f, 0xe0, 0xa4, 0x7f, 0x86,
				// Size in bytes.
				0xc2, 0x74, 0x00,
				// Height.
				0x00,
				// Degree.
				0x00, 0x00,
				// Maximum parents total size in bytes.
				0x00, 0x00,
			},
		}.Build())
		require.NoError(t, err)
		testutil.RequireEqualProto(t, object_pb.UploadObjectsResponse_Result_builder{
			Missing: &emptypb.Empty{},
		}.Build(), result)
	})
}

func TestUploaderServerWatermark(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	t.Run("Reported", func(t *testing.T) {
		clock := NewMockClock(ctrl)
		clock.EXPECT().Now().Return(time.Unix(1700001000, 0)).AnyTimes()
		clusterWatermark := object.NewWatermark(clock, time.Minute, []byte("incarnation"), []byte("hash"), func() {})
		server := object.NewUploaderServer(
			NewMockUploaderForTestingBytes(ctrl),
			clusterWatermark,
			func() (time.Time, time.Time) { return time.Unix(1700000000, 0), time.Unix(1700001000, 0) },
			/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
		)

		response, err := server.GetWatermark(ctx, &emptypb.Empty{})
		require.NoError(t, err)
		testutil.RequireEqualProto(t, object_pb.GetWatermarkResponse_builder{
			Watermark: object_pb.Watermark_builder{
				Watermark:  &timestamppb.Timestamp{Seconds: 1700000000},
				ObtainedAt: &timestamppb.Timestamp{Seconds: 1700001000},
			}.Build(),
			Incarnation: []byte("incarnation"),
		}.Build(), response)

		// Requests without a lease validation context, or
		// intended for another incarnation, should be rejected.
		_, err = uploadObject(ctx, t, server, nil, &object_pb.UploadObjectsRequest_Operation{})
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid lease validation context: No lease validation context provided"), err)
		_, err = uploadObject(ctx, t, server, object_pb.LeaseValidationContext_builder{
			Watermark: object_pb.Watermark_builder{
				ObtainedAt: &timestamppb.Timestamp{Seconds: 1700000990},
			}.Build(),
			IncarnationsHash:    []byte("hash"),
			ExpectedIncarnation: []byte("other"),
		}.Build(), &object_pb.UploadObjectsRequest_Operation{})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))

		// The cluster watermark provided by clients should be
		// tracked, even if the request is invalid otherwise.
		_, err = uploadObject(ctx, t, server, object_pb.LeaseValidationContext_builder{
			Watermark: object_pb.Watermark_builder{
				Watermark:  &timestamppb.Timestamp{Seconds: 1700000500},
				ObtainedAt: &timestamppb.Timestamp{Seconds: 1700000990},
			}.Build(),
			IncarnationsHash:    []byte("hash"),
			ExpectedIncarnation: []byte("incarnation"),
		}.Build(), &object_pb.UploadObjectsRequest_Operation{})
		require.Error(t, err)
		require.Equal(t, time.Unix(1700000500, 0), clusterWatermark.Get())

		// Cluster watermarks that are too old should cause
		// requests to be rejected.
		_, err = uploadObject(ctx, t, server, object_pb.LeaseValidationContext_builder{
			Watermark: object_pb.Watermark_builder{
				Watermark:  &timestamppb.Timestamp{Seconds: 1700000900},
				ObtainedAt: &timestamppb.Timestamp{Seconds: 1700000939},
			}.Build(),
			IncarnationsHash:    []byte("hash"),
			ExpectedIncarnation: []byte("incarnation"),
		}.Build(), &object_pb.UploadObjectsRequest_Operation{})
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Invalid lease validation context: Watermark of the cluster was obtained 1m1s ago, which exceeds the maximum permitted age of 1m0s, meaning data may have been lost in the meantime"), err)
		require.Equal(t, time.Unix(1700000500, 0), clusterWatermark.Get())
	})
}

func TestUploaderServerHandshake(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	clock := NewMockClock(ctrl)
	server := object.NewUploaderServer(
		NewMockUploaderForTestingBytes(ctrl),
		object.NewWatermark(clock, time.Minute, []byte("incarnation"), []byte("hash"), func() {}),
		func() (time.Time, time.Time) { return time.Unix(1700000000, 0), time.Unix(1700001000, 0) },
		/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
	)

	for _, tc := range []struct {
		name     string
		requests []*object_pb.UploadObjectsRequest
		err      error
	}{
		{
			name: "NoInitialMessage",
			err:  status.Error(codes.InvalidArgument, "Did not receive initial message from client"),
		},
		{
			name:     "NoHandshake",
			requests: []*object_pb.UploadObjectsRequest{newPerformOperationsRequest(nil)},
			err:      status.Error(codes.InvalidArgument, "Initial message from client did not contain a handshake"),
		},
		{
			// The namespace applies to all operations sent
			// over the stream, meaning it must be valid.
			name: "InvalidNamespace",
			requests: []*object_pb.UploadObjectsRequest{
				object_pb.UploadObjectsRequest_builder{
					Handshake: &object_pb.UploadObjectsRequest_Handshake{},
				}.Build(),
			},
			err: status.Error(codes.InvalidArgument, "Invalid namespace: No message provided"),
		},
		{
			name:     "RepeatedHandshake",
			requests: []*object_pb.UploadObjectsRequest{testHandshake, testHandshake},
			err:      status.Error(codes.InvalidArgument, "Client sent a message that does not contain operations"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := &fakeUploadObjectsServer{
				ctx:      ctx,
				requests: tc.requests,
			}
			testutil.RequireEqualStatus(t, tc.err, server.UploadObjects(stream))
			require.Empty(t, stream.responses)
		})
	}
}

func TestUploaderServerUploadObjects(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().Return(time.Unix(1700001000, 0)).AnyTimes()
	uploader := NewMockUploaderForTestingBytes(ctrl)
	objectStoreSemaphore := semaphore.NewWeighted(2)
	server := object.NewUploaderServer(
		uploader,
		object.NewWatermark(clock, time.Minute, []byte("incarnation"), []byte("hash"), func() {}),
		func() (time.Time, time.Time) { return time.Unix(1700000000, 0), time.Unix(1700001000, 0) },
		objectStoreSemaphore,
	)
	leaseValidationContext := object_pb.LeaseValidationContext_builder{
		Watermark: object_pb.Watermark_builder{
			ObtainedAt: &timestamppb.Timestamp{Seconds: 1700001000},
		}.Build(),
		IncarnationsHash:    []byte("hash"),
		ExpectedIncarnation: []byte("incarnation"),
	}.Build()
	reference1 := object.MustNewSHA256V1GlobalReference("hello/world", "8693e433b985caef948beeb9e124c0bcb09803f6d8d0c16a9b6f450a179aac8e", 28532, 3, 2, 256)
	reference2 := object.MustNewSHA256V1GlobalReference("hello/world", "f7425b6c3de56477b1485291b25378b93ec24669b906ea2c46e5f28c6e4bc01e", 21510, 0, 0, 0)
	reference3 := object.MustNewSHA256V1GlobalReference("hello/world", "596b9a9227ecbed441a43f760d889747fa9882826ead60975a23cfb24aa321a7", 54505, 0, 0, 0)

	t.Run("InvalidLeaseValidationContext", func(t *testing.T) {
		// The lease validation context applies to all
		// operations in a message. Failing to process it fails
		// these operations, but not the stream. Operation
		// indices are assigned across messages.
		uploader.EXPECT().UploadObject(gomock.Any(), reference3, nil, nil, false, false).
			Return(object.UploadObjectMissing[[]byte]{}, nil)

		testutil.RequireEqualProto(t, object_pb.UploadObjectsResponse_builder{
			Results: []*object_pb.UploadObjectsResponse_Result{
				object_pb.UploadObjectsResponse_Result_builder{
					OperationIndex: 0,
					Error:          status.New(codes.InvalidArgument, "Invalid lease validation context: No lease validation context provided").Proto(),
				}.Build(),
				object_pb.UploadObjectsResponse_Result_builder{
					OperationIndex: 1,
					Error:          status.New(codes.InvalidArgument, "Invalid lease validation context: No lease validation context provided").Proto(),
				}.Build(),
				object_pb.UploadObjectsResponse_Result_builder{
					OperationIndex: 2,
					Missing:        &emptypb.Empty{},
				}.Build(),
			},
		}.Build(), object_pb.UploadObjectsResponse_builder{
			Results: uploadObjects(ctx, t, server,
				newPerformOperationsRequest(
					nil,
					object_pb.UploadObjectsRequest_Operation_builder{
						Reference: reference1.GetRawReference(),
					}.Build(),
					object_pb.UploadObjectsRequest_Operation_builder{
						Reference: reference2.GetRawReference(),
					}.Build(),
				),
				newPerformOperationsRequest(
					leaseValidationContext,
					object_pb.UploadObjectsRequest_Operation_builder{
						Reference: reference3.GetRawReference(),
					}.Build(),
				),
			),
		}.Build())
	})

	t.Run("ConcurrentOperations", func(t *testing.T) {
		// Operations should be processed concurrently, meaning
		// that the result of an operation can be returned while
		// another one is still in progress. Each operation
		// should report its own outcome.
		operation1Done := make(chan struct{})
		uploader.EXPECT().UploadObject(gomock.Any(), reference1, nil, [][]byte{{1, 2, 3}, {4, 5, 6}}, false, false).
			DoAndReturn(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases [][]byte, wantContentsIfIncomplete, renewLeases bool) (object.UploadObjectResult[[]byte], error) {
				<-operation1Done
				return object.UploadObjectComplete[[]byte]{Lease: []byte{7, 8, 9}}, nil
			})
		uploader.EXPECT().UploadObject(gomock.Any(), reference2, nil, nil, false, false).
			DoAndReturn(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases [][]byte, wantContentsIfIncomplete, renewLeases bool) (object.UploadObjectResult[[]byte], error) {
				close(operation1Done)
				return nil, status.Error(codes.Unavailable, "Disk on fire")
			})

		testutil.RequireEqualProto(t, object_pb.UploadObjectsResponse_builder{
			Results: []*object_pb.UploadObjectsResponse_Result{
				object_pb.UploadObjectsResponse_Result_builder{
					OperationIndex: 0,
					Complete: object_pb.UploadObjectsResponse_Result_Complete_builder{
						Lease: []byte{7, 8, 9},
					}.Build(),
				}.Build(),
				object_pb.UploadObjectsResponse_Result_builder{
					OperationIndex: 1,
					Error:          status.New(codes.Unavailable, "Disk on fire").Proto(),
				}.Build(),
				object_pb.UploadObjectsResponse_Result_builder{
					OperationIndex: 2,
					Error:          status.New(codes.InvalidArgument, "Invalid reference: Degree is 0 and height is 1, while both either have to be zero or non-zero").Proto(),
				}.Build(),
			},
		}.Build(), object_pb.UploadObjectsResponse_builder{
			Results: uploadObjects(ctx, t, server, newPerformOperationsRequest(
				leaseValidationContext,
				object_pb.UploadObjectsRequest_Operation_builder{
					Reference:                reference1.GetRawReference(),
					OutgoingReferencesLeases: [][]byte{{1, 2, 3}, {4, 5, 6}},
				}.Build(),
				object_pb.UploadObjectsRequest_Operation_builder{
					Reference: reference2.GetRawReference(),
				}.Build(),
				object_pb.UploadObjectsRequest_Operation_builder{
					Reference: []byte{
						// SHA-256 hash.
						0x59, 0x6b, 0x9a, 0x92, 0x27, 0xec, 0xbe, 0xd4,
						0x41, 0xa4, 0x3f, 0x76, 0x0d, 0x88, 0x97, 0x47,
						0xfa, 0x98, 0x82, 0x82, 0x6e, 0xad, 0x60, 0x97,
						0x5a, 0x23, 0xcf, 0xb2, 0x4a, 0xa3, 0x21, 0xa7,
						// Size in bytes.
						0xe9, 0xd4, 0x00,
						// Height.
						0x01,
						// Degree.
						0x00, 0x00,
						// Maximum parents total size in bytes.
						0x00, 0x00,
					},
				}.Build(),
			)),
		}.Build())
	})

	// startUnreadStream calls UploadObjects() in the background
	// using a client that never reads any results, and sends the
	// handshake.
	startUnreadStream := func() (*unreadUploadObjectsServer, context.CancelFunc, <-chan error) {
		streamCtx, cancel := context.WithCancel(ctx)
		stream := &unreadUploadObjectsServer{
			ctx:      streamCtx,
			requests: make(chan *object_pb.UploadObjectsRequest),
		}
		done := make(chan error, 1)
		go func() { done <- server.UploadObjects(stream) }()
		stream.requests <- testHandshake
		return stream, cancel, done
	}

	t.Run("UnsentResults", func(t *testing.T) {
		// A client that keeps sending operations, but never
		// reads any results. Operations complete immediately,
		// so the number of operations in progress never reaches
		// the limit. Results that cannot be sent must still
		// count towards it, as they would otherwise be buffered
		// without bound. This also applies to results of
		// operations whose lease validation context is invalid,
		// as these are never handed to a worker.
		uploader.EXPECT().UploadObject(gomock.Any(), reference2, nil, nil, false, false).
			Return(object.UploadObjectMissing[[]byte]{}, nil).
			AnyTimes()

		for _, tc := range []struct {
			name                   string
			leaseValidationContext *object_pb.LeaseValidationContext
		}{
			{"ValidLeaseValidationContext", leaseValidationContext},
			{"MissingLeaseValidationContext", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// As slots are shared by all streams,
				// this also checks that the previous
				// stream released its slots when it
				// ended.
				stream, cancel, done := startUnreadStream()
				defer cancel()

				newRequest := func() *object_pb.UploadObjectsRequest {
					return newPerformOperationsRequest(
						tc.leaseValidationContext,
						object_pb.UploadObjectsRequest_Operation_builder{
							Reference: reference2.GetRawReference(),
						}.Build(),
					)
				}

				// The server reads one more message than
				// the limit of 2, as it can only determine
				// that it has to wait after receiving it.
				for i := 0; i < 3; i++ {
					select {
					case stream.requests <- newRequest():
					case <-time.After(10 * time.Second):
						t.Fatalf("Server did not read operation %d", i)
					}
				}
				select {
				case stream.requests <- newRequest():
					t.Fatal("Server kept reading operations, even though the client does not read results")
				case <-time.After(100 * time.Millisecond):
				}

				cancel()
				testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), <-done)
			})
		}
	})

	t.Run("SharedLimit", func(t *testing.T) {
		// The limit applies to all streams combined. If a
		// client that does not read results holds all slots,
		// operations of other streams have to wait. Once that
		// stream ends, its slots must be released.
		uploader.EXPECT().UploadObject(gomock.Any(), reference2, nil, nil, false, false).
			Return(object.UploadObjectMissing[[]byte]{}, nil).
			AnyTimes()

		unreadStream, cancelUnreadStream, unreadStreamDone := startUnreadStream()
		defer cancelUnreadStream()
		request := newPerformOperationsRequest(
			leaseValidationContext,
			object_pb.UploadObjectsRequest_Operation_builder{
				Reference: reference2.GetRawReference(),
			}.Build(),
		)
		// The server only reads the third message after it has
		// acquired slots for the first two.
		for i := 0; i < 3; i++ {
			unreadStream.requests <- request
		}

		otherStream := &fakeUploadObjectsServer{
			ctx:      ctx,
			requests: []*object_pb.UploadObjectsRequest{testHandshake, request},
		}
		otherStreamDone := make(chan error, 1)
		go func() { otherStreamDone <- server.UploadObjects(otherStream) }()
		select {
		case <-otherStreamDone:
			t.Fatal("Operation was performed, even though another stream holds all slots")
		case <-time.After(100 * time.Millisecond):
		}

		cancelUnreadStream()
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), <-unreadStreamDone)
		select {
		case err := <-otherStreamDone:
			require.NoError(t, err)
			testutil.RequireEqualProto(t, object_pb.UploadObjectsResponse_builder{
				Results: []*object_pb.UploadObjectsResponse_Result{
					object_pb.UploadObjectsResponse_Result_builder{
						Missing: &emptypb.Empty{},
					}.Build(),
				},
			}.Build(), otherStream.responses[0])
		case <-time.After(10 * time.Second):
			t.Fatal("Slots of a stream that ended were not released")
		}
	})

	t.Run("TemporarilyReleasedSlot", func(t *testing.T) {
		// If a stream ends while an operation has temporarily
		// released its slot, that operation needs to obtain it
		// once again to complete. This must also succeed if
		// all slots are held by results of the same stream that
		// can no longer be sent.
		released := make(chan struct{})
		uploader.EXPECT().UploadObject(gomock.Any(), reference3, nil, nil, false, true).
			DoAndReturn(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases [][]byte, wantContentsIfIncomplete, renewLeases bool) (object.UploadObjectResult[[]byte], error) {
				objectStoreSemaphore.Release(1)
				close(released)
				<-ctx.Done()
				require.NoError(t, objectStoreSemaphore.Acquire(context.Background(), 1))
				return nil, util.StatusFromContext(ctx)
			})
		uploader.EXPECT().UploadObject(gomock.Any(), reference2, nil, nil, false, false).
			Return(object.UploadObjectMissing[[]byte]{}, nil).
			AnyTimes()

		stream, cancel, done := startUnreadStream()
		defer cancel()
		stream.requests <- newPerformOperationsRequest(
			leaseValidationContext,
			object_pb.UploadObjectsRequest_Operation_builder{
				Reference:   reference3.GetRawReference(),
				RenewLeases: true,
			}.Build(),
		)
		<-released
		for i := 0; i < 2; i++ {
			stream.requests <- newPerformOperationsRequest(
				leaseValidationContext,
				object_pb.UploadObjectsRequest_Operation_builder{
					Reference: reference2.GetRawReference(),
				}.Build(),
			)
		}
		require.Eventually(t, func() bool {
			if objectStoreSemaphore.TryAcquire(1) {
				objectStoreSemaphore.Release(1)
				return false
			}
			return true
		}, 10*time.Second, time.Millisecond)

		cancel()
		select {
		case err := <-done:
			testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), err)
		case <-time.After(10 * time.Second):
			t.Fatal("Operation was unable to obtain its slot once again")
		}
		require.True(t, objectStoreSemaphore.TryAcquire(2))
		objectStoreSemaphore.Release(2)
	})

	t.Run("SharedSemaphore", func(t *testing.T) {
		// The semaphore may be shared with other users of the
		// object store. Operations have to wait while those hold
		// all of its capacity.
		uploader.EXPECT().UploadObject(gomock.Any(), reference3, nil, nil, false, false).
			Return(object.UploadObjectMissing[[]byte]{}, nil)

		require.NoError(t, objectStoreSemaphore.Acquire(ctx, 2))
		stream := &fakeUploadObjectsServer{
			ctx: ctx,
			requests: []*object_pb.UploadObjectsRequest{
				testHandshake,
				newPerformOperationsRequest(
					leaseValidationContext,
					object_pb.UploadObjectsRequest_Operation_builder{
						Reference: reference3.GetRawReference(),
					}.Build(),
				),
			},
		}
		streamDone := make(chan error, 1)
		go func() { streamDone <- server.UploadObjects(stream) }()
		select {
		case <-streamDone:
			t.Fatal("Operation was performed, even though the semaphore is held by another user")
		case <-time.After(100 * time.Millisecond):
		}

		objectStoreSemaphore.Release(2)
		select {
		case err := <-streamDone:
			require.NoError(t, err)
			testutil.RequireEqualProto(t, object_pb.UploadObjectsResponse_builder{
				Results: []*object_pb.UploadObjectsResponse_Result{
					object_pb.UploadObjectsResponse_Result_builder{
						Missing: &emptypb.Empty{},
					}.Build(),
				},
			}.Build(), stream.responses[0])
		case <-time.After(10 * time.Second):
			t.Fatal("Operation was not performed after the semaphore was released")
		}

		// All slots acquired by the stream have been released.
		require.True(t, objectStoreSemaphore.TryAcquire(2))
		objectStoreSemaphore.Release(2)
	})
}
