package dag_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.uber.org/mock/gomock"
)

// returnProvidedSignedValue can be passed to DoAndReturn() of calls to
// tag.Updater.UpdateTag(), so that the tag holds the value that was
// provided.
func returnProvidedSignedValue(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease any) (tag.SignedValue, error) {
	return value, nil
}

func TestUploaderServer(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	objectUploader := NewMockObjectUploader(ctrl)
	tagUpdater := NewMockTagUpdater(ctrl)
	leaseRenewalQueue := NewMockLeaseRenewalQueue(ctrl)
	uploaderServer := dag.NewUploaderServer(
		objectUploader,
		/* objectStoreSemaphore = */ semaphore.NewWeighted(1),
		NewMockTagResolver(ctrl),
		tagUpdater,
		leaseRenewalQueue,
		/* maximumUnfinalizedDAGsCount = */ 5,
		object.NewLimit(object_pb.Limit_builder{
			Count:     10,
			SizeBytes: 10000,
		}.Build()),
	)

	t.Run("NoInitialMessage", func(t *testing.T) {
		// The client should at least send a single message.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Recv().Return(nil, io.EOF)

		require.Equal(t, status.Error(codes.InvalidArgument, "Did not receive initial message from client"), uploaderServer.UploadDags(server))
	})

	t.Run("NoHandshakeInInitialMessage", func(t *testing.T) {
		// The initial message sent by the client should always
		// be a handshake.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
			InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
				RootReference: []byte{
					// SHA-256 hash.
					0x67, 0x8d, 0xb6, 0x9b, 0xba, 0x11, 0x39, 0x19,
					0xe2, 0x10, 0xfd, 0xac, 0x6e, 0x1f, 0xdb, 0x8d,
					0xed, 0x28, 0x4d, 0xdd, 0xe6, 0xc1, 0x43, 0x33,
					0x60, 0x62, 0xaf, 0x14, 0x65, 0xfe, 0xcb, 0xbf,
					// Size in bytes.
					0x95, 0x28, 0x00,
					// Height.
					0x00,
					// Degree.
					0x00, 0x00,
					// Maximum parents total size in bytes.
					0x00, 0x00,
				},
			}.Build(),
		}.Build(), nil)

		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Initial message from client did not contain a handshake"),
			uploaderServer.UploadDags(server),
		)
	})

	t.Run("HandshakeMissingNamespace", func(t *testing.T) {
		// The handshake message should contain a namespace.
		// Otherwise we don't know the instance name and
		// reference format being used.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
			Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
				MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
					Count:     100,
					SizeBytes: 1 << 20,
				}.Build(),
			}.Build(),
		}.Build(), nil)

		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Invalid namespace: No message provided"),
			uploaderServer.UploadDags(server),
		)
	})

	t.Run("NoOp", func(t *testing.T) {
		// It's perfectly valid for a client to perform a
		// handshake, but eventually decide not to upload any
		// DAGs.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     100,
						SizeBytes: 1 << 20,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(nil, io.EOF),
		)
		server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
			Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
				MaximumUnfinalizedDagsCount: 5,
			}.Build(),
		}.Build()))

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("InvalidSubsequentRequest", func(t *testing.T) {
		// After handshaking has succeeded, the client may only
		// sent messages of type InitiateDag or
		// ProvideObjectContents.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     100,
						SizeBytes: 1 << 20,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(&dag_pb.UploadDagsRequest{}, nil),
		)
		server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
			Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
				MaximumUnfinalizedDagsCount: 5,
			}.Build(),
		}.Build()))

		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Client sent a message of an unknown type"),
			uploaderServer.UploadDags(server),
		)
	})

	t.Run("InitiateDAGBadRootReferences", func(t *testing.T) {
		// Send an InitiateDag message that does not contain a
		// valid root reference. This should be treated as a
		// hard error and should cause the stream to be closed
		// immediately.
		for _, e := range []struct {
			rootReference []byte
			statusMessage string
		}{
			{
				rootReference: nil,
				statusMessage: "Invalid root reference: Reference is 0 bytes in size, while SHA256_V1 references are 40 bytes in size",
			},
			{
				rootReference: []byte{
					// SHA-256 hash.
					0x23, 0x1c, 0xf1, 0x15, 0x9b, 0x86, 0x3d, 0x02,
					0x97, 0xae, 0xa6, 0x0a, 0x42, 0xc7, 0xfe, 0x3c,
					0xef, 0x09, 0x25, 0x0e, 0x49, 0x68, 0xf0, 0xaf,
					0x55, 0xe1, 0x65, 0xcb, 0xd0, 0xba, 0xad, 0x7e,
					// Size in bytes.
					0x00, 0x00, 0x10,
					// Height.
					0x0b,
					// Degree.
					0x1a, 0x10,
					// Maximum total parents size in bytes.
					0x03, 0x5f,
				},
				statusMessage: "Height or maximum total parents size of the object exceeds the limit that was established during handshaking",
			},
			{
				rootReference: []byte{
					// SHA-256 hash.
					0xec, 0x48, 0x2e, 0x97, 0x26, 0x58, 0x9e, 0x61,
					0x8c, 0x0a, 0x0a, 0x7d, 0x27, 0x56, 0xdc, 0xc5,
					0x4b, 0x01, 0x57, 0xc1, 0xe2, 0xc4, 0xcc, 0x37,
					0xe3, 0x03, 0x08, 0xc5, 0x89, 0xd8, 0x65, 0x75,
					// Size in bytes.
					0x00, 0x00, 0x10,
					// Height.
					0x0a,
					// Degree.
					0xbe, 0x30,
					// Maximum total parents size in bytes.
					0x06, 0x5e,
				},
				statusMessage: "Height or maximum total parents size of the object exceeds the limit that was established during handshaking",
			},
		} {
			server := NewMockUploader_UploadDagsServer(ctrl)
			server.EXPECT().Context().Return(ctx).AnyTimes()
			gomock.InOrder(
				server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
					Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
						Namespace: object_pb.Namespace_builder{
							InstanceName:    "hello/world",
							ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
						}.Build(),
						MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
							Count:     100,
							SizeBytes: 1 << 20,
						}.Build(),
					}.Build(),
				}.Build(), nil),
				server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
					InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
						RootReference: e.rootReference,
					}.Build(),
				}.Build(), nil),
			)
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build()))

			testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, e.statusMessage), uploaderServer.UploadDags(server))
		}
	})

	t.Run("TooManyInitiateDAGs", func(t *testing.T) {
		// During the handshake process, the server returns the
		// maximum number of unfinalized DAGs a client may have.
		// If the client keeps on sending InitializeDag
		// messages, it could exhaust resources on the server.
		// The server should reject this.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     100,
						SizeBytes: 1 << 20,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0x18, 0x5f, 0x8d, 0xb3, 0x22, 0x71, 0xfe, 0x25,
						0xf5, 0x61, 0xa6, 0xfc, 0x93, 0x8b, 0x2e, 0x26,
						0x43, 0x06, 0xec, 0x30, 0x4e, 0xda, 0x51, 0x80,
						0x07, 0xd1, 0x76, 0x48, 0x26, 0x38, 0x19, 0x69,
						// Size in bytes.
						0x05, 0x00, 0x00,
						// Height.
						0x00,
						// Degree.
						0x00, 0x00,
						// Maximum total parents size in bytes.
						0x00, 0x00,
					},
				}.Build(),
			}.Build(), nil).Times(6),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(gomock.Any()).MaxTimes(10),
		)
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", 5, 0, 0, 0), nil, nil, false, false).
			Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
				<-ctx.Done()
			}).
			Return(nil, status.Error(codes.Canceled, "Request canceled")).
			MaxTimes(1)

		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Client did not respect the maximum unfinalized DAGs count that was established during handshaking"),
			uploaderServer.UploadDags(server),
		)
	})

	t.Run("SuccessSimpleAlreadyExists", func(t *testing.T) {
		// Attempt to upload a simple DAG of height zero, which
		// already happens to exist. The client does not need to
		// provide the object contents. The server should only
		// write a tag into TagStore.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     100,
						SizeBytes: 1 << 20,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0x4f, 0xee, 0xb0, 0x3e, 0xce, 0x69, 0x22, 0x9a,
						0x2d, 0x98, 0x43, 0xf5, 0xfb, 0xf6, 0xa1, 0xf2,
						0x3c, 0x87, 0x25, 0x9a, 0x1a, 0x59, 0xd7, 0x32,
						0x4d, 0xf6, 0x36, 0x35, 0x3a, 0xd9, 0xa6, 0xb9,
						// Size in bytes.
						0x05, 0x00, 0x00,
						// Height.
						0x00,
						// Degree.
						0x00, 0x00,
						// Maximum total parents size in bytes.
						0x00, 0x00,
					},
					RootTag: dag_pb.UploadDagsRequest_InitiateDag_Tag_builder{
						Key: tag_pb.Key_builder{
							SignaturePublicKey: []byte{
								// PKIX header.
								0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65,
								0x70, 0x03, 0x21, 0x00,
								// Ed25519 public key.
								0x05, 0x68, 0xa7, 0xfe, 0x82, 0x5a, 0xda, 0x72,
								0x37, 0x0b, 0x8e, 0xc5, 0x17, 0x33, 0xf4, 0x7b,
								0x08, 0x81, 0x18, 0xb4, 0xd4, 0xd9, 0x3c, 0x69,
								0x24, 0x7e, 0x14, 0x10, 0x69, 0x15, 0x93, 0x4a,
							},
							Hash: []byte{
								0xd0, 0xb7, 0x0d, 0xf9, 0x49, 0x8e, 0x1a, 0xdb,
								0xdc, 0x10, 0xb9, 0xf5, 0xfc, 0xe9, 0xc4, 0x84,
								0xf4, 0xc0, 0x8e, 0x2b, 0x39, 0xb6, 0x9d, 0xc2,
								0x17, 0x19, 0x74, 0x0c, 0xbb, 0x61, 0xff, 0x66,
							},
						}.Build(),
						Timestamp: &timestamppb.Timestamp{Seconds: 1762241583},
						Signature: []byte{
							0x66, 0x88, 0x42, 0x47, 0x62, 0x4f, 0xb7, 0x91,
							0x5d, 0x56, 0x03, 0x3c, 0xf9, 0x8f, 0x39, 0xcd,
							0x8f, 0xed, 0x24, 0x1e, 0x25, 0x38, 0xeb, 0x5a,
							0xd2, 0x11, 0x30, 0x92, 0xbb, 0x02, 0x38, 0x51,
							0xab, 0x3e, 0xb2, 0x0f, 0x8d, 0x8d, 0xc3, 0xe8,
							0x18, 0x56, 0x68, 0x2e, 0xe3, 0x70, 0x17, 0x93,
							0x45, 0x6d, 0xbc, 0xdf, 0xfa, 0xda, 0xdd, 0xc0,
							0x29, 0x0c, 0xa5, 0x15, 0x08, 0xe8, 0x6d, 0x09,
						},
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait }).
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeTag: dag_pb.UploadDagsResponse_FinalizeTag_builder{
					RootReferenceIndex: 0,
				}.Build(),
			}.Build())),
		)
		// As the lease of the object is due for renewal, the
		// tag should be enqueued once it has been written.
		namespace := object.Namespace{
			InstanceName:    util.Must(object.NewInstanceName("hello/world")),
			ReferenceFormat: object.SHA256V1ReferenceFormat,
		}
		key := tag.Key{
			SignaturePublicKey: [...]byte{
				0x05, 0x68, 0xa7, 0xfe, 0x82, 0x5a, 0xda, 0x72,
				0x37, 0x0b, 0x8e, 0xc5, 0x17, 0x33, 0xf4, 0x7b,
				0x08, 0x81, 0x18, 0xb4, 0xd4, 0xd9, 0x3c, 0x69,
				0x24, 0x7e, 0x14, 0x10, 0x69, 0x15, 0x93, 0x4a,
			},
			Hash: [...]byte{
				0xd0, 0xb7, 0x0d, 0xf9, 0x49, 0x8e, 0x1a, 0xdb,
				0xdc, 0x10, 0xb9, 0xf5, 0xfc, 0xe9, 0xc4, 0x84,
				0xf4, 0xc0, 0x8e, 0x2b, 0x39, 0xb6, 0x9d, 0xc2,
				0x17, 0x19, 0x74, 0x0c, 0xbb, 0x61, 0xff, 0x66,
			},
		}
		signedValue := tag.SignedValue{
			Value: tag.Value{
				Reference: object.MustNewSHA256V1LocalReference("4feeb03ece69229a2d9843f5fbf6a1f23c87259a1a59d7324df636353ad9a6b9", 5, 0, 0, 0),
				Timestamp: time.Unix(1762241583, 0).UTC(),
			},
			Signature: [...]byte{
				0x66, 0x88, 0x42, 0x47, 0x62, 0x4f, 0xb7, 0x91,
				0x5d, 0x56, 0x03, 0x3c, 0xf9, 0x8f, 0x39, 0xcd,
				0x8f, 0xed, 0x24, 0x1e, 0x25, 0x38, 0xeb, 0x5a,
				0xd2, 0x11, 0x30, 0x92, 0xbb, 0x02, 0x38, 0x51,
				0xab, 0x3e, 0xb2, 0x0f, 0x8d, 0x8d, 0xc3, 0xe8,
				0x18, 0x56, 0x68, 0x2e, 0xe3, 0x70, 0x17, 0x93,
				0x45, 0x6d, 0xbc, 0xdf, 0xfa, 0xda, 0xdd, 0xc0,
				0x29, 0x0c, 0xa5, 0x15, 0x08, 0xe8, 0x6d, 0x09,
			},
		}
		gomock.InOrder(
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "4feeb03ece69229a2d9843f5fbf6a1f23c87259a1a59d7324df636353ad9a6b9", 5, 0, 0, 0), nil, nil, false, false).
				Return(object.UploadObjectComplete[any]{Lease: "Lease", RenewalDue: true}, nil),
			tagUpdater.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, "Lease").DoAndReturn(returnProvidedSignedValue),
			leaseRenewalQueue.EXPECT().EnqueueLeaseRenewal(namespace, key, signedValue),
		)

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("SuccessSimpleDoesNotExist", func(t *testing.T) {
		// Attempt to upload a simple DAG that does not exist
		// yet. The client should be requested to upload the
		// DAG's contents.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait1 := make(chan struct{})
		wait2 := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     100,
						SizeBytes: 1 << 20,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0x64, 0xec, 0x88, 0xca, 0x00, 0xb2, 0x68, 0xe5,
						0xba, 0x1a, 0x35, 0x67, 0x8a, 0x1b, 0x53, 0x16,
						0xd2, 0x12, 0xf4, 0xf3, 0x66, 0xb2, 0x47, 0x72,
						0x32, 0x53, 0x4a, 0x8a, 0xec, 0xa3, 0x7f, 0x3c,
						// Size in bytes.
						0x0b, 0x00, 0x00,
						// Height.
						0x00,
						// Degree.
						0x00, 0x00,
						// Maximum total parents size in bytes.
						0x00, 0x00,
					},
					RootTag: dag_pb.UploadDagsRequest_InitiateDag_Tag_builder{
						Key: tag_pb.Key_builder{
							SignaturePublicKey: []byte{
								// PKIX header.
								0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65,
								0x70, 0x03, 0x21, 0x00,
								// Ed25519 public key.
								0x04, 0x2a, 0x5f, 0xab, 0x95, 0xc4, 0xd2, 0xff,
								0x5d, 0x8e, 0x84, 0x38, 0x25, 0xa7, 0xc9, 0x94,
								0x46, 0x8a, 0xd0, 0xf1, 0x78, 0x98, 0x0f, 0x9e,
								0x87, 0x74, 0x34, 0xef, 0x19, 0x1e, 0xa6, 0x3a,
							},
							Hash: []byte{
								0x54, 0xb7, 0x53, 0x2a, 0x71, 0xca, 0xac, 0xf7,
								0xd9, 0x96, 0xfb, 0x3b, 0x80, 0x6b, 0xb4, 0x1d,
								0x59, 0x57, 0xa4, 0xf8, 0x5b, 0x9f, 0x5a, 0xc0,
								0xa0, 0xeb, 0x18, 0xd1, 0x9c, 0x63, 0xbc, 0xab,
							},
						}.Build(),
						Timestamp: &timestamppb.Timestamp{Seconds: 1762241722},
						Signature: []byte{
							0x9b, 0x67, 0x94, 0x30, 0xa9, 0x51, 0xec, 0x6a,
							0x7a, 0x71, 0x6d, 0x94, 0x4d, 0x9d, 0x3d, 0xee,
							0xda, 0x0b, 0xa0, 0x5e, 0x7c, 0x0e, 0x4c, 0xf9,
							0x20, 0xdd, 0x34, 0x07, 0xff, 0x30, 0x84, 0x16,
							0x3d, 0xa3, 0x9d, 0x52, 0x94, 0x71, 0xa0, 0x28,
							0xfd, 0xff, 0xb1, 0xcc, 0x48, 0xce, 0x3b, 0x54,
							0x73, 0x25, 0x2c, 0x0b, 0xec, 0xe9, 0x4e, 0x37,
							0x90, 0x1d, 0x1c, 0x30, 0x87, 0xa1, 0x8a, 0x06,
						},
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait1 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 0,
						ObjectContents:       []byte("Hello world"),
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait2 }).
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait1) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait2) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeTag: dag_pb.UploadDagsResponse_FinalizeTag_builder{
					RootReferenceIndex: 0,
				}.Build(),
			}.Build())),
		)
		gomock.InOrder(
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "64ec88ca00b268e5ba1a35678a1b5316d212f4f366b2477232534a8aeca37f3c", 11, 0, 0, 0), nil, nil, false, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "64ec88ca00b268e5ba1a35678a1b5316d212f4f366b2477232534a8aeca37f3c", 11, 0, 0, 0), gomock.Any(), gomock.Len(0), false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					require.Equal(t, object.MustNewSHA256V1LocalReference("64ec88ca00b268e5ba1a35678a1b5316d212f4f366b2477232534a8aeca37f3c", 11, 0, 0, 0), contents.GetLocalReference())
					require.Equal(t, []byte("Hello world"), contents.GetPayload())
				}).
				Return(object.UploadObjectComplete[any]{Lease: "Lease"}, nil),
			tagUpdater.EXPECT().UpdateTag(
				gomock.Any(),
				object.Namespace{
					InstanceName:    util.Must(object.NewInstanceName("hello/world")),
					ReferenceFormat: object.SHA256V1ReferenceFormat,
				},
				tag.Key{
					SignaturePublicKey: [...]byte{
						0x04, 0x2a, 0x5f, 0xab, 0x95, 0xc4, 0xd2, 0xff,
						0x5d, 0x8e, 0x84, 0x38, 0x25, 0xa7, 0xc9, 0x94,
						0x46, 0x8a, 0xd0, 0xf1, 0x78, 0x98, 0x0f, 0x9e,
						0x87, 0x74, 0x34, 0xef, 0x19, 0x1e, 0xa6, 0x3a,
					},
					Hash: [...]byte{
						0x54, 0xb7, 0x53, 0x2a, 0x71, 0xca, 0xac, 0xf7,
						0xd9, 0x96, 0xfb, 0x3b, 0x80, 0x6b, 0xb4, 0x1d,
						0x59, 0x57, 0xa4, 0xf8, 0x5b, 0x9f, 0x5a, 0xc0,
						0xa0, 0xeb, 0x18, 0xd1, 0x9c, 0x63, 0xbc, 0xab,
					},
				},
				tag.SignedValue{
					Value: tag.Value{
						Reference: object.MustNewSHA256V1LocalReference("64ec88ca00b268e5ba1a35678a1b5316d212f4f366b2477232534a8aeca37f3c", 11, 0, 0, 0),
						Timestamp: time.Unix(1762241722, 0).UTC(),
					},
					Signature: [...]byte{
						0x9b, 0x67, 0x94, 0x30, 0xa9, 0x51, 0xec, 0x6a,
						0x7a, 0x71, 0x6d, 0x94, 0x4d, 0x9d, 0x3d, 0xee,
						0xda, 0x0b, 0xa0, 0x5e, 0x7c, 0x0e, 0x4c, 0xf9,
						0x20, 0xdd, 0x34, 0x07, 0xff, 0x30, 0x84, 0x16,
						0x3d, 0xa3, 0x9d, 0x52, 0x94, 0x71, 0xa0, 0x28,
						0xfd, 0xff, 0xb1, 0xcc, 0x48, 0xce, 0x3b, 0x54,
						0x73, 0x25, 0x2c, 0x0b, 0xec, 0xe9, 0x4e, 0x37,
						0x90, 0x1d, 0x1c, 0x30, 0x87, 0xa1, 0x8a, 0x06,
					},
				},
				"Lease",
			).DoAndReturn(returnProvidedSignedValue),
		)

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("SuccessLeaseRenewal", func(t *testing.T) {
		// If an object is present in storage, but the leases of
		// objects underneath it need to be renewed, the server
		// should traverse into them without involving the
		// client. The client should only receive FinalizeObject
		// for the root object.
		leafReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
		middleContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{leafReference}, []byte("Middle"))
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{middleContents.GetLocalReference()}, []byte("Root"))
		instanceName := util.Must(object.NewInstanceName("hello/world"))

		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: rootContents.GetLocalReference().GetRawReference(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait }).
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait) }),
		)
		gomock.InOrder(
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
				Return(object.UploadObjectIncomplete[any]{
					Contents:                     rootContents,
					WantOutgoingReferencesLeases: []int{0},
				}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), instanceName.WithLocalReference(middleContents.GetLocalReference()), nil, nil, true, false).
				Return(object.UploadObjectIncomplete[any]{
					Contents:                     middleContents,
					WantOutgoingReferencesLeases: []int{0},
				}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), instanceName.WithLocalReference(leafReference), nil, nil, false, false).
				Return(object.UploadObjectComplete[any]{Lease: "Leaf lease"}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), instanceName.WithLocalReference(middleContents.GetLocalReference()), nil, []any{"Leaf lease"}, false, false).
				Return(object.UploadObjectComplete[any]{Lease: "Middle lease"}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, []any{"Middle lease"}, false, false).
				Return(object.UploadObjectComplete[any]{Lease: "Root lease"}, nil),
		)

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("SuccessLeaseExpiredDuringUpload", func(t *testing.T) {
		// If the leases of the children expire before the leases
		// of the root object are updated, the tag is written
		// without a valid lease. It should be enqueued, so that
		// this is corrected.
		leafReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{leafReference}, []byte("Root"))
		namespace := object.Namespace{
			InstanceName:    util.Must(object.NewInstanceName("hello/world")),
			ReferenceFormat: object.SHA256V1ReferenceFormat,
		}
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		key := tag.Key{
			SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
			Hash:               [...]byte{1, 31: 0},
		}
		value := tag.Value{
			Reference: rootContents.GetLocalReference(),
			Timestamp: time.Unix(1000, 0).UTC(),
		}
		signedValue, err := value.Sign(privateKey, key.Hash)
		require.NoError(t, err)

		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: rootContents.GetLocalReference().GetRawReference(),
					RootTag: dag_pb.UploadDagsRequest_InitiateDag_Tag_builder{
						Key:       util.Must(key.ToProto()),
						Timestamp: timestamppb.New(value.Timestamp),
						Signature: signedValue.Signature[:],
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait }).
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeTag: dag_pb.UploadDagsResponse_FinalizeTag_builder{
					RootReferenceIndex: 0,
				}.Build(),
			}.Build())),
		)
		gomock.InOrder(
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), namespace.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
				Return(object.UploadObjectIncomplete[any]{
					Contents:                     rootContents,
					WantOutgoingReferencesLeases: []int{0},
				}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), namespace.WithLocalReference(leafReference), nil, nil, false, false).
				Return(object.UploadObjectComplete[any]{Lease: "Leaf lease"}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), namespace.WithLocalReference(rootContents.GetLocalReference()), nil, []any{"Leaf lease"}, false, false).
				Return(object.UploadObjectIncomplete[any]{
					WantOutgoingReferencesLeases: []int{0},
				}, nil),
			tagUpdater.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, nil).DoAndReturn(returnProvidedSignedValue),
			leaseRenewalQueue.EXPECT().EnqueueLeaseRenewal(namespace, key, signedValue),
		)

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("SuccessRequestObjectChildren", func(t *testing.T) {
		// If an object is present in storage, but an object
		// underneath it is absent, the server should request
		// that the client assigns reference indices to its
		// children, without requesting the object's contents.
		presentChildReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
		absentChildContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, []byte("Absent"))
		children := []object.LocalReference{presentChildReference, absentChildContents.GetLocalReference()}
		presentChildIndex, absentChildIndex := 0, 1
		if bytes.Compare(children[0].GetRawReference(), children[1].GetRawReference()) > 0 {
			children[0], children[1] = children[1], children[0]
			presentChildIndex, absentChildIndex = 1, 0
		}
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, children, []byte("Root"))
		instanceName := util.Must(object.NewInstanceName("hello/world"))

		// Children are assigned reference indices 1 and 2.
		presentChildReferenceIndex := uint64(1 + presentChildIndex)
		absentChildReferenceIndex := uint64(1 + absentChildIndex)

		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait1 := make(chan struct{})
		wait2 := make(chan struct{})
		wait3 := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: rootContents.GetLocalReference().GetRawReference(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait1 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectChildren: dag_pb.UploadDagsRequest_ProvideObjectChildren_builder{
						LowestReferenceIndex: 0,
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait2 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: absentChildReferenceIndex,
						ObjectContents:       []byte("Absent"),
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait3 }).
				Return(nil, io.EOF),
		)

		// The children are processed independently, meaning
		// the order in which messages for them are sent is not
		// deterministic. As the root object only waits for the
		// child that was traversed into, its FinalizeObject
		// message may also be sent before the one of the other
		// child. Like a real client, only close the stream once
		// all reference indices have been finalized.
		var remainingFinalizations sync.WaitGroup
		remainingFinalizations.Add(2)
		go func() {
			remainingFinalizations.Wait()
			close(wait3)
		}()
		sendHandshake := server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
			Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
				MaximumUnfinalizedDagsCount: 5,
			}.Build(),
		}.Build()))
		sendRequestRootChildren := server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
			RequestObjectChildren: dag_pb.UploadDagsResponse_RequestObjectChildren_builder{
				LowestReferenceIndex: 0,
			}.Build(),
		}.Build())).After(sendHandshake).Do(func(response *dag_pb.UploadDagsResponse) { close(wait1) })
		server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
			FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
				LowestReferenceIndex: presentChildReferenceIndex,
			}.Build(),
		}.Build())).After(sendRequestRootChildren).Do(func(response *dag_pb.UploadDagsResponse) { remainingFinalizations.Done() })
		sendRequestAbsentChild := server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
			RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
				LowestReferenceIndex: absentChildReferenceIndex,
			}.Build(),
		}.Build())).After(sendRequestRootChildren).Do(func(response *dag_pb.UploadDagsResponse) { close(wait2) })
		sendFinalizeAbsentChild := server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
			FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
				LowestReferenceIndex: absentChildReferenceIndex,
			}.Build(),
		}.Build())).After(sendRequestAbsentChild)
		server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
			FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
				LowestReferenceIndex: 0,
			}.Build(),
		}.Build())).After(sendFinalizeAbsentChild).Do(func(response *dag_pb.UploadDagsResponse) { remainingFinalizations.Done() })

		// The server first traverses into the child whose lease
		// needs to be renewed, without involving the client.
		// Only after determining that it is absent, the client
		// is requested to assign reference indices to the
		// children of the root object.
		checkRoot := objectUploader.EXPECT().
			UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     rootContents,
				WantOutgoingReferencesLeases: []int{absentChildIndex},
			}, nil)
		checkAbsentChild := objectUploader.EXPECT().
			UploadObject(gomock.Any(), instanceName.WithLocalReference(absentChildContents.GetLocalReference()), nil, nil, false, false).
			Return(object.UploadObjectMissing[any]{}, nil).
			After(checkRoot)
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), instanceName.WithLocalReference(presentChildReference), nil, nil, false, false).
			Return(object.UploadObjectComplete[any]{Lease: "Present child lease"}, nil).
			After(checkAbsentChild)
		putAbsentChild := objectUploader.EXPECT().
			UploadObject(gomock.Any(), instanceName.WithLocalReference(absentChildContents.GetLocalReference()), gomock.Any(), gomock.Len(0), false, false).
			Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
				require.Equal(t, []byte("Absent"), contents.GetPayload())
			}).
			Return(object.UploadObjectComplete[any]{Lease: "Absent child lease"}, nil).
			After(checkAbsentChild)

		// The root object is already present in storage. Only
		// the lease of the child that was traversed into needs
		// to be updated.
		rootLeases := []any{nil, nil}
		rootLeases[absentChildIndex] = "Absent child lease"
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, rootLeases, false, false).
			Return(object.UploadObjectComplete[any]{Lease: "Root lease"}, nil).
			After(putAbsentChild)

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("ClientCancelation", func(t *testing.T) {
		// If the client wants to cancel the upload of a given
		// DAG without terminating the request entirely, it can
		// leave ObjectContents unset. This should cause
		// FinalizeObject to contain a CANCELLED error.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     100,
						SizeBytes: 1 << 20,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0x20, 0x7c, 0xef, 0xdb, 0xee, 0x02, 0xec, 0xe5,
						0xb6, 0x44, 0xdd, 0xc2, 0x78, 0x36, 0x28, 0x22,
						0xe6, 0xf5, 0x17, 0xdf, 0x8b, 0xbe, 0x3d, 0xe0,
						0xbc, 0x11, 0xfe, 0xe7, 0x72, 0x58, 0x1b, 0xea,
						// Size in bytes.
						0xf1, 0x00, 0x00,
						// Height.
						0x00,
						// Degree.
						0x00, 0x00,
						// Maximum total parents size in bytes.
						0x00, 0x00,
					},
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 0,
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 0,
					Status:               status.New(codes.Canceled, "Client canceled upload of object").Proto(),
				}.Build(),
			}.Build())),
		)
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "207cefdbee02ece5b644ddc278362822e6f517df8bbe3de0bc11fee772581bea", 241, 0, 0, 0), nil, nil, false, false).
			Return(object.UploadObjectMissing[any]{}, nil)

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("ChecksumMismatch", func(t *testing.T) {
		// The server should validate the checksum of any data
		// that is uploaded. Any mismatches should be a hard
		// error that immediately terminate the transmission, as
		// there is no graceful way we can recover from this.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     100,
						SizeBytes: 1 << 20,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0x00, 0xef, 0xce, 0x81, 0x7c, 0xc6, 0x81, 0xdf,
						0xe9, 0xca, 0xa0, 0x81, 0xc7, 0xbf, 0x41, 0x2e,
						0xfa, 0x02, 0xb9, 0x18, 0xb6, 0xcb, 0x8c, 0x8c,
						0xab, 0x53, 0x73, 0xfc, 0x96, 0x88, 0x0a, 0x47,
						// Size in bytes.
						0x2e, 0x00, 0x00,
						// Height.
						0x00,
						// Degree.
						0x00, 0x00,
						// Maximum total parents size in bytes.
						0x00, 0x00,
					},
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 0,
						ObjectContents:       []byte("This data does not match the provided checksum"),
					}.Build(),
				}.Build(), nil),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait) }),
		)
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "00efce817cc681dfe9caa081c7bf412efa02b918b6cb8c8cab5373fc96880a47", 46, 0, 0, 0), nil, nil, false, false).
			Return(object.UploadObjectMissing[any]{}, nil)

		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Invalid contents for object with reference SHA256=00efce817cc681dfe9caa081c7bf412efa02b918b6cb8c8cab5373fc96880a47:S=46:H=0:D=0:M=0: Data has SHA-256 hash 241491f78c0a90c8ed711402bef696824eb83edc214586d449b289fccecce32d, while 00efce817cc681dfe9caa081c7bf412efa02b918b6cb8c8cab5373fc96880a47 was expected"),
			uploaderServer.UploadDags(server),
		)
	})

	t.Run("LimitedMaximimUnfinalizedParents", func(t *testing.T) {
		// Upload a DAG having the following shape, where the
		// numbers correspond with the reference indices:
		//
		//                         0
		//                       / | \
		//                       1 2 3
		//                       | | |
		//                       4 5 6
		//
		// If MaximumUnfinalizedParents{Count,SizeBytes} is set
		// sufficiently small, UploadDags() has no choice but to
		// ingest this DAG depth first. This means that the
		// objects should be requested in the following order:
		//
		//                   0 1 4 2 5 3 6
		//
		// And written to storage in the following order:
		//
		//                   4 1 5 2 6 3 0
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait0 := make(chan struct{})
		wait1 := make(chan struct{})
		wait2 := make(chan struct{})
		wait3 := make(chan struct{})
		wait4 := make(chan struct{})
		wait5 := make(chan struct{})
		wait6 := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     2,
						SizeBytes: 160,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0xe8, 0x2d, 0x79, 0xbe, 0xda, 0xc8, 0x41, 0xc3,
						0x65, 0x92, 0x22, 0xe8, 0xa9, 0xe3, 0x2d, 0x1e,
						0xe3, 0x0d, 0xb6, 0x4c, 0x37, 0xc7, 0xca, 0x7e,
						0xa2, 0x44, 0x53, 0x1d, 0x33, 0x40, 0x76, 0xa5,
						// Size in bytes.
						0x78, 0x00, 0x00,
						// Height.
						0x02,
						// Degree.
						0x03, 0x00,
						// Maximum total parents size in bytes.
						0x28, 0x00,
					},
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait0 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 0,
						ObjectContents: []byte{
							// SHA-256 hash.
							0x0a, 0x2d, 0xf7, 0xd6, 0x23, 0xcd, 0xdd, 0xd4,
							0x5c, 0x7d, 0x8a, 0x7f, 0xbf, 0x80, 0x4e, 0x8f,
							0x9c, 0x80, 0xf7, 0xb1, 0x02, 0x00, 0xe3, 0x62,
							0x34, 0x06, 0xd0, 0x8d, 0x3e, 0xf8, 0x03, 0x79,
							// Size in bytes.
							0x28, 0x00, 0x00,
							// Height.
							0x01,
							// Degree.
							0x01, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,

							// SHA-256 hash.
							0x43, 0xc4, 0x78, 0xf5, 0xae, 0x1c, 0x10, 0xfc,
							0x88, 0x5c, 0x62, 0x45, 0x88, 0x47, 0xe1, 0xab,
							0xc4, 0xf9, 0x9b, 0x5f, 0xd6, 0x6e, 0x92, 0x4f,
							0x42, 0xc1, 0x4b, 0xbe, 0xae, 0xe2, 0xcb, 0x08,
							// Size in bytes.
							0x28, 0x00, 0x00,
							// Height.
							0x01,
							// Degree.
							0x01, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,

							// SHA-256 hash.
							0xcc, 0x38, 0xaa, 0xed, 0x6e, 0xf7, 0x40, 0x3d,
							0xf8, 0xe1, 0xc7, 0xd7, 0x3b, 0xc8, 0xc6, 0x3c,
							0x08, 0x28, 0x49, 0x1a, 0x1b, 0xf3, 0x52, 0x6f,
							0xcf, 0xbc, 0xe6, 0x85, 0xcd, 0xc3, 0xbc, 0x45,
							// Size in bytes.
							0x28, 0x00, 0x00,
							// Height.
							0x01,
							// Degree.
							0x01, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,
						},
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait1 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 1,
						ObjectContents: []byte{
							// SHA-256 hash.
							0xbc, 0x54, 0x1a, 0x4c, 0x77, 0xcb, 0x12, 0x7b,
							0x44, 0x3a, 0xb4, 0xa1, 0x29, 0x5c, 0x96, 0x96,
							0xc1, 0xea, 0xbf, 0x12, 0xb1, 0xc0, 0x3d, 0xa5,
							0xaf, 0x79, 0x0b, 0x7c, 0xdb, 0x3b, 0xf6, 0xb3,
							// Size in bytes.
							0x03, 0x00, 0x00,
							// Height.
							0x00,
							// Degree.
							0x00, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,
						},
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait4 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 4,
						ObjectContents:       []byte("Baz"),
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait2 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 2,
						ObjectContents: []byte{
							// SHA-256 hash.
							0x1c, 0xbe, 0xc7, 0x37, 0xf8, 0x63, 0xe4, 0x92,
							0x2c, 0xee, 0x63, 0xcc, 0x2e, 0xbb, 0xfa, 0xaf,
							0xcd, 0x1c, 0xff, 0x8b, 0x79, 0x0d, 0x8c, 0xfd,
							0x2e, 0x6a, 0x5d, 0x55, 0x0b, 0x64, 0x8a, 0xfa,
							// Size in bytes.
							0x03, 0x00, 0x00,
							// Height.
							0x00,
							// Degree.
							0x00, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,
						},
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait5 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 5,
						ObjectContents:       []byte("Foo"),
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait3 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 3,
						ObjectContents: []byte{
							// SHA-256 hash.
							0x95, 0xd6, 0x4c, 0xac, 0xce, 0x0f, 0x0e, 0x5b,
							0x0d, 0x1b, 0x84, 0x38, 0x62, 0xf0, 0xac, 0xcf,
							0xad, 0xb7, 0x87, 0xa4, 0xca, 0xbb, 0x8a, 0x88,
							0xf7, 0xf1, 0x69, 0x4e, 0xa2, 0x32, 0xa5, 0xfc,
							// Size in bytes.
							0x03, 0x00, 0x00,
							// Height.
							0x00,
							// Degree.
							0x00, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,
						},
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait6 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 6,
						ObjectContents:       []byte("Bar"),
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait0) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 1,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait1) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 4,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait4) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 4,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 1,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 2,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait2) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 5,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait5) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 2,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 3,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait3) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 6,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait6) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 6,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 3,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())),
		)
		gomock.InOrder(
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "e82d79bedac841c3659222e8a9e32d1ee30db64c37c7ca7ea244531d334076a5", 120, 2, 3, 40), nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "0a2df7d623cdddd45c7d8a7fbf804e8f9c80f7b10200e3623406d08d3ef80379", 40, 1, 1, 0), nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "bc541a4c77cb127b443ab4a1295c9696c1eabf12b1c03da5af790b7cdb3bf6b3", 3, 0, 0, 0), nil, nil, false, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "bc541a4c77cb127b443ab4a1295c9696c1eabf12b1c03da5af790b7cdb3bf6b3", 3, 0, 0, 0), gomock.Any(), gomock.Len(0), false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					require.Equal(t, object.MustNewSHA256V1LocalReference("bc541a4c77cb127b443ab4a1295c9696c1eabf12b1c03da5af790b7cdb3bf6b3", 3, 0, 0, 0), contents.GetLocalReference())
					require.Equal(t, []byte("Baz"), contents.GetPayload())
				}).
				Return(object.UploadObjectComplete[any]{Lease: "Lease 4"}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "0a2df7d623cdddd45c7d8a7fbf804e8f9c80f7b10200e3623406d08d3ef80379", 40, 1, 1, 0), gomock.Any(), []any{"Lease 4"}, false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					require.Equal(t, object.MustNewSHA256V1LocalReference("0a2df7d623cdddd45c7d8a7fbf804e8f9c80f7b10200e3623406d08d3ef80379", 40, 1, 1, 0), contents.GetLocalReference())
					require.Equal(t, object.MustNewSHA256V1LocalReference("bc541a4c77cb127b443ab4a1295c9696c1eabf12b1c03da5af790b7cdb3bf6b3", 3, 0, 0, 0), contents.GetOutgoingReference(0))
					require.Empty(t, contents.GetPayload())
				}).
				Return(object.UploadObjectComplete[any]{Lease: "Lease 1"}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "43c478f5ae1c10fc885c62458847e1abc4f99b5fd66e924f42c14bbeaee2cb08", 40, 1, 1, 0), nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "1cbec737f863e4922cee63cc2ebbfaafcd1cff8b790d8cfd2e6a5d550b648afa", 3, 0, 0, 0), nil, nil, false, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "1cbec737f863e4922cee63cc2ebbfaafcd1cff8b790d8cfd2e6a5d550b648afa", 3, 0, 0, 0), gomock.Any(), gomock.Len(0), false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					require.Equal(t, object.MustNewSHA256V1LocalReference("1cbec737f863e4922cee63cc2ebbfaafcd1cff8b790d8cfd2e6a5d550b648afa", 3, 0, 0, 0), contents.GetLocalReference())
					require.Equal(t, []byte("Foo"), contents.GetPayload())
				}).
				Return(object.UploadObjectComplete[any]{Lease: "Lease 5"}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "43c478f5ae1c10fc885c62458847e1abc4f99b5fd66e924f42c14bbeaee2cb08", 40, 1, 1, 0), gomock.Any(), []any{"Lease 5"}, false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					require.Equal(t, object.MustNewSHA256V1LocalReference("43c478f5ae1c10fc885c62458847e1abc4f99b5fd66e924f42c14bbeaee2cb08", 40, 1, 1, 0), contents.GetLocalReference())
					require.Equal(t, object.MustNewSHA256V1LocalReference("1cbec737f863e4922cee63cc2ebbfaafcd1cff8b790d8cfd2e6a5d550b648afa", 3, 0, 0, 0), contents.GetOutgoingReference(0))
					require.Empty(t, contents.GetPayload())
				}).
				Return(object.UploadObjectComplete[any]{Lease: "Lease 2"}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "cc38aaed6ef7403df8e1c7d73bc8c63c0828491a1bf3526fcfbce685cdc3bc45", 40, 1, 1, 0), nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "95d64cacce0f0e5b0d1b843862f0accfadb787a4cabb8a88f7f1694ea232a5fc", 3, 0, 0, 0), nil, nil, false, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "95d64cacce0f0e5b0d1b843862f0accfadb787a4cabb8a88f7f1694ea232a5fc", 3, 0, 0, 0), gomock.Any(), gomock.Len(0), false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					require.Equal(t, object.MustNewSHA256V1LocalReference("95d64cacce0f0e5b0d1b843862f0accfadb787a4cabb8a88f7f1694ea232a5fc", 3, 0, 0, 0), contents.GetLocalReference())
					require.Equal(t, []byte("Bar"), contents.GetPayload())
				}).
				Return(object.UploadObjectComplete[any]{Lease: "Lease 6"}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "cc38aaed6ef7403df8e1c7d73bc8c63c0828491a1bf3526fcfbce685cdc3bc45", 40, 1, 1, 0), gomock.Any(), []any{"Lease 6"}, false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					require.Equal(t, object.MustNewSHA256V1LocalReference("cc38aaed6ef7403df8e1c7d73bc8c63c0828491a1bf3526fcfbce685cdc3bc45", 40, 1, 1, 0), contents.GetLocalReference())
					require.Equal(t, object.MustNewSHA256V1LocalReference("95d64cacce0f0e5b0d1b843862f0accfadb787a4cabb8a88f7f1694ea232a5fc", 3, 0, 0, 0), contents.GetOutgoingReference(0))
					require.Empty(t, contents.GetPayload())
				}).
				Return(object.UploadObjectComplete[any]{Lease: "Lease 3"}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "e82d79bedac841c3659222e8a9e32d1ee30db64c37c7ca7ea244531d334076a5", 120, 2, 3, 40), gomock.Any(), []any{"Lease 1", "Lease 2", "Lease 3"}, false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					require.Equal(t, object.MustNewSHA256V1LocalReference("e82d79bedac841c3659222e8a9e32d1ee30db64c37c7ca7ea244531d334076a5", 120, 2, 3, 40), contents.GetLocalReference())
					require.Equal(t, object.MustNewSHA256V1LocalReference("0a2df7d623cdddd45c7d8a7fbf804e8f9c80f7b10200e3623406d08d3ef80379", 40, 1, 1, 0), contents.GetOutgoingReference(0))
					require.Equal(t, object.MustNewSHA256V1LocalReference("43c478f5ae1c10fc885c62458847e1abc4f99b5fd66e924f42c14bbeaee2cb08", 40, 1, 1, 0), contents.GetOutgoingReference(1))
					require.Equal(t, object.MustNewSHA256V1LocalReference("cc38aaed6ef7403df8e1c7d73bc8c63c0828491a1bf3526fcfbce685cdc3bc45", 40, 1, 1, 0), contents.GetOutgoingReference(2))
					require.Empty(t, contents.GetPayload())
				}).
				Return(object.UploadObjectComplete[any]{Lease: "Lease 0"}, nil),
		)

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("LimitedMaximimUnfinalizedParentsAllChildrenExist", func(t *testing.T) {
		// The same test as the one above, except that the
		// object store reports that objects 1, 2 and 3 are all
		// already present.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait0 := make(chan struct{})
		wait3 := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     2,
						SizeBytes: 160,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0xe8, 0x2d, 0x79, 0xbe, 0xda, 0xc8, 0x41, 0xc3,
						0x65, 0x92, 0x22, 0xe8, 0xa9, 0xe3, 0x2d, 0x1e,
						0xe3, 0x0d, 0xb6, 0x4c, 0x37, 0xc7, 0xca, 0x7e,
						0xa2, 0x44, 0x53, 0x1d, 0x33, 0x40, 0x76, 0xa5,
						// Size in bytes.
						0x78, 0x00, 0x00,
						// Height.
						0x02,
						// Degree.
						0x03, 0x00,
						// Maximum total parents size in bytes.
						0x28, 0x00,
					},
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait0 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 0,
						ObjectContents: []byte{
							// SHA-256 hash.
							0x0a, 0x2d, 0xf7, 0xd6, 0x23, 0xcd, 0xdd, 0xd4,
							0x5c, 0x7d, 0x8a, 0x7f, 0xbf, 0x80, 0x4e, 0x8f,
							0x9c, 0x80, 0xf7, 0xb1, 0x02, 0x00, 0xe3, 0x62,
							0x34, 0x06, 0xd0, 0x8d, 0x3e, 0xf8, 0x03, 0x79,
							// Size in bytes.
							0x28, 0x00, 0x00,
							// Height.
							0x01,
							// Degree.
							0x01, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,

							// SHA-256 hash.
							0x43, 0xc4, 0x78, 0xf5, 0xae, 0x1c, 0x10, 0xfc,
							0x88, 0x5c, 0x62, 0x45, 0x88, 0x47, 0xe1, 0xab,
							0xc4, 0xf9, 0x9b, 0x5f, 0xd6, 0x6e, 0x92, 0x4f,
							0x42, 0xc1, 0x4b, 0xbe, 0xae, 0xe2, 0xcb, 0x08,
							// Size in bytes.
							0x28, 0x00, 0x00,
							// Height.
							0x01,
							// Degree.
							0x01, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,

							// SHA-256 hash.
							0xcc, 0x38, 0xaa, 0xed, 0x6e, 0xf7, 0x40, 0x3d,
							0xf8, 0xe1, 0xc7, 0xd7, 0x3b, 0xc8, 0xc6, 0x3c,
							0x08, 0x28, 0x49, 0x1a, 0x1b, 0xf3, 0x52, 0x6f,
							0xcf, 0xbc, 0xe6, 0x85, 0xcd, 0xc3, 0xbc, 0x45,
							// Size in bytes.
							0x28, 0x00, 0x00,
							// Height.
							0x01,
							// Degree.
							0x01, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,
						},
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait3 }).
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait0) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 1,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 2,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 3,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait3) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())),
		)
		gomock.InOrder(
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "e82d79bedac841c3659222e8a9e32d1ee30db64c37c7ca7ea244531d334076a5", 120, 2, 3, 40), nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "0a2df7d623cdddd45c7d8a7fbf804e8f9c80f7b10200e3623406d08d3ef80379", 40, 1, 1, 0), nil, nil, true, false).
				Return(object.UploadObjectComplete[any]{
					Lease: "Lease 1",
				}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "43c478f5ae1c10fc885c62458847e1abc4f99b5fd66e924f42c14bbeaee2cb08", 40, 1, 1, 0), nil, nil, true, false).
				Return(object.UploadObjectComplete[any]{
					Lease: "Lease 2",
				}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "cc38aaed6ef7403df8e1c7d73bc8c63c0828491a1bf3526fcfbce685cdc3bc45", 40, 1, 1, 0), nil, nil, true, false).
				Return(object.UploadObjectComplete[any]{
					Lease: "Lease 3",
				}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "e82d79bedac841c3659222e8a9e32d1ee30db64c37c7ca7ea244531d334076a5", 120, 2, 3, 40), gomock.Any(), []any{"Lease 1", "Lease 2", "Lease 3"}, false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					require.Equal(t, object.MustNewSHA256V1LocalReference("e82d79bedac841c3659222e8a9e32d1ee30db64c37c7ca7ea244531d334076a5", 120, 2, 3, 40), contents.GetLocalReference())
					require.Equal(t, object.MustNewSHA256V1LocalReference("0a2df7d623cdddd45c7d8a7fbf804e8f9c80f7b10200e3623406d08d3ef80379", 40, 1, 1, 0), contents.GetOutgoingReference(0))
					require.Equal(t, object.MustNewSHA256V1LocalReference("43c478f5ae1c10fc885c62458847e1abc4f99b5fd66e924f42c14bbeaee2cb08", 40, 1, 1, 0), contents.GetOutgoingReference(1))
					require.Equal(t, object.MustNewSHA256V1LocalReference("cc38aaed6ef7403df8e1c7d73bc8c63c0828491a1bf3526fcfbce685cdc3bc45", 40, 1, 1, 0), contents.GetOutgoingReference(2))
					require.Empty(t, contents.GetPayload())
				}).
				Return(object.UploadObjectComplete[any]{Lease: "Lease 0"}, nil),
		)

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("DeepClientCancelation", func(t *testing.T) {
		// If cancelations occur deep inside of a DAG, the error
		// should still be propagated up the chain of
		// FinalizeObject messages. Parent objects should not be
		// written into object.Store.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait0 := make(chan struct{})
		wait1 := make(chan struct{})
		wait2 := make(chan struct{})
		wait3 := make(chan struct{})
		wait4 := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     2,
						SizeBytes: 160,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0xe0, 0xe4, 0x74, 0x85, 0xb1, 0xa2, 0x64, 0x8a,
						0xfb, 0xc1, 0x3e, 0x80, 0xa2, 0x78, 0x47, 0xe8,
						0xaf, 0x72, 0xc8, 0x18, 0x4f, 0x19, 0x6f, 0x87,
						0x6d, 0xd2, 0x36, 0xe3, 0xc9, 0xe1, 0x95, 0xdc,
						// Size in bytes.
						0x78, 0x00, 0x00,
						// Height.
						0x02,
						// Degree.
						0x03, 0x00,
						// Maximum total parents size in bytes.
						0x28, 0x00,
					},
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait0 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 0,
						ObjectContents: []byte{
							// SHA-256 hash.
							0x8e, 0x97, 0x60, 0xca, 0x1e, 0x21, 0xd7, 0x2d,
							0xb3, 0x57, 0xcf, 0xc8, 0xc7, 0x49, 0x6b, 0xd2,
							0xcb, 0x91, 0x4e, 0xb4, 0x00, 0x20, 0xf9, 0x28,
							0xd2, 0x7e, 0xcc, 0xd6, 0xbd, 0xc8, 0xfe, 0x9c,
							// Size in bytes.
							0x28, 0x00, 0x00,
							// Height.
							0x01,
							// Degree.
							0x01, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,

							// SHA-256 hash.
							0x9b, 0xab, 0x46, 0x92, 0xa0, 0xfd, 0x9e, 0x9f,
							0xe8, 0x9e, 0x6e, 0x2e, 0xea, 0xe5, 0xa3, 0xdd,
							0x2d, 0x8d, 0xcf, 0xc3, 0x18, 0x0d, 0xae, 0x50,
							0xc0, 0x08, 0x6b, 0xde, 0x9d, 0xde, 0x0e, 0xe3,
							// Size in bytes.
							0x28, 0x00, 0x00,
							// Height.
							0x01,
							// Degree.
							0x01, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,

							// SHA-256 hash.
							0xa1, 0x19, 0xb9, 0x81, 0x1b, 0x67, 0x6d, 0x8b,
							0x70, 0xce, 0xe0, 0x97, 0xcd, 0x03, 0xc9, 0xdf,
							0xa3, 0x55, 0x4f, 0x7a, 0xfa, 0x8e, 0x0f, 0xe2,
							0x85, 0x06, 0x87, 0x84, 0x28, 0xb6, 0xd4, 0x80,
							// Size in bytes.
							0x28, 0x00, 0x00,
							// Height.
							0x01,
							// Degree.
							0x01, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,
						},
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait1 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 1,
						ObjectContents: []byte{
							// SHA-256 hash.
							0xed, 0x32, 0x2e, 0xda, 0xa7, 0x90, 0xee, 0xed,
							0xae, 0x11, 0x61, 0x9e, 0xce, 0xaf, 0x20, 0x98,
							0x1f, 0x74, 0xe5, 0xf2, 0xa7, 0x07, 0x1f, 0x53,
							0x65, 0x59, 0x70, 0x89, 0xd3, 0x49, 0xbe, 0x14,
							// Size in bytes.
							0x20, 0x17, 0x00,
							// Height.
							0x00,
							// Degree.
							0x00, 0x00,
							// Maximum total parents size in bytes.
							0x00, 0x00,
						},
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait4 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 4,
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait2 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 2,
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait3 }).
				Return(dag_pb.UploadDagsRequest_builder{
					ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
						LowestReferenceIndex: 3,
					}.Build(),
				}.Build(), nil),
			server.EXPECT().Recv().
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait0) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 1,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait1) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 4,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait4) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 4,
					Status:               status.New(codes.Canceled, "Client canceled upload of object").Proto(),
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 1,
					Status:               status.New(codes.Canceled, "One or more child objects were not uploaded successfully").Proto(),
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 2,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait2) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 2,
					Status:               status.New(codes.Canceled, "Client canceled upload of object").Proto(),
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 3,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait3) }),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 3,
					Status:               status.New(codes.Canceled, "Client canceled upload of object").Proto(),
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 0,
					Status:               status.New(codes.Canceled, "One or more child objects were not uploaded successfully").Proto(),
				}.Build(),
			}.Build())),
		)
		gomock.InOrder(
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "e0e47485b1a2648afbc13e80a27847e8af72c8184f196f876dd236e3c9e195dc", 120, 2, 3, 40), nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "8e9760ca1e21d72db357cfc8c7496bd2cb914eb40020f928d27eccd6bdc8fe9c", 40, 1, 1, 0), nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "ed322edaa790eeedae11619eceaf20981f74e5f2a7071f5365597089d349be14", 5920, 0, 0, 0), nil, nil, false, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "9bab4692a0fd9e9fe89e6e2eeae5a3dd2d8dcfc3180dae50c0086bde9dde0ee3", 40, 1, 1, 0), nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil),
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "a119b9811b676d8b70cee097cd03c9dfa3554f7afa8e0fe28506878428b6d480", 40, 1, 1, 0), nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil),
		)

		require.NoError(t, uploaderServer.UploadDags(server))
	})

	t.Run("PrematureCloseBeforeRequestObjectContents", func(t *testing.T) {
		// Even though it's valid for clients to close the
		// stream for sending before receiving the final
		// FinalizeObject or FinalizeTag messages, they are not
		// permitted to close it if they may still receive one
		// or more RequestObjectContents messages. Those might
		// still necessitate the client to send the contents of
		// an object.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     0,
						SizeBytes: 0,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0x6a, 0x91, 0xfa, 0x7c, 0xe8, 0xf8, 0x87, 0xce,
						0xf3, 0x28, 0xb3, 0xf6, 0xc5, 0x48, 0x9d, 0xb7,
						0xd4, 0x00, 0x95, 0xae, 0x39, 0xa8, 0x08, 0x9a,
						0x6d, 0x7d, 0x68, 0x62, 0xb3, 0x4d, 0xe9, 0x4c,
						// Size in bytes.
						0x2a, 0x00, 0x00,
						// Height.
						0x00,
						// Degree.
						0x00, 0x00,
						// Maximum total parents size in bytes.
						0x00, 0x00,
					},
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait }).
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			// Closing the stream prematurely causes the
			// existence check to be canceled. The server
			// may report this to the client before it
			// notices that the request is being torn down.
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
					LowestReferenceIndex: 0,
					Status:               status.New(codes.Canceled, "Request canceled").Proto(),
				}.Build(),
			}.Build())).MaxTimes(1),
		)
		gomock.InOrder(
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "6a91fa7ce8f887cef328b3f6c5489db7d40095ae39a8089a6d7d6862b34de94c", 42, 0, 0, 0), nil, nil, false, false).
				Do(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) {
					close(wait)
					<-ctx.Done()
				}).
				Return(nil, status.Error(codes.Canceled, "Request canceled")),
		)

		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Client closed the request, even though the server had neither requested nor finalized 1 objects, had 0 object request messages queued, and was waiting for the contents of 0 objects from the client"),
			uploaderServer.UploadDags(server),
		)
	})

	t.Run("PrematureCloseAfterRequestObjectContents", func(t *testing.T) {
		// Similar to the above, the client may not close the
		// stream for sending if the server is waiting for the
		// client to send one or more ProvideObjectContents
		// messages.
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: object_pb.Namespace_builder{
						InstanceName:    "hello/world",
						ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
					}.Build(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     0,
						SizeBytes: 0,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: []byte{
						// SHA-256 hash.
						0xbd, 0x42, 0x35, 0xa5, 0xb1, 0x12, 0xd4, 0x60,
						0x49, 0x1e, 0xaa, 0x7f, 0xd6, 0xcd, 0xce, 0x3c,
						0xd5, 0x8e, 0xfe, 0x4d, 0x9d, 0x5c, 0xe5, 0xb4,
						0xde, 0x75, 0xb7, 0x2f, 0x73, 0x92, 0xa1, 0x2e,
						// Size in bytes.
						0x2a, 0x00, 0x00,
						// Height.
						0x00,
						// Degree.
						0x00, 0x00,
						// Maximum total parents size in bytes.
						0x00, 0x00,
					},
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait }).
				Return(nil, io.EOF),
		)
		gomock.InOrder(
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
					MaximumUnfinalizedDagsCount: 5,
				}.Build(),
			}.Build())),
			server.EXPECT().Send(testutil.EqProto(t, dag_pb.UploadDagsResponse_builder{
				RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
					LowestReferenceIndex: 0,
				}.Build(),
			}.Build())).Do(func(response *dag_pb.UploadDagsResponse) { close(wait) }),
		)
		gomock.InOrder(
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), object.MustNewSHA256V1GlobalReference("hello/world", "bd4235a5b112d460491eaa7fd6cdce3cd58efe4d9d5ce5b4de75b72f7392a12e", 42, 0, 0, 0), nil, nil, false, false).
				Return(object.UploadObjectMissing[any]{}, nil),
		)

		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Client closed the request, even though the server had neither requested nor finalized 0 objects, had 0 object request messages queued, and was waiting for the contents of 1 objects from the client"),
			uploaderServer.UploadDags(server),
		)
	})
}

// uploadDagsStream can be used by tests to interact with a call to
// UploadDags() by sending requests and receiving responses.
type uploadDagsStream struct {
	requests  chan<- *dag_pb.UploadDagsRequest
	responses <-chan *dag_pb.UploadDagsResponse
	result    <-chan error
}

// newUploadDagsStream calls UploadDags() and performs a handshake. It
// needs to be called from within a synctest bubble. As the clock only
// advances if none of the goroutines are able to make progress, the
// call times out immediately if it stalls.
func newUploadDagsStream(t *testing.T, ctrl *gomock.Controller, uploaderServer dag_pb.UploaderServer) uploadDagsStream {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	requests := make(chan *dag_pb.UploadDagsRequest, 100)
	responses := make(chan *dag_pb.UploadDagsResponse, 100)
	server := NewMockUploader_UploadDagsServer(ctrl)
	server.EXPECT().Context().Return(ctx).AnyTimes()
	server.EXPECT().Recv().DoAndReturn(func() (*dag_pb.UploadDagsRequest, error) {
		select {
		case request, ok := <-requests:
			if !ok {
				return nil, io.EOF
			}
			return request, nil
		case <-ctx.Done():
			return nil, util.StatusFromContext(ctx)
		}
	}).AnyTimes()
	server.EXPECT().Send(gomock.Any()).DoAndReturn(func(response *dag_pb.UploadDagsResponse) error {
		responses <- response
		return nil
	}).AnyTimes()
	result := make(chan error, 1)
	go func() {
		defer cancel()
		result <- uploaderServer.UploadDags(server)
		close(responses)
	}()

	requests <- dag_pb.UploadDagsRequest_builder{
		Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
			Namespace: object_pb.Namespace_builder{
				InstanceName:    "hello/world",
				ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
			}.Build(),
		}.Build(),
	}.Build()
	require.True(t, (<-responses).HasHandshake())
	return uploadDagsStream{
		requests:  requests,
		responses: responses,
		result:    result,
	}
}

func (s uploadDagsStream) initiateDAG(rootReference object.LocalReference) {
	s.requests <- dag_pb.UploadDagsRequest_builder{
		InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
			RootReference: rootReference.GetRawReference(),
		}.Build(),
	}.Build()
}

func (s uploadDagsStream) requireRequestObjectContents(t *testing.T, lowestReferenceIndex uint64) {
	t.Helper()
	testutil.RequireEqualProto(t, dag_pb.UploadDagsResponse_builder{
		RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
			LowestReferenceIndex: lowestReferenceIndex,
		}.Build(),
	}.Build(), <-s.responses)
}

func (s uploadDagsStream) requireRequestObjectChildren(t *testing.T, lowestReferenceIndex uint64) {
	t.Helper()
	testutil.RequireEqualProto(t, dag_pb.UploadDagsResponse_builder{
		RequestObjectChildren: dag_pb.UploadDagsResponse_RequestObjectChildren_builder{
			LowestReferenceIndex: lowestReferenceIndex,
		}.Build(),
	}.Build(), <-s.responses)
}

func (s uploadDagsStream) requireFinalizeObject(t *testing.T, lowestReferenceIndex uint64, err error) {
	t.Helper()
	testutil.RequireEqualProto(t, dag_pb.UploadDagsResponse_builder{
		FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
			LowestReferenceIndex: lowestReferenceIndex,
			Status:               status.Convert(err).Proto(),
		}.Build(),
	}.Build(), <-s.responses)
}

// close the stream for sending, and require that UploadDags() completes
// without sending any further responses.
func (s uploadDagsStream) close(t *testing.T) {
	close(s.requests)
	require.Nil(t, <-s.responses)
	require.NoError(t, <-s.result)
}

func TestUploaderServerCancelContents(t *testing.T) {
	// If the client cancels the upload of an object, the capacity
	// that was reserved for its children should be released as well.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(1),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 1,
			object.NewLimit(object_pb.Limit_builder{
				Count:     3,
				SizeBytes: 1000,
			}.Build()),
		))

		// Upload two graphs that both need all capacity.
		for i, hash := range []string{
			"0000000000000000000000000000000000000000000000000000000000000001",
			"0000000000000000000000000000000000000000000000000000000000000002",
		} {
			reference := object.MustNewSHA256V1GlobalReference("hello/world", hash, 100, 3, 1, 200)
			objectUploader.EXPECT().UploadObject(gomock.Any(), reference, nil, nil, true, false).
				Return(object.UploadObjectMissing[any]{}, nil)
			stream.initiateDAG(reference.LocalReference)
			stream.requireRequestObjectContents(t, uint64(i))
			stream.requests <- dag_pb.UploadDagsRequest_builder{
				ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
					LowestReferenceIndex: uint64(i),
				}.Build(),
			}.Build()
			stream.requireFinalizeObject(t, uint64(i), status.Error(codes.Canceled, "Client canceled upload of object"))
		}
		stream.close(t)
	})
}

func TestUploaderServerCancelChildren(t *testing.T) {
	// If the client is requested to provide the children of an
	// object, but cancels its upload instead, there is no way to
	// obtain objects underneath it that are missing. The capacity
	// that was reserved for those should be released.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 1,
			object.NewLimit(object_pb.Limit_builder{
				Count:     5,
				SizeBytes: 1000,
			}.Build()),
		))

		// Attempt to upload a graph, where some of the objects
		// at the bottom are missing. One of these is only
		// discovered to be missing after canceling.
		instanceName := util.Must(object.NewInstanceName("hello/world"))
		missingReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 2, 1, 50)
		slowReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000002", 100, 1, 1, 0)
		middleContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{missingReference, slowReference}, []byte("Middle"))
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{middleContents.GetLocalReference()}, []byte("Root"))
		for _, contents := range []*object.Contents{rootContents, middleContents} {
			incomplete := object.UploadObjectIncomplete[any]{Contents: contents}
			for i := range contents.GetLocalReference().GetDegree() {
				incomplete.WantOutgoingReferencesLeases = append(incomplete.WantOutgoingReferencesLeases, i)
			}
			objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(contents.GetLocalReference()), nil, nil, true, false).
				Return(incomplete, nil)
		}
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(missingReference), nil, nil, true, false).
			Return(object.UploadObjectMissing[any]{}, nil)
		canceled := make(chan struct{})
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(slowReference), nil, nil, true, false).
			DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
				<-canceled
				return object.UploadObjectMissing[any]{}, nil
			})
		stream.initiateDAG(rootContents.GetLocalReference())
		stream.requireRequestObjectChildren(t, 0)
		stream.requests <- dag_pb.UploadDagsRequest_builder{
			ProvideObjectChildren: dag_pb.UploadDagsRequest_ProvideObjectChildren_builder{
				LowestReferenceIndex: 0,
				Cancel:               true,
			}.Build(),
		}.Build()
		stream.requireFinalizeObject(t, 0, status.Error(codes.Canceled, "Client canceled upload of object"))
		close(canceled)

		// It should still be possible to upload another graph
		// that needs all capacity.
		reference := object.MustNewSHA256V1GlobalReference("hello/world", "0000000000000000000000000000000000000000000000000000000000000003", 100, 5, 1, 900)
		objectUploader.EXPECT().UploadObject(gomock.Any(), reference, nil, nil, true, false).
			Return(object.UploadObjectComplete[any]{Lease: "Lease"}, nil)
		stream.initiateDAG(reference.LocalReference)
		stream.requireFinalizeObject(t, 1, nil)
		stream.close(t)
	})
}

func TestUploaderServerFailureNextToMissingObject(t *testing.T) {
	// If renewing leases of an object fails after one of its
	// children turned out to be missing, there is no point in
	// obtaining the missing object. It should be finalized, as the
	// upload would otherwise never complete.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 1,
			object.NewLimit(object_pb.Limit_builder{
				Count:     10,
				SizeBytes: 1000,
			}.Build()),
		))

		instanceName := util.Must(object.NewInstanceName("hello/world"))
		missingReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 1, 1, 0)
		failingReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000002", 100, 1, 1, 0)
		middleContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{missingReference, failingReference}, []byte("Middle"))
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{middleContents.GetLocalReference()}, []byte("Root"))

		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     rootContents,
				WantOutgoingReferencesLeases: []int{0},
			}, nil)
		checkMiddle1 := objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(middleContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     middleContents,
				WantOutgoingReferencesLeases: []int{0, 1},
			}, nil)
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(missingReference), nil, nil, true, false).
			Return(object.UploadObjectMissing[any]{}, nil)
		childrenRequested := make(chan struct{})
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(failingReference), nil, nil, true, false).
			DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
				<-childrenRequested
				return nil, status.Error(codes.Unavailable, "Server offline")
			})

		stream.initiateDAG(rootContents.GetLocalReference())
		stream.requireRequestObjectChildren(t, 0)
		close(childrenRequested)
		synctest.Wait()

		// Providing the children of the root object causes the
		// object whose renewal failed to be checked once more.
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(middleContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectComplete[any]{Lease: "Middle lease"}, nil).
			After(checkMiddle1)
		stream.requests <- dag_pb.UploadDagsRequest_builder{
			ProvideObjectChildren: dag_pb.UploadDagsRequest_ProvideObjectChildren_builder{
				LowestReferenceIndex: 0,
			}.Build(),
		}.Build()
		stream.requireFinalizeObject(t, 0, status.Error(codes.Canceled, "One or more child objects were not uploaded successfully"))
		stream.requireFinalizeObject(t, 1, nil)
		stream.close(t)
	})
}

func TestUploaderServerMissingObjectBelowFailure(t *testing.T) {
	// If renewing leases of an object fails, there is no point in
	// obtaining missing objects underneath it. The client should
	// not be requested to provide the children of the root object
	// once more, as it already did so.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 1,
			object.NewLimit(object_pb.Limit_builder{
				Count:     10,
				SizeBytes: 1000,
			}.Build()),
		))

		instanceName := util.Must(object.NewInstanceName("hello/world"))
		failingReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 1, 1, 0)
		slowReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000002", 100, 1, 1, 0)
		middleContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{failingReference, slowReference}, []byte("Middle"))
		missingContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, []byte("Missing"))
		rootChildren := []object.LocalReference{middleContents.GetLocalReference(), missingContents.GetLocalReference()}
		middleIndex, missingIndex := uint64(1), uint64(2)
		if bytes.Compare(rootChildren[0].GetRawReference(), rootChildren[1].GetRawReference()) > 0 {
			rootChildren[0], rootChildren[1] = rootChildren[1], rootChildren[0]
			middleIndex, missingIndex = 2, 1
		}
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, rootChildren, []byte("Root"))

		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     rootContents,
				WantOutgoingReferencesLeases: []int{0, 1},
			}, nil)
		checkMiddle1 := objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(middleContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     middleContents,
				WantOutgoingReferencesLeases: []int{0, 1},
			}, nil)
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(missingContents.GetLocalReference()), nil, nil, false, false).
			Return(object.UploadObjectMissing[any]{}, nil)
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(failingReference), nil, nil, true, false).
			Return(nil, status.Error(codes.Unavailable, "Server offline"))
		childrenProvided := make(chan struct{})
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(slowReference), nil, nil, true, false).
			DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
				<-childrenProvided
				return object.UploadObjectMissing[any]{}, nil
			})

		// Because one of the children of the root object is
		// missing, all of them need to be provided. As renewing
		// leases of the other child has already failed, this
		// causes it to be checked once more.
		stream.initiateDAG(rootContents.GetLocalReference())
		synctest.Wait()
		stream.requireRequestObjectChildren(t, 0)
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(middleContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectComplete[any]{Lease: "Middle lease"}, nil).
			After(checkMiddle1)
		stream.requests <- dag_pb.UploadDagsRequest_builder{
			ProvideObjectChildren: dag_pb.UploadDagsRequest_ProvideObjectChildren_builder{
				LowestReferenceIndex: 0,
			}.Build(),
		}.Build()
		synctest.Wait()
		// The order of these two is not deterministic.
		responses := []*dag_pb.UploadDagsResponse{<-stream.responses, <-stream.responses}
		if responses[0].HasFinalizeObject() {
			responses[0], responses[1] = responses[1], responses[0]
		}
		require.Equal(t, missingIndex, responses[0].GetRequestObjectContents().GetLowestReferenceIndex())
		require.Equal(t, middleIndex, responses[1].GetFinalizeObject().GetLowestReferenceIndex())
		require.Nil(t, responses[1].GetFinalizeObject().GetStatus())

		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(missingContents.GetLocalReference()), gomock.Not(gomock.Nil()), gomock.Any(), false, false).
			Return(object.UploadObjectComplete[any]{Lease: "Missing lease"}, nil)
		stream.requests <- dag_pb.UploadDagsRequest_builder{
			ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
				LowestReferenceIndex: missingIndex,
				ObjectContents:       missingContents.GetFullData(),
			}.Build(),
		}.Build()
		stream.requireFinalizeObject(t, missingIndex, nil)

		// Let the last object be reported as missing after all
		// children have been provided.
		close(childrenProvided)
		stream.requireFinalizeObject(t, 0, status.Error(codes.Canceled, "One or more child objects were not uploaded successfully"))
		stream.close(t)
	})
}

func TestUploaderServerObjectGoesMissing(t *testing.T) {
	// Objects may go missing while leases of their children are
	// being renewed. This should be reported to the client.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(1),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 1,
			object.Unlimited,
		))

		instanceName := util.Must(object.NewInstanceName("hello/world"))
		leafReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{leafReference}, []byte("Root"))
		rootReference := instanceName.WithLocalReference(rootContents.GetLocalReference())
		gomock.InOrder(
			objectUploader.EXPECT().UploadObject(gomock.Any(), rootReference, nil, nil, true, false).
				Return(object.UploadObjectIncomplete[any]{
					Contents:                     rootContents,
					WantOutgoingReferencesLeases: []int{0},
				}, nil),
			objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(leafReference), nil, nil, false, false).
				Return(object.UploadObjectComplete[any]{Lease: "Leaf lease"}, nil),
			objectUploader.EXPECT().UploadObject(gomock.Any(), rootReference, nil, []any{"Leaf lease"}, false, false).
				Return(object.UploadObjectMissing[any]{}, nil),
		)

		stream.initiateDAG(rootContents.GetLocalReference())
		stream.requireFinalizeObject(t, 0, status.Error(codes.Internal, "Object went missing before renewing of leases completed"))
		stream.close(t)
	})
}

func TestUploaderServerCloseAfterCancel(t *testing.T) {
	// If the client cancels the upload of an object, the server may
	// still be checking the existence of objects underneath it. As
	// the client is not aware of those, it should be able to close
	// the stream for sending, and still have the status of other
	// graphs reported.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 2,
			object.Unlimited,
		))

		// Upload an object that takes long to be written.
		instanceName := util.Must(object.NewInstanceName("hello/world"))
		writtenContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, []byte("Hello"))
		writtenReference := instanceName.WithLocalReference(writtenContents.GetLocalReference())
		objectUploader.EXPECT().UploadObject(gomock.Any(), writtenReference, nil, nil, false, false).
			Return(object.UploadObjectMissing[any]{}, nil)
		closed := make(chan struct{})
		objectUploader.EXPECT().UploadObject(gomock.Any(), writtenReference, gomock.Not(gomock.Nil()), gomock.Any(), false, false).
			DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
				<-closed
				return object.UploadObjectComplete[any]{Lease: "Lease"}, nil
			})
		stream.initiateDAG(writtenContents.GetLocalReference())
		stream.requireRequestObjectContents(t, 0)
		stream.requests <- dag_pb.UploadDagsRequest_builder{
			ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
				LowestReferenceIndex: 0,
				ObjectContents:       writtenContents.GetFullData(),
			}.Build(),
		}.Build()

		// Cancel the upload of another graph, for which one of
		// the objects is still being checked.
		missingReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000002", 100, 0, 0, 0)
		slowReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000003", 100, 0, 0, 0)
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{missingReference, slowReference}, []byte("Root"))
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     rootContents,
				WantOutgoingReferencesLeases: []int{0, 1},
			}, nil)
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(missingReference), nil, nil, false, false).
			Return(object.UploadObjectMissing[any]{}, nil)
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(slowReference), nil, nil, false, false).
			DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
				<-closed
				return object.UploadObjectMissing[any]{}, nil
			})
		stream.initiateDAG(rootContents.GetLocalReference())
		stream.requireRequestObjectChildren(t, 1)
		stream.requests <- dag_pb.UploadDagsRequest_builder{
			ProvideObjectChildren: dag_pb.UploadDagsRequest_ProvideObjectChildren_builder{
				LowestReferenceIndex: 1,
				Cancel:               true,
			}.Build(),
		}.Build()
		stream.requireFinalizeObject(t, 1, status.Error(codes.Canceled, "Client canceled upload of object"))

		close(stream.requests)
		synctest.Wait()
		close(closed)
		stream.requireFinalizeObject(t, 0, nil)
		require.Nil(t, <-stream.responses)
		require.NoError(t, <-stream.result)
	})
}

func TestUploaderServerCloseBeforeFinalizeObject(t *testing.T) {
	// The client may close the stream for sending once it has
	// provided everything the server may ask for. If a failed
	// attempt to renew leases is still in progress at that point,
	// it should still run to completion, as the status of the root
	// object depends on it.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 1,
			object.Unlimited,
		))

		instanceName := util.Must(object.NewInstanceName("hello/world"))
		missingReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 1, 1, 0)
		failingReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000002", 100, 1, 1, 0)
		leafReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000003", 100, 0, 0, 0)
		slowContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{leafReference}, []byte("Slow"))
		middleChildren := []object.LocalReference{missingReference, failingReference, slowContents.GetLocalReference()}
		slices.SortFunc(middleChildren, func(a, b object.LocalReference) int {
			return bytes.Compare(a.GetRawReference(), b.GetRawReference())
		})
		middleContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, middleChildren, []byte("Middle"))
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{middleContents.GetLocalReference()}, []byte("Root"))

		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     rootContents,
				WantOutgoingReferencesLeases: []int{0},
			}, nil)
		checkMiddle1 := objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(middleContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     middleContents,
				WantOutgoingReferencesLeases: []int{0, 1, 2},
			}, nil)
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(missingReference), nil, nil, true, false).
			Return(object.UploadObjectMissing[any]{}, nil)
		childrenRequested := make(chan struct{})
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(failingReference), nil, nil, true, false).
			DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
				<-childrenRequested
				return nil, status.Error(codes.Unavailable, "Server offline")
			})
		closed := make(chan struct{})
		slowReference := instanceName.WithLocalReference(slowContents.GetLocalReference())
		objectUploader.EXPECT().UploadObject(gomock.Any(), slowReference, nil, nil, true, false).
			DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
				<-closed
				return object.UploadObjectIncomplete[any]{
					Contents:                     slowContents,
					WantOutgoingReferencesLeases: []int{0},
				}, nil
			})

		stream.initiateDAG(rootContents.GetLocalReference())
		stream.requireRequestObjectChildren(t, 0)
		close(childrenRequested)
		synctest.Wait()

		// Provide the children of the root object. The one whose
		// renewal failed is checked once more.
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(middleContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectComplete[any]{Lease: "Middle lease"}, nil).
			After(checkMiddle1)
		stream.requests <- dag_pb.UploadDagsRequest_builder{
			ProvideObjectChildren: dag_pb.UploadDagsRequest_ProvideObjectChildren_builder{
				LowestReferenceIndex: 0,
			}.Build(),
		}.Build()
		stream.requireFinalizeObject(t, 1, nil)
		close(stream.requests)
		synctest.Wait()

		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(leafReference), nil, nil, false, false).
			Return(object.UploadObjectComplete[any]{Lease: "Leaf lease"}, nil)
		objectUploader.EXPECT().UploadObject(gomock.Any(), slowReference, nil, []any{"Leaf lease"}, false, false).
			Return(object.UploadObjectComplete[any]{Lease: "Slow lease"}, nil)
		close(closed)
		stream.requireFinalizeObject(t, 0, status.Error(codes.Canceled, "One or more child objects were not uploaded successfully"))
		require.Nil(t, <-stream.responses)
		require.NoError(t, <-stream.result)
	})
}

func TestUploaderServerCloseBeforeUnrelatedFinalizeObject(t *testing.T) {
	// When the client provides the children of an object, all of
	// them are finalized, even though the object may only depend on
	// some of them. The status of all children should be reported,
	// even if the client has already closed the stream for sending.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 1,
			object.Unlimited,
		))

		instanceName := util.Must(object.NewInstanceName("hello/world"))
		children := []*object.Contents{
			object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, []byte("Hello")),
			object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, []byte("World")),
		}
		slices.SortFunc(children, func(a, b *object.Contents) int {
			return bytes.Compare(a.GetLocalReference().GetRawReference(), b.GetLocalReference().GetRawReference())
		})
		rootContents := object.MustNewContents(
			object_pb.ReferenceFormat_SHA256_V1,
			[]object.LocalReference{children[0].GetLocalReference(), children[1].GetLocalReference()},
			[]byte("Root"),
		)
		rootReference := instanceName.WithLocalReference(rootContents.GetLocalReference())
		objectUploader.EXPECT().UploadObject(gomock.Any(), rootReference, nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     rootContents,
				WantOutgoingReferencesLeases: []int{0},
			}, nil)
		for _, child := range children {
			objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(child.GetLocalReference()), nil, nil, false, false).
				Return(object.UploadObjectMissing[any]{}, nil)
		}
		stream.initiateDAG(rootContents.GetLocalReference())
		stream.requireRequestObjectChildren(t, 0)
		stream.requests <- dag_pb.UploadDagsRequest_builder{
			ProvideObjectChildren: dag_pb.UploadDagsRequest_ProvideObjectChildren_builder{
				LowestReferenceIndex: 0,
			}.Build(),
		}.Build()
		stream.requireRequestObjectContents(t, 1)
		stream.requireRequestObjectContents(t, 2)

		// Close the stream while both children are being written.
		// Let the one that the root object does not depend on
		// complete last.
		var written [2]chan struct{}
		for i, child := range children {
			written[i] = make(chan struct{})
			objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(child.GetLocalReference()), gomock.Not(gomock.Nil()), gomock.Any(), false, false).
				DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
					<-written[i]
					return object.UploadObjectComplete[any]{Lease: "Lease"}, nil
				})
			stream.requests <- dag_pb.UploadDagsRequest_builder{
				ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
					LowestReferenceIndex: uint64(i + 1),
					ObjectContents:       child.GetFullData(),
				}.Build(),
			}.Build()
		}
		close(stream.requests)
		synctest.Wait()

		objectUploader.EXPECT().UploadObject(gomock.Any(), rootReference, nil, []any{"Lease", nil}, false, false).
			Return(object.UploadObjectComplete[any]{Lease: "Root lease"}, nil)
		close(written[0])
		stream.requireFinalizeObject(t, 1, nil)
		stream.requireFinalizeObject(t, 0, nil)
		synctest.Wait()
		close(written[1])
		stream.requireFinalizeObject(t, 2, nil)
		require.Nil(t, <-stream.responses)
		require.NoError(t, <-stream.result)
	})
}

func TestUploaderServerPrematureCloseDuringRenewal(t *testing.T) {
	// The client may not close the stream for sending if the server
	// is still renewing leases of objects underneath an object that
	// it wants to upload, as those may turn out to be missing.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(10),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 2,
			object.Unlimited,
		))

		instanceName := util.Must(object.NewInstanceName("hello/world"))
		slowReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
		rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{slowReference}, []byte("Root"))
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     rootContents,
				WantOutgoingReferencesLeases: []int{0},
			}, nil)
		objectUploader.EXPECT().UploadObject(gomock.Any(), instanceName.WithLocalReference(slowReference), nil, nil, false, false).
			DoAndReturn(func(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete, renewLeases bool) (object.UploadObjectResult[any], error) {
				<-ctx.Done()
				return nil, util.StatusFromContext(ctx)
			})
		stream.initiateDAG(rootContents.GetLocalReference())
		synctest.Wait()

		// The same holds if the client becomes aware of an
		// object whose leases are already being renewed.
		stream.initiateDAG(slowReference)
		close(stream.requests)
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Client closed the request, even though the server had neither requested nor finalized 2 objects, had 0 object request messages queued, and was waiting for the contents of 0 objects from the client"),
			<-stream.result,
		)
	})
}

func TestUploaderServerPendingObjectDoesNotFit(t *testing.T) {
	// Objects at the bottom of the graph are processed first. If
	// such an object is large, it may not fit within the limit,
	// because all capacity is used by objects whose children still
	// need to be processed. Those children should still be
	// processed, as the capacity would otherwise never be released.
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		objectUploader := NewMockObjectUploader(ctrl)
		stream := newUploadDagsStream(t, ctrl, dag.NewUploaderServer(
			objectUploader,
			/* objectStoreSemaphore = */ semaphore.NewWeighted(100),
			NewMockTagResolver(ctrl),
			NewMockTagUpdater(ctrl),
			NewMockLeaseRenewalQueue(ctrl),
			/* maximumUnfinalizedDAGsCount = */ 9,
			object.NewLimit(object_pb.Limit_builder{
				Count:     1000,
				SizeBytes: 16 << 20,
			}.Build()),
		))

		// Let eight graphs of height three use up practically
		// all of the capacity.
		instanceName := util.Must(object.NewInstanceName("hello/world"))
		leafReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
		rootsChecked := make(chan struct{})
		for i := byte(0); i < 8; i++ {
			lowerContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{leafReference}, []byte{i})
			middleContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{lowerContents.GetLocalReference()}, make([]byte, 100000))
			rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{middleContents.GetLocalReference()}, make([]byte, 19<<20/10))

			objectUploader.EXPECT().
				UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
				DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
					<-rootsChecked
					return object.UploadObjectIncomplete[any]{
						Contents:                     rootContents,
						WantOutgoingReferencesLeases: []int{0},
					}, nil
				})
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), instanceName.WithLocalReference(middleContents.GetLocalReference()), nil, nil, true, false).
				Return(object.UploadObjectComplete[any]{Lease: "Middle lease"}, nil)
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), instanceName.WithLocalReference(rootContents.GetLocalReference()), nil, []any{"Middle lease"}, false, false).
				Return(object.UploadObjectComplete[any]{Lease: "Root lease"}, nil)
			stream.initiateDAG(rootContents.GetLocalReference())
		}
		synctest.Wait()

		// Add another graph that is lower, but whose root
		// object only fits after at least one of the other
		// graphs has been processed.
		largeReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000002", 1<<20, 1, 1, 0)
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), instanceName.WithLocalReference(largeReference), nil, nil, true, false).
			Return(object.UploadObjectComplete[any]{Lease: "Large lease"}, nil)
		stream.initiateDAG(largeReference)
		synctest.Wait()

		close(rootsChecked)
		var finalized []uint64
		for range 9 {
			response := <-stream.responses
			require.True(t, response.HasFinalizeObject())
			require.Nil(t, response.GetFinalizeObject().GetStatus())
			finalized = append(finalized, response.GetFinalizeObject().GetLowestReferenceIndex())
		}
		require.ElementsMatch(t, []uint64{0, 1, 2, 3, 4, 5, 6, 7, 8}, finalized)
		stream.close(t)
	})
}
