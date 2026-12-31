package grpc_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"testing"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	"bonanza.build/pkg/storage/tag/grpc"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.uber.org/mock/gomock"
)

func TestUpdaterClaim(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	client := NewMockUpdaterClient(ctrl)
	updater := grpc.NewUpdater(client, nil)

	namespace := object.Namespace{
		InstanceName:    util.Must(object.NewInstanceName("hello/world")),
		ReferenceFormat: object.SHA256V1ReferenceFormat,
	}
	privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
		Hash:               sha256.Sum256([]byte("key")),
	}
	claim := util.Must((&tag.Value{
		Reference: object.MustNewSHA256V1LocalReference("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", 100, 0, 0, 0),
		Timestamp: time.Unix(1000, 0),
		KeepFirst: true,
	}).Sign(privateKey, key.Hash))
	otherClaim := util.Must((&tag.Value{
		Reference: object.MustNewSHA256V1LocalReference("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", 100, 0, 0, 0),
		Timestamp: time.Unix(999, 0),
		KeepFirst: true,
	}).Sign(privateKey, key.Hash))

	t.Run("Kept", func(t *testing.T) {
		// The server only returns a value if it differs from
		// the one that was provided.
		client.EXPECT().UpdateTag(ctx, gomock.Any()).Return(&tag_pb.UpdateTagResponse{}, nil)
		kept, err := updater.UpdateTag(ctx, namespace, key, claim, []byte("lease"))
		require.NoError(t, err)
		require.True(t, kept.Equal(claim))
	})

	t.Run("Other", func(t *testing.T) {
		// Another claim is returned after its signature has
		// been verified.
		client.EXPECT().UpdateTag(ctx, gomock.Any()).Return(tag_pb.UpdateTagResponse_builder{
			SignedValue: otherClaim.ToProto(),
		}.Build(), nil)
		kept, err := updater.UpdateTag(ctx, namespace, key, claim, []byte("lease"))
		require.NoError(t, err)
		require.True(t, kept.Equal(otherClaim))
	})

	t.Run("InvalidSignature", func(t *testing.T) {
		invalid := otherClaim
		invalid.Signature[0] ^= 1
		client.EXPECT().UpdateTag(ctx, gomock.Any()).Return(tag_pb.UpdateTagResponse_builder{
			SignedValue: invalid.ToProto(),
		}.Build(), nil)
		_, err := updater.UpdateTag(ctx, namespace, key, claim, []byte("lease"))
		require.Equal(t, codes.Internal, status.Code(err))
	})
}
