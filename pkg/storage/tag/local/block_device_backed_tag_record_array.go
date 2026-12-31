package local

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Offsets of the fields of a serialized record. In serialized form, a
// record contains the following fields:
//
//   - Key signature Ed25519 public key 32 bytes
//   - Key hash                         32 bytes
//   - Value SHA256_V1 local reference  40 bytes
//   - Value timestamp                   8 bytes
//   - Value keep first                  1 byte
//   - Signed value Ed25519 signature   64 bytes
//   - Lease                             8 bytes
//   - Stored at                         8 bytes
//   - Hash table probing attempt        1 byte
//     Total: 194 bytes
const (
	recordOffsetKeyHash        = ed25519.PublicKeySize
	recordOffsetValueReference = recordOffsetKeyHash + sha256.Size
	recordOffsetValueTimestamp = recordOffsetValueReference + object.SHA256V1ReferenceSizeBytes
	recordOffsetValueKeepFirst = recordOffsetValueTimestamp + 8
	recordOffsetSignature      = recordOffsetValueKeepFirst + 1
	recordOffsetLease          = recordOffsetSignature + ed25519.SignatureSize
	recordOffsetStoredAt       = recordOffsetLease + 8
	recordOffsetAttempt        = recordOffsetStoredAt + 8

	// blockDeviceBackedReferenceTagRecordSize is the size of a
	// single serialized record in bytes.
	blockDeviceBackedReferenceTagRecordSize = recordOffsetAttempt + 1
)

type blockDeviceBackedTagRecordArray struct {
	device blockdevice.BlockDevice
}

// NewBlockDeviceBackedReferenceTagRecordArray creates a record array
// for storing tags that is backed by a block device. By using a block
// device, tags can be persisted across restarts.
func NewBlockDeviceBackedReferenceTagRecordArray(device blockdevice.BlockDevice) lossymap.RecordArray[tag.Key, ValueWithLease, tag.Key] {
	return &blockDeviceBackedTagRecordArray{
		device: device,
	}
}

func (lra *blockDeviceBackedTagRecordArray) Get(index uint64, lookupKey tag.Key) (lossymap.Record[tag.Key, ValueWithLease], error) {
	// Read the record from disk.
	var record [blockDeviceBackedReferenceTagRecordSize]byte
	if _, err := lra.device.ReadAt(record[:], int64(index)*blockDeviceBackedReferenceTagRecordSize); err != nil {
		return lossymap.Record[tag.Key, ValueWithLease]{}, err
	}

	// Read the tag.
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(record[:]),
		Hash:               *(*[sha256.Size]byte)(record[recordOffsetKeyHash:]),
	}

	// Read the value.
	valueReference, err := object.SHA256V1ReferenceFormat.NewLocalReference(
		record[recordOffsetValueReference:recordOffsetValueTimestamp],
	)
	if err != nil {
		return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
	}
	valueTimestamp := int64(binary.LittleEndian.Uint64(record[recordOffsetValueTimestamp:]))
	var valueKeepFirst bool
	switch record[recordOffsetValueKeepFirst] {
	case 0:
	case 1:
		valueKeepFirst = true
	default:
		return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
	}

	// Only verify the signature of the record that is looked up.
	// The map never returns records of other keys, so their
	// signed values are left unverified until they are looked up.
	value := tag.Value{
		Reference: valueReference,
		Timestamp: time.Unix(valueTimestamp/1e9, valueTimestamp%1e9),
		KeepFirst: valueKeepFirst,
	}
	signature := (*[ed25519.SignatureSize]byte)(record[recordOffsetSignature:])
	if key == lookupKey {
		if _, err := key.VerifySignature(value, signature); err != nil {
			return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
		}
	}

	valueWithLease := ValueWithLease{
		SignedValue: tag.SignedValue{
			Value:     value,
			Signature: *signature,
		},
		Lease: object_flatbacked.Lease(binary.LittleEndian.Uint64(record[recordOffsetLease:])),
	}
	if valueKeepFirst {
		valueWithLease.StoredAt = time.Unix(0, int64(binary.LittleEndian.Uint64(record[recordOffsetStoredAt:])))
	}
	return lossymap.Record[tag.Key, ValueWithLease]{
		RecordKey: lossymap.RecordKey[tag.Key]{
			Key:     key,
			Attempt: uint8(record[recordOffsetAttempt]),
		},
		Value: valueWithLease,
	}, nil
}

func (lra *blockDeviceBackedTagRecordArray) Put(index uint64, record lossymap.Record[tag.Key, ValueWithLease], unused tag.Key) error {
	valueReference := record.Value.SignedValue.Value.Reference
	if valueReference.GetReferenceFormat().ToProto() != object_pb.ReferenceFormat_SHA256_V1 {
		return status.Error(codes.Unimplemented, "This implementation only supports reference format SHA256_V1")
	}

	// Marshal the reference and lease.
	var rawRecord [blockDeviceBackedReferenceTagRecordSize]byte
	copy(rawRecord[:], record.RecordKey.Key.SignaturePublicKey[:])
	copy(rawRecord[recordOffsetKeyHash:], record.RecordKey.Key.Hash[:])
	copy(rawRecord[recordOffsetValueReference:], valueReference.GetRawReference())
	binary.LittleEndian.PutUint64(rawRecord[recordOffsetValueTimestamp:], uint64(record.Value.SignedValue.Value.Timestamp.UnixNano()))
	copy(rawRecord[recordOffsetSignature:], record.Value.SignedValue.Signature[:])
	binary.LittleEndian.PutUint64(rawRecord[recordOffsetLease:], uint64(record.Value.Lease))
	if record.Value.SignedValue.Value.KeepFirst {
		rawRecord[recordOffsetValueKeepFirst] = 1
		binary.LittleEndian.PutUint64(rawRecord[recordOffsetStoredAt:], uint64(record.Value.StoredAt.UnixNano()))
	}
	rawRecord[recordOffsetAttempt] = record.RecordKey.Attempt

	if _, err := lra.device.WriteAt(rawRecord[:], int64(index)*blockDeviceBackedReferenceTagRecordSize); err != nil {
		return util.StatusWrap(err, "Failed to write lease record")
	}
	return nil
}

func (*blockDeviceBackedTagRecordArray) Drop(record lossymap.Record[tag.Key, ValueWithLease], unused tag.Key) {
}
