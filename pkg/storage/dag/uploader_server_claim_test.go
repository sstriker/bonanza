package dag_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"io"
	"testing"
	"time"

	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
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

func TestUploaderServerClaims(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	objectUploader := NewMockObjectUploader(ctrl)
	tagResolver := NewMockTagResolver(ctrl)
	tagUpdater := NewMockTagUpdater(ctrl)
	leaseRenewalQueue := NewMockLeaseRenewalQueue(ctrl)
	uploaderServer := dag.NewUploaderServer(
		objectUploader,
		/* objectStoreSemaphore = */ semaphore.NewWeighted(1),
		tagResolver,
		tagUpdater,
		leaseRenewalQueue,
		/* maximumUnfinalizedDAGsCount = */ 5,
		object.NewLimit(object_pb.Limit_builder{
			Count:     10,
			SizeBytes: 10000,
		}.Build()),
	)

	namespace := object.Namespace{
		InstanceName:    util.Must(object.NewInstanceName("hello/world")),
		ReferenceFormat: object.SHA256V1ReferenceFormat,
	}
	privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
		Hash:               sha256.Sum256([]byte("key")),
	}
	keyMessage := util.Must(key.ToProto())
	rootReference := object.MustNewSHA256V1LocalReference("4feeb03ece69229a2d9843f5fbf6a1f23c87259a1a59d7324df636353ad9a6b9", 5, 0, 0, 0)
	claim := util.Must((&tag.Value{
		Reference: rootReference,
		Timestamp: time.Unix(1762241583, 0).UTC(),
		KeepFirst: true,
	}).Sign(privateKey, key.Hash))
	otherClaim := util.Must((&tag.Value{
		Reference: object.MustNewSHA256V1LocalReference("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", 100, 0, 0, 0),
		Timestamp: time.Unix(1762241582, 0).UTC(),
		KeepFirst: true,
	}).Sign(privateKey, key.Hash))

	// uploadClaim uploads a DAG consisting of an object that
	// already exists, with the claim as its tag. It returns the
	// FinalizeTag message that the server sends.
	uploadClaim := func(t *testing.T, renewalDue bool, expectTagCalls func()) *dag_pb.UploadDagsResponse_FinalizeTag {
		server := NewMockUploader_UploadDagsServer(ctrl)
		server.EXPECT().Context().Return(ctx).AnyTimes()
		wait := make(chan struct{})
		gomock.InOrder(
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
					Namespace: namespace.ToProto(),
					MaximumUnfinalizedParentsLimit: object_pb.Limit_builder{
						Count:     100,
						SizeBytes: 1 << 20,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().Return(dag_pb.UploadDagsRequest_builder{
				InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
					RootReference: rootReference.GetRawReference(),
					RootTag: dag_pb.UploadDagsRequest_InitiateDag_Tag_builder{
						Key:       keyMessage,
						Timestamp: timestamppb.New(claim.Value.Timestamp),
						Signature: claim.Signature[:],
						KeepFirst: true,
					}.Build(),
				}.Build(),
			}.Build(), nil),
			server.EXPECT().Recv().
				Do(func() { <-wait }).
				Return(nil, io.EOF),
		)
		var finalizeTag *dag_pb.UploadDagsResponse_FinalizeTag
		gomock.InOrder(
			server.EXPECT().Send(gomock.Any()),
			server.EXPECT().Send(gomock.Any()).Do(func(response *dag_pb.UploadDagsResponse) {
				require.NotNil(t, response.GetFinalizeObject())
				close(wait)
			}),
			server.EXPECT().Send(gomock.Any()).Do(func(response *dag_pb.UploadDagsResponse) {
				finalizeTag = response.GetFinalizeTag()
			}),
		)
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), namespace.WithLocalReference(rootReference), nil, nil, false, false).
			Return(object.UploadObjectComplete[any]{Lease: "Lease", RenewalDue: renewalDue}, nil)
		expectTagCalls()

		require.NoError(t, uploaderServer.UploadDags(server))
		require.NotNil(t, finalizeTag)
		return finalizeTag
	}

	t.Run("Kept", func(t *testing.T) {
		// The tag is resolved before the claim is written, so
		// that a stored claim gets its lease renewed.
		finalizeTag := uploadClaim(t, false, func() {
			gomock.InOrder(
				tagResolver.EXPECT().ResolveTag(gomock.Any(), namespace, key, nil).
					Return(tag.SignedValue{}, false, false, status.Error(codes.NotFound, "Tag not found")),
				tagUpdater.EXPECT().ClaimTag(gomock.Any(), namespace, key, claim, "Lease").
					Return(claim, nil),
			)
		})
		require.Nil(t, finalizeTag.GetStatus())
		testutil.RequireEqualProto(t, claim.ToProto(), finalizeTag.GetSignedValue())
	})

	t.Run("KeptRenewalDue", func(t *testing.T) {
		// If the lease of the root object is due for renewal,
		// the claim is queued to have its lease renewed in the
		// background.
		finalizeTag := uploadClaim(t, true, func() {
			gomock.InOrder(
				tagResolver.EXPECT().ResolveTag(gomock.Any(), namespace, key, nil).
					Return(tag.SignedValue{}, false, false, status.Error(codes.NotFound, "Tag not found")),
				tagUpdater.EXPECT().ClaimTag(gomock.Any(), namespace, key, claim, "Lease").
					Return(claim, nil),
				leaseRenewalQueue.EXPECT().EnqueueLeaseRenewal(namespace, key, claim),
			)
		})
		require.Nil(t, finalizeTag.GetStatus())
		testutil.RequireEqualProto(t, claim.ToProto(), finalizeTag.GetSignedValue())
	})

	t.Run("Lost", func(t *testing.T) {
		// A claim that is not stored is not a failure. The
		// client is informed of the claim that is stored. There
		// is no point in renewing the lease of the lost claim.
		finalizeTag := uploadClaim(t, true, func() {
			gomock.InOrder(
				tagResolver.EXPECT().ResolveTag(gomock.Any(), namespace, key, nil).
					Return(otherClaim, true, false, nil),
				tagUpdater.EXPECT().ClaimTag(gomock.Any(), namespace, key, claim, "Lease").
					Return(otherClaim, nil),
			)
		})
		require.Nil(t, finalizeTag.GetStatus())
		testutil.RequireEqualProto(t, otherClaim.ToProto(), finalizeTag.GetSignedValue())
	})

	t.Run("ResolveFailure", func(t *testing.T) {
		// If the stored claim cannot be resolved, it may not be
		// replaced as having expired. Nothing is written.
		finalizeTag := uploadClaim(t, false, func() {
			tagResolver.EXPECT().ResolveTag(gomock.Any(), namespace, key, nil).
				Return(tag.SignedValue{}, false, false, status.Error(codes.Unavailable, "Shard unavailable"))
		})
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Failed to resolve claim that is stored: Shard unavailable"), status.ErrorProto(finalizeTag.GetStatus()))
		require.Nil(t, finalizeTag.GetSignedValue())
	})
}
