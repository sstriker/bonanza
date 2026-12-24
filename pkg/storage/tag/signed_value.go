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
// keep track of a timestamp at which the tag's value was created. The
// timestamp is used to support overwriting tags reliably, as it may be
// used to determine which value is the newest.
//
// If KeepFirst is set, the value is a claim: of the values that are
// written for the tag, storage keeps the one that was created first.
type Value struct {
	Reference object.LocalReference
	Timestamp time.Time
	KeepFirst bool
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

	return Value{
		Reference: reference,
		Timestamp: timestamp.AsTime(),
		KeepFirst: m.GetKeepFirst(),
	}, nil
}

// Equal returns whether two tag values are equal, namely if they refer
// to the same object, were created at the same point in time, and are
// either both claims or both not.
func (v *Value) Equal(other Value) bool {
	return v.Reference == other.Reference && v.Timestamp.Equal(other.Timestamp) && v.KeepFirst == other.KeepFirst
}

// ToProto converts the value of a tag from the native type to a
// Protobuf message.
func (v *Value) ToProto() *tag_pb.Value {
	return tag_pb.Value_builder{
		Reference: v.Reference.GetRawReference(),
		Timestamp: timestamppb.New(v.Timestamp),
		KeepFirst: v.KeepFirst,
	}.Build()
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

// Equal returns whether two signed tag values are equal, namely if they
// refer to the same object, were created at the same time, and have the
// same signature.
func (sv *SignedValue) Equal(other SignedValue) bool {
	return sv.Value.Equal(other.Value) && sv.Signature == other.Signature
}

// ToProto converts the signed value from the native type to a Protobuf
// message.
func (sv *SignedValue) ToProto() *tag_pb.SignedValue {
	return tag_pb.SignedValue_builder{
		Value:     sv.Value.ToProto(),
		Signature: sv.Signature[:],
	}.Build()
}

// CompareClaims compares two claims of the same tag. It returns a
// negative value if a is preferred over b, a positive value if b is
// preferred over a, and zero if they are equal. Leases are not
// considered: callers decide which claims are still valid.
//
// The claim that was signed first is preferred. Claims that were
// signed at the same time are ordered by reference, and then by
// signature, so that the order is total and only depends on the
// values. Storage shards keep the preferred claim among the ones whose
// leases are valid, and the mirrored layer uses it to choose between
// claims that replicas hold, so that the same one is chosen regardless
// of the order in which claims arrive.
func CompareClaims(a, b *SignedValue) int {
	if c := a.Value.Timestamp.Compare(b.Value.Timestamp); c != 0 {
		return c
	}
	if c := bytes.Compare(a.Value.Reference.GetRawReference(), b.Value.Reference.GetRawReference()); c != 0 {
		return c
	}
	return bytes.Compare(a.Signature[:], b.Signature[:])
}
