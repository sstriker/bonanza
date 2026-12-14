package mirrored_test

import (
	"context"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	object_mirrored "bonanza.build/pkg/storage/object/mirrored"
	"bonanza.build/pkg/storage/tag"
	tag_mirrored "bonanza.build/pkg/storage/tag/mirrored"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.uber.org/mock/gomock"
)

func TestUpdater(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	replicaA := NewMockUpdaterForTesting(ctrl)
	replicaB := NewMockUpdaterForTesting(ctrl)
	updater := tag_mirrored.NewUpdater(replicaA, replicaB)

	namespace := util.Must(object.NewNamespace(object_pb.Namespace_builder{
		InstanceName:    "hello/world",
		ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
	}.Build()))
	key := tag.Key{
		SignaturePublicKey: [...]byte{
			0x70, 0xfe, 0x2a, 0xe6, 0x3a, 0x8b, 0x5d, 0xb1,
			0x60, 0x39, 0xea, 0x9d, 0x46, 0x23, 0x1b, 0x4e,
			0x76, 0x37, 0x4b, 0x26, 0x43, 0xd6, 0xa0, 0x97,
			0x80, 0xec, 0xb2, 0x0f, 0x4f, 0x44, 0x00, 0x20,
		},
		Hash: [...]byte{
			0xd9, 0xd1, 0xff, 0xa7, 0xf4, 0xfc, 0x01, 0xbb,
			0x1e, 0x97, 0xef, 0x6e, 0xae, 0xe2, 0xd7, 0xbf,
			0x71, 0x9e, 0xd8, 0x46, 0xbf, 0xd0, 0xf0, 0xd5,
			0x7b, 0xd1, 0xaf, 0x68, 0xf1, 0x73, 0xd6, 0x8e,
		},
	}
	signedValue := tag.SignedValue{
		Value: tag.Value{
			Reference: object.MustNewSHA256V1LocalReference("8ed6814114c216e75bef25dcba0d6b6c9600f2d49f07e3ae970697effae188d1", 595814, 58, 12, 7883322),
			Timestamp: time.Unix(1762263134, 0),
		},
		Signature: [...]byte{
			0x1c, 0xf6, 0x2e, 0x22, 0xf1, 0x15, 0x9e, 0x09,
			0x3a, 0xad, 0xa7, 0x24, 0xd9, 0xfd, 0xd0, 0xec,
			0xe5, 0x1c, 0xb4, 0xaa, 0x87, 0xdc, 0x7b, 0x7e,
			0x40, 0xd9, 0x92, 0x47, 0x23, 0x30, 0xad, 0x9a,
			0x6d, 0xc1, 0x5a, 0x12, 0xf9, 0x9e, 0xc4, 0x60,
			0x04, 0x8e, 0xac, 0xa7, 0xb4, 0x53, 0x8e, 0x42,
			0x13, 0x35, 0x3f, 0x61, 0x79, 0x19, 0xef, 0x61,
			0xce, 0xf1, 0xfd, 0x68, 0x3f, 0x14, 0x9a, 0xf5,
		},
	}

	t.Run("FailureReplicaA", func(t *testing.T) {
		// If updating the tag only succeeds for one of the
		// replicas, the error message should be propagated.
		replicaA.EXPECT().
			UpdateTag(
				gomock.Any(),
				namespace,
				key,
				signedValue,
				"Lease A",
			).
			Return(tag.SignedValue{}, false, status.Error(codes.PermissionDenied, "User is not permitted to update tags"))
		replicaB.EXPECT().
			UpdateTag(
				gomock.Any(),
				namespace,
				key,
				signedValue,
				"Lease B",
			)

		testutil.RequireEqualStatus(
			t,
			status.Error(codes.PermissionDenied, "Replica A: User is not permitted to update tags"),
			updateTagError(updater.UpdateTag(
				ctx,
				namespace,
				key,
				signedValue,
				object_mirrored.Lease[any, any]{
					LeaseA: "Lease A",
					LeaseB: "Lease B",
				},
			)),
		)
	})

	t.Run("FailureReplicaB", func(t *testing.T) {
		// If both replicas return an error, the error returned
		// by the first replica that failed should be returned.
		replicaA.EXPECT().
			UpdateTag(
				gomock.Any(),
				namespace,
				key,
				signedValue,
				"Lease A",
			).
			Do(func(ctx context.Context, namespace object.Namespace, key tag.Key, signedValue tag.SignedValue, lease any) {
				<-ctx.Done()
			}).
			Return(tag.SignedValue{}, false, status.Error(codes.Canceled, "Request canceled"))
		replicaB.EXPECT().
			UpdateTag(
				gomock.Any(),
				namespace,
				key,
				signedValue,
				"Lease B",
			).
			Return(tag.SignedValue{}, false, status.Error(codes.Unavailable, "Server offline"))

		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unavailable, "Replica B: Server offline"),
			updateTagError(updater.UpdateTag(
				ctx,
				namespace,
				key,
				signedValue,
				object_mirrored.Lease[any, any]{
					LeaseA: "Lease A",
					LeaseB: "Lease B",
				},
			)),
		)
	})

	updateTag := func() (tag.SignedValue, bool, error) {
		return updater.UpdateTag(
			ctx,
			namespace,
			key,
			signedValue,
			object_mirrored.Lease[any, any]{
				LeaseA: "Lease A",
				LeaseB: "Lease B",
			},
		)
	}
	otherSignedValue := signedValue
	otherSignedValue.Value.Timestamp = time.Unix(1762263135, 0)

	t.Run("SameValue", func(t *testing.T) {
		// If both replicas kept the same value, it should be
		// returned. It is only complete if it is complete in
		// both replicas.
		replicaA.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, "Lease A").
			Return(signedValue, true, nil)
		replicaB.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, "Lease B").
			Return(signedValue, false, nil)

		kept, complete, err := updateTag()
		require.NoError(t, err)
		require.Equal(t, signedValue, kept)
		require.False(t, complete)
	})

	t.Run("DifferentValues", func(t *testing.T) {
		// If the replicas kept different values, the preferred
		// one should be returned, with the completeness
		// reported by the replica holding it.
		replicaA.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, "Lease A").
			Return(signedValue, true, nil)
		replicaB.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, "Lease B").
			Return(otherSignedValue, true, nil)

		kept, complete, err := updateTag()
		require.NoError(t, err)
		require.Equal(t, otherSignedValue, kept)
		require.True(t, complete)

		// Values that are complete are preferred, as the
		// objects they reference are known to be present.
		replicaA.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, "Lease A").
			Return(otherSignedValue, false, nil)
		replicaB.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, "Lease B").
			Return(signedValue, true, nil)

		kept, complete, err = updateTag()
		require.NoError(t, err)
		require.Equal(t, signedValue, kept)
		require.True(t, complete)
	})

	t.Run("NotReported", func(t *testing.T) {
		// If one of the replicas does not report the value it
		// kept, the result is not reported either.
		replicaA.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, "Lease A").
			Return(signedValue, true, nil)
		replicaB.EXPECT().UpdateTag(gomock.Any(), namespace, key, signedValue, "Lease B")

		kept, _, err := updateTag()
		require.NoError(t, err)
		require.False(t, kept.IsSet())
	})
}

// updateTagError discards the value that is returned by
// tag.Updater.UpdateTag(), only returning the error.
func updateTagError(kept tag.SignedValue, complete bool, err error) error {
	return err
}
