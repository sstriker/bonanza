package tag_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"testing"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestValueKeepFirst(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	keyHash := sha256.Sum256([]byte("key"))
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(publicKey),
		Hash:               keyHash,
	}
	reference := object.MustNewSHA256V1LocalReference("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", 100, 0, 0, 0)
	timestamp := time.Unix(1000, 0)

	// The signing input of a value that does not have keep_first
	// set, as computed by code that is unaware of the field.
	signingInputWithoutField, err := proto.Marshal(tag_pb.ValueSigningInput_builder{
		ReferenceFormat: reference.GetReferenceFormat().ToProto(),
		KeyHash:         keyHash[:],
		Value: tag_pb.Value_builder{
			Reference: reference.GetRawReference(),
			Timestamp: timestamppb.New(timestamp),
		}.Build(),
	}.Build())
	require.NoError(t, err)

	t.Run("Unset", func(t *testing.T) {
		// Values that are not claims have a signing input
		// without keep_first.
		signedValue, err := (&tag.Value{Reference: reference, Timestamp: timestamp}).Sign(privateKey, keyHash)
		require.NoError(t, err)
		require.True(t, ed25519.Verify(publicKey, signingInputWithoutField, signedValue.Signature[:]))
	})

	t.Run("Set", func(t *testing.T) {
		// The field is covered by the signature. It survives a
		// round trip through its Protobuf representation, and
		// stripping it invalidates the signature.
		signedValue, err := (&tag.Value{Reference: reference, Timestamp: timestamp, KeepFirst: true}).Sign(privateKey, keyHash)
		require.NoError(t, err)
		require.False(t, ed25519.Verify(publicKey, signingInputWithoutField, signedValue.Signature[:]))

		roundTripped, err := tag.NewSignedValueFromProto(signedValue.ToProto(), object.SHA256V1ReferenceFormat, key)
		require.NoError(t, err)
		require.True(t, roundTripped.Equal(signedValue))
		require.True(t, roundTripped.Value.KeepFirst)

		stripped := signedValue
		stripped.Value.KeepFirst = false
		require.False(t, stripped.Equal(signedValue))
		_, err = tag.NewSignedValueFromProto(stripped.ToProto(), object.SHA256V1ReferenceFormat, key)
		require.Error(t, err)
	})
}
