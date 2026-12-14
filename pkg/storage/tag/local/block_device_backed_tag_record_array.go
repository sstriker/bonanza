package local

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"sync"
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

const (
	// blockDeviceBackedReferenceTagRecordSize is the size of a
	// single serialized record in bytes. In serialized form, a
	// record contains the following fields:
	//
	// - Key signature Ed1559 public key  32 bytes
	// - Key hash                         32 bytes
	// - Value SHA256_V1 local reference  40 bytes
	// - Value timestamp                   8 bytes
	// - Signed value Ed25519 signature   64 bytes
	// - Lease                             8 bytes
	// - Hash table probing attempt        1 bytes
	//                            Total: 185 bytes
	blockDeviceBackedReferenceTagRecordSize = ed25519.PublicKeySize + sha256.Size + object.SHA256V1ReferenceSizeBytes + 8 + ed25519.SignatureSize + 8 + 1

	// blockDeviceBackedReferenceTagRecordSignedSize is the size of
	// the leading part of a serialized record whose contents are
	// covered by the signature, including the signature itself.
	blockDeviceBackedReferenceTagRecordSignedSize = ed25519.PublicKeySize + sha256.Size + object.SHA256V1ReferenceSizeBytes + 8 + ed25519.SignatureSize

	// verifiedRecordsCacheSize is the number of records for which
	// the outcome of signature verification is cached.
	verifiedRecordsCacheSize = 64
)

type blockDeviceBackedTagRecordArray struct {
	device blockdevice.BlockDevice

	// Signatures of records are verified every time they are read.
	// Updating a tag causes the same records to be read multiple
	// times (e.g., by the store to obtain the existing value, and
	// by the hash map when inserting the new value). Cache the
	// signed parts of records that were verified most recently,
	// indexed by record index, so that records that are read again
	// unmodified don't need to be verified again.
	verifiedRecordsLock sync.Mutex
	verifiedRecords     [verifiedRecordsCacheSize]verifiedRecord
}

type verifiedRecord struct {
	index      uint64
	valid      bool
	signedPart [blockDeviceBackedReferenceTagRecordSignedSize]byte
}

// isVerified returns whether the signed part of the record stored at a
// given index was verified previously.
func (lra *blockDeviceBackedTagRecordArray) isVerified(index uint64, signedPart *[blockDeviceBackedReferenceTagRecordSignedSize]byte) bool {
	lra.verifiedRecordsLock.Lock()
	defer lra.verifiedRecordsLock.Unlock()
	vr := &lra.verifiedRecords[index%verifiedRecordsCacheSize]
	return vr.valid && vr.index == index && vr.signedPart == *signedPart
}

// setVerified records that the signed part of the record stored at a
// given index has a valid signature.
func (lra *blockDeviceBackedTagRecordArray) setVerified(index uint64, signedPart *[blockDeviceBackedReferenceTagRecordSignedSize]byte) {
	lra.verifiedRecordsLock.Lock()
	defer lra.verifiedRecordsLock.Unlock()
	lra.verifiedRecords[index%verifiedRecordsCacheSize] = verifiedRecord{
		index:      index,
		valid:      true,
		signedPart: *signedPart,
	}
}

// NewBlockDeviceBackedReferenceTagRecordArray creates a record array
// for storing tags that is backed by a block device. By using a block
// device, tags can be persisted across restarts.
func NewBlockDeviceBackedReferenceTagRecordArray(device blockdevice.BlockDevice) lossymap.RecordArray[tag.Key, ValueWithLease, struct{}] {
	return &blockDeviceBackedTagRecordArray{
		device: device,
	}
}

func (lra *blockDeviceBackedTagRecordArray) Get(index uint64, unused struct{}) (lossymap.Record[tag.Key, ValueWithLease], error) {
	// Read the record from disk.
	var record [blockDeviceBackedReferenceTagRecordSize]byte
	if _, err := lra.device.ReadAt(record[:], int64(index)*blockDeviceBackedReferenceTagRecordSize); err != nil {
		return lossymap.Record[tag.Key, ValueWithLease]{}, err
	}

	// Read the tag.
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(record[:]),
		Hash:               *(*[sha256.Size]byte)(record[ed25519.PublicKeySize:]),
	}

	// Read the value.
	valueReference, err := object.SHA256V1ReferenceFormat.NewLocalReference(
		record[ed25519.PublicKeySize+sha256.Size : ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes],
	)
	if err != nil {
		return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
	}
	valueTimestamp := int64(binary.LittleEndian.Uint64(record[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes:]))

	// Verify the value's signature, unless the record was verified
	// recently.
	value := tag.Value{
		Reference: valueReference,
		Timestamp: time.Unix(valueTimestamp/1e9, valueTimestamp%1e9),
	}
	signature := (*[ed25519.SignatureSize]byte)(record[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8:])
	signedPart := (*[blockDeviceBackedReferenceTagRecordSignedSize]byte)(record[:])
	var signedValue tag.SignedValue
	if lra.isVerified(index, signedPart) {
		signedValue = tag.SignedValue{
			Value:     value,
			Signature: *signature,
		}
	} else {
		signedValue, err = key.VerifySignature(value, signature)
		if err != nil {
			return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
		}
		lra.setVerified(index, signedPart)
	}

	return lossymap.Record[tag.Key, ValueWithLease]{
		RecordKey: lossymap.RecordKey[tag.Key]{
			Key:     key,
			Attempt: uint8(record[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8+ed25519.SignatureSize+8]),
		},
		Value: ValueWithLease{
			SignedValue: signedValue,
			Lease:       object_flatbacked.Lease(binary.LittleEndian.Uint64(record[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8+ed25519.SignatureSize:])),
		},
	}, nil
}

func (lra *blockDeviceBackedTagRecordArray) Put(index uint64, record lossymap.Record[tag.Key, ValueWithLease], unused struct{}) error {
	valueReference := record.Value.SignedValue.Value.Reference
	if valueReference.GetReferenceFormat().ToProto() != object_pb.ReferenceFormat_SHA256_V1 {
		return status.Error(codes.Unimplemented, "This implementation only supports reference format SHA256_V1")
	}

	// Marshal the reference and lease.
	var rawRecord [blockDeviceBackedReferenceTagRecordSize]byte
	copy(rawRecord[:], record.RecordKey.Key.SignaturePublicKey[:])
	copy(rawRecord[ed25519.PublicKeySize:], record.RecordKey.Key.Hash[:])
	copy(rawRecord[ed25519.PublicKeySize+sha256.Size:], valueReference.GetRawReference())
	binary.LittleEndian.PutUint64(rawRecord[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes:], uint64(record.Value.SignedValue.Value.Timestamp.UnixNano()))
	copy(rawRecord[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8:], record.Value.SignedValue.Signature[:])
	binary.LittleEndian.PutUint64(rawRecord[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8+ed25519.SignatureSize:], uint64(record.Value.Lease))
	rawRecord[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8+ed25519.SignatureSize+8] = record.RecordKey.Attempt

	if _, err := lra.device.WriteAt(rawRecord[:], int64(index)*blockDeviceBackedReferenceTagRecordSize); err != nil {
		return util.StatusWrap(err, "Failed to write lease record")
	}
	return nil
}

func (*blockDeviceBackedTagRecordArray) Drop(record lossymap.Record[tag.Key, ValueWithLease], unused struct{}) {
}
