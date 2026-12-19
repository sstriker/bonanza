package tag_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"math/rand/v2"
	"testing"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// generateSignedValues generates signed values with a small number of
// distinct references, timestamps and epochs, so that ties occur
// frequently.
func generateSignedValues(t *testing.T, count int) []tag.SignedValue {
	_, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	keyHash := sha256.Sum256([]byte("key"))
	references := []object.LocalReference{
		object.MustNewSHA256V1LocalReference("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", 100, 0, 0, 0),
		object.MustNewSHA256V1LocalReference("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", 100, 0, 0, 0),
	}
	r := rand.New(rand.NewPCG(1, 2))
	signedValues := make([]tag.SignedValue, 0, count)
	for range count {
		value := tag.Value{
			Reference: references[r.IntN(len(references))],
			Timestamp: time.Unix(1000+int64(r.IntN(3)), 0),
		}
		switch r.IntN(3) {
		case 0:
			// No epoch, meaning it is equal to the
			// timestamp.
		case 1:
			// First value wins.
			epoch := time.Unix(0, 0)
			value.Epoch = &epoch
		case 2:
			epoch := time.Unix(1000+int64(r.IntN(3)), 0)
			value.Epoch = &epoch
		}
		signedValue, err := value.Sign(privateKey, keyHash)
		require.NoError(t, err)
		signedValues = append(signedValues, signedValue)
	}
	return signedValues
}

func TestCompareValues(t *testing.T) {
	signedValues := generateSignedValues(t, 40)

	t.Run("Antisymmetric", func(t *testing.T) {
		for i := range signedValues {
			for j := range signedValues {
				a, b := &signedValues[i], &signedValues[j]
				require.Equal(t, tag.CompareValues(a, b), -tag.CompareValues(b, a))
			}
		}
	})

	t.Run("Total", func(t *testing.T) {
		// Values are only considered equal if they are
		// identical.
		for i := range signedValues {
			for j := range signedValues {
				a, b := &signedValues[i], &signedValues[j]
				require.Equal(t, a.Equal(*b), tag.CompareValues(a, b) == 0)
			}
		}
	})

	t.Run("Transitive", func(t *testing.T) {
		for i := range signedValues {
			for j := range signedValues {
				for k := range signedValues {
					a, b, c := &signedValues[i], &signedValues[j], &signedValues[k]
					if tag.CompareValues(a, b) > 0 && tag.CompareValues(b, c) > 0 {
						require.Positive(t, tag.CompareValues(a, c))
					}
				}
			}
		}
	})

	t.Run("Order", func(t *testing.T) {
		reference := object.MustNewSHA256V1LocalReference("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", 100, 0, 0, 0)
		zero := time.Unix(0, 0)
		newer := tag.SignedValue{Value: tag.Value{Reference: reference, Timestamp: time.Unix(2000, 0)}}
		older := tag.SignedValue{Value: tag.Value{Reference: reference, Timestamp: time.Unix(1000, 0)}}
		newerResult := tag.SignedValue{Value: tag.Value{Reference: reference, Timestamp: time.Unix(2000, 0), Epoch: &zero}}
		olderResult := tag.SignedValue{Value: tag.Value{Reference: reference, Timestamp: time.Unix(1000, 0), Epoch: &zero}}

		// Values without an epoch: the newest one wins.
		require.Positive(t, tag.CompareValues(&newer, &older))
		// Values with epoch zero: the oldest one wins.
		require.Positive(t, tag.CompareValues(&olderResult, &newerResult))
		// Values without an epoch win from values with epoch
		// zero.
		require.Positive(t, tag.CompareValues(&older, &newerResult))
	})
}

func TestSignatureCompatibility(t *testing.T) {
	// Values without an epoch must have the same signing input as
	// before epochs were introduced, so that existing tags remain
	// valid. Values with an epoch must fail verification by code
	// that is unaware of epochs, so that such code rejects them
	// instead of silently applying different semantics.
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	keyHash := sha256.Sum256([]byte("key"))
	reference := object.MustNewSHA256V1LocalReference("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", 100, 0, 0, 0)
	timestamp := time.Unix(1000, 0)

	// The signing input as it was computed before epochs were
	// introduced, which also matches how older peers compute it
	// after discarding unknown fields.
	legacySigningInput, err := proto.Marshal(tag_pb.ValueSigningInput_builder{
		ReferenceFormat: reference.GetReferenceFormat().ToProto(),
		KeyHash:         keyHash[:],
		Value: tag_pb.Value_builder{
			Reference: reference.GetRawReference(),
			Timestamp: timestamppb.New(timestamp),
		}.Build(),
	}.Build())
	require.NoError(t, err)

	t.Run("WithoutEpoch", func(t *testing.T) {
		signedValue, err := (&tag.Value{Reference: reference, Timestamp: timestamp}).Sign(privateKey, keyHash)
		require.NoError(t, err)
		require.True(t, ed25519.Verify(publicKey, legacySigningInput, signedValue.Signature[:]))
	})

	t.Run("WithEpoch", func(t *testing.T) {
		epoch := time.Unix(0, 0)
		signedValue, err := (&tag.Value{Reference: reference, Timestamp: timestamp, Epoch: &epoch}).Sign(privateKey, keyHash)
		require.NoError(t, err)
		require.False(t, ed25519.Verify(publicKey, legacySigningInput, signedValue.Signature[:]))

		// It must still be valid according to code that is
		// aware of epochs, including after a round trip
		// through its Protobuf representation.
		key := tag.Key{
			SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(publicKey),
			Hash:               keyHash,
		}
		roundTripped, err := tag.NewSignedValueFromProto(signedValue.ToProto(), object.SHA256V1ReferenceFormat, key)
		require.NoError(t, err)
		require.True(t, roundTripped.Equal(signedValue))
		require.NotNil(t, roundTripped.Value.Epoch)
		require.True(t, roundTripped.Value.Epoch.Equal(epoch))

		// Stripping the epoch must invalidate the signature.
		stripped := signedValue
		stripped.Value.Epoch = nil
		_, err = tag.NewSignedValueFromProto(stripped.ToProto(), object.SHA256V1ReferenceFormat, key)
		require.Error(t, err)
	})
}

func TestNewValueFromProtoEpoch(t *testing.T) {
	reference := object.MustNewSHA256V1LocalReference("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", 100, 0, 0, 0)
	newValue := func(epoch *timestamppb.Timestamp) (tag.Value, error) {
		return tag.NewValueFromProto(tag_pb.Value_builder{
			Reference: reference.GetRawReference(),
			Timestamp: timestamppb.New(time.Unix(1000, 0)),
			Epoch:     epoch,
		}.Build(), object.SHA256V1ReferenceFormat)
	}

	t.Run("NoEpoch", func(t *testing.T) {
		value, err := newValue(nil)
		require.NoError(t, err)
		require.Nil(t, value.Epoch)
	})

	t.Run("Zero", func(t *testing.T) {
		// Epoch zero is distinct from the absence of an epoch.
		value, err := newValue(timestamppb.New(time.Unix(0, 0)))
		require.NoError(t, err)
		require.NotNil(t, value.Epoch)
		require.True(t, value.Epoch.Equal(time.Unix(0, 0)))
	})

	t.Run("BeforeUnixEpoch", func(t *testing.T) {
		// Storage backends may encode the absence of an epoch
		// as a negative value, so these must be rejected.
		_, err := newValue(timestamppb.New(time.Unix(-1, 0)))
		require.ErrorContains(t, err, "Epoch lies before the Unix epoch")
	})
}
