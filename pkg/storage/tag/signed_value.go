package tag

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Value of a tag. Tags can refer to a single root object, and they also
// keep track of a timestamp at which the tag's value was created.
//
// If multiple values are written for the same tag, the epoch and
// timestamp determine which value is kept. See CompareValues().
type Value struct {
	Reference object.LocalReference
	Timestamp time.Time

	// Epoch of the value. If nil, the epoch is equal to the
	// timestamp, meaning that the most recently created value is
	// preferred.
	Epoch *time.Time
}

// GetEffectiveEpoch returns the epoch of the value, which is equal to
// the timestamp if no epoch is set explicitly.
func (v *Value) GetEffectiveEpoch() time.Time {
	if v.Epoch != nil {
		return *v.Epoch
	}
	return v.Timestamp
}

// NewValueFromProto converts the value of a tag stored in a Protobuf
// message to a native type.
func NewValueFromProto(m *tag_pb.Value, referenceFormat object.ReferenceFormat) (Value, error) {
	if m == nil {
		return Value{}, status.Error(codes.InvalidArgument, "No value provided")
	}

	reference, err := referenceFormat.NewLocalReference(m.GetReference())
	if err != nil {
		return Value{}, util.StatusWrap(err, "Invalid reference")
	}

	timestamp := m.GetTimestamp()
	if err := timestamp.CheckValid(); err != nil {
		return Value{}, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid timestamp")
	}

	value := Value{
		Reference: reference,
		Timestamp: timestamp.AsTime(),
	}
	if m.HasEpoch() {
		epoch := m.GetEpoch()
		if err := epoch.CheckValid(); err != nil {
			return Value{}, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid epoch")
		}
		epochTime := epoch.AsTime()
		value.Epoch = &epochTime
	}
	return value, nil
}

// Equal returns whether two tag values are equal, namely if they refer
// to the same object, were created at the same point in time, and have
// the same epoch.
func (v *Value) Equal(other Value) bool {
	if v.Reference != other.Reference || !v.Timestamp.Equal(other.Timestamp) {
		return false
	}
	if v.Epoch == nil || other.Epoch == nil {
		return v.Epoch == nil && other.Epoch == nil
	}
	return v.Epoch.Equal(*other.Epoch)
}

// ToProto converts the value of a tag from the native type to a
// Protobuf message.
func (v *Value) ToProto() *tag_pb.Value {
	m := tag_pb.Value_builder{
		Reference: v.Reference.GetRawReference(),
		Timestamp: timestamppb.New(v.Timestamp),
	}.Build()
	if v.Epoch != nil {
		m.SetEpoch(timestamppb.New(*v.Epoch))
	}
	return m
}

func (v *Value) getSigningInput(keyHash [sha256.Size]byte) ([]byte, error) {
	valueSigningInput, err := proto.Marshal(tag_pb.ValueSigningInput_builder{
		ReferenceFormat: v.Reference.GetReferenceFormat().ToProto(),
		KeyHash:         keyHash[:],
		Value:           v.ToProto(),
	}.Build())
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to marshal value signing input")
	}
	return valueSigningInput, nil
}

// Sign the value of a tag. This allows consumers to validate that the
// value actually corresponds to a given key.
func (v *Value) Sign(privateKey ed25519.PrivateKey, keyHash [sha256.Size]byte) (SignedValue, error) {
	valueSigningInput, err := v.getSigningInput(keyHash)
	if err != nil {
		return SignedValue{}, err
	}
	return SignedValue{
		Value:     *v,
		Signature: *(*[ed25519.SignatureSize]byte)(ed25519.Sign(privateKey, valueSigningInput)),
	}, nil
}

// SignedValue contains the value of a tag and its signature. Instances
// of SignedValue should only be created in contexts where the signature
// of the tag has been validated.
type SignedValue struct {
	Value     Value
	Signature [ed25519.SignatureSize]byte
}

// NewSignedValueFromProto creates a signed value from a Protobuf
// message. It also validates the value's signature.
func NewSignedValueFromProto(m *tag_pb.SignedValue, referenceFormat object.ReferenceFormat, key Key) (SignedValue, error) {
	if m == nil {
		return SignedValue{}, status.Error(codes.InvalidArgument, "No signed value provided")
	}
	value, err := NewValueFromProto(m.GetValue(), referenceFormat)
	if err != nil {
		return SignedValue{}, err
	}
	signature := m.GetSignature()
	if len(signature) != ed25519.SignatureSize {
		return SignedValue{}, status.Errorf(codes.InvalidArgument, "Signature is %d bytes in size, while %d bytes were expected", len(signature), ed25519.SignatureSize)
	}
	return key.VerifySignature(value, (*[ed25519.SignatureSize]byte)(signature))
}

// NewSignedValueFromProtoWithoutVerification creates a signed value
// from a Protobuf message, without validating the value's signature.
// This may only be used in places where the sender of the message is
// trusted to have validated the signature, or where the receiver of
// the resulting value is known to validate it once more.
func NewSignedValueFromProtoWithoutVerification(m *tag_pb.SignedValue, referenceFormat object.ReferenceFormat) (SignedValue, error) {
	if m == nil {
		return SignedValue{}, status.Error(codes.InvalidArgument, "No signed value provided")
	}
	value, err := NewValueFromProto(m.GetValue(), referenceFormat)
	if err != nil {
		return SignedValue{}, err
	}
	signature := m.GetSignature()
	if len(signature) != ed25519.SignatureSize {
		return SignedValue{}, status.Errorf(codes.InvalidArgument, "Signature is %d bytes in size, while %d bytes were expected", len(signature), ed25519.SignatureSize)
	}
	return SignedValue{
		Value:     value,
		Signature: *(*[ed25519.SignatureSize]byte)(signature),
	}, nil
}

// Equal returns whether two signed tag values are equal, namely if they
// refer to the same object, were created at the same time, and have the
// same signature.
func (sv *SignedValue) Equal(other SignedValue) bool {
	return sv.Value.Equal(other.Value) && sv.Signature == other.Signature
}

// IsSet returns whether the signed value is set. Signed values that
// are not set are returned by Updater.UpdateTag() if the store does not
// report which value is associated with the tag.
func (sv *SignedValue) IsSet() bool {
	return sv.Value.Reference != object.LocalReference{}
}

// ToProto converts the signed value from the native type to a Protobuf
// message.
func (sv *SignedValue) ToProto() *tag_pb.SignedValue {
	return tag_pb.SignedValue_builder{
		Value:     sv.Value.ToProto(),
		Signature: sv.Signature[:],
	}.Build()
}

// CompareValues compares two signed values of the same tag, returning a
// positive value if a is preferred over b, a negative value if b is
// preferred over a, and zero if they are equal.
//
// Values having a higher epoch are preferred. Among values having the
// same epoch, the one created first is preferred. Remaining ties are
// broken by comparing the references and signatures, so that the order
// is total. Because the outcome only depends on the values, keeping
// the preferred value yields the same result regardless of the order
// in which values are received.
//
// The validity of leases is not taken into account. Storage backends
// prefer values whose lease is valid over values whose lease is not,
// before calling this function.
func CompareValues(a, b *SignedValue) int {
	if c := a.Value.GetEffectiveEpoch().Compare(b.Value.GetEffectiveEpoch()); c != 0 {
		return c
	}
	if c := b.Value.Timestamp.Compare(a.Value.Timestamp); c != 0 {
		return c
	}
	if c := bytes.Compare(b.Value.Reference.GetRawReference(), a.Value.Reference.GetRawReference()); c != 0 {
		return c
	}
	return bytes.Compare(b.Signature[:], a.Signature[:])
}
