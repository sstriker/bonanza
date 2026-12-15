package local

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"math"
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
	// - Value epoch                       8 bytes
	// - Signed value Ed25519 signature   64 bytes
	// - Lease                             8 bytes
	// - Hash table probing attempt        1 bytes
	// - FNV-1a checksum of the above      8 bytes
	//                            Total: 201 bytes
	//
	// The timestamp and epoch are stored as the number of
	// nanoseconds since the Unix epoch. If the value has no epoch,
	// the epoch is stored as the lowest 64-bit signed integer.
	//
	// Records written by versions that did not store the epoch are
	// smaller. As the records no longer line up, all of these fail
	// signature verification and are treated as being absent.
	blockDeviceBackedReferenceTagRecordSize           = blockDeviceBackedReferenceTagRecordChecksumOffset + 8
	blockDeviceBackedReferenceTagRecordChecksumOffset = blockDeviceBackedReferenceTagRecordSignedSize + 8 + 1

	// blockDeviceBackedReferenceTagRecordSignedSize is the size of
	// the leading part of a serialized record whose contents are
	// covered by the signature, including the signature itself.
	blockDeviceBackedReferenceTagRecordSignedSize = blockDeviceBackedReferenceTagRecordSignatureOffset + ed25519.SignatureSize

	blockDeviceBackedReferenceTagRecordReferenceOffset = ed25519.PublicKeySize + sha256.Size
	blockDeviceBackedReferenceTagRecordTimestampOffset = blockDeviceBackedReferenceTagRecordReferenceOffset + object.SHA256V1ReferenceSizeBytes
	blockDeviceBackedReferenceTagRecordEpochOffset     = blockDeviceBackedReferenceTagRecordTimestampOffset + 8
	blockDeviceBackedReferenceTagRecordSignatureOffset = blockDeviceBackedReferenceTagRecordEpochOffset + 8
	blockDeviceBackedReferenceTagRecordLeaseOffset     = blockDeviceBackedReferenceTagRecordSignedSize
	blockDeviceBackedReferenceTagRecordAttemptOffset   = blockDeviceBackedReferenceTagRecordLeaseOffset + 8

	// blockDeviceBackedReferenceTagRecordNoEpoch is the value of the
	// epoch field of records whose value has no epoch.
	blockDeviceBackedReferenceTagRecordNoEpoch = math.MinInt64

	// verifiedRecordsCacheSize is the number of records for which
	// the outcome of signature verification is cached.
	verifiedRecordsCacheSize = 64
)

type blockDeviceBackedTagRecordArray struct {
	device                 blockdevice.BlockDevice
	verifySignaturesOnRead bool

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
//
// Signatures of values must be verified before records are written,
// which tag.NewUpdaterServer always does. Records carry a checksum to
// detect corruption. If verifySignaturesOnRead is set, the signature
// of the value is verified once more every time a record is read,
// which includes the reads that are performed as part of writes.
// Records that were verified recently are not verified again.
func NewBlockDeviceBackedReferenceTagRecordArray(device blockdevice.BlockDevice, verifySignaturesOnRead bool) lossymap.RecordArray[tag.Key, ValueWithLease, struct{}] {
	return &blockDeviceBackedTagRecordArray{
		device:                 device,
		verifySignaturesOnRead: verifySignaturesOnRead,
	}
}

// blockDeviceBackedReferenceTagRecordChecksum computes the checksum
// that is stored at the end of every record. It allows records that
// were never written, were written partially or got corrupted to be
// told apart from valid ones, without verifying the signature of the
// value. It provides no protection against a party that is able to
// write to the block device.
func blockDeviceBackedReferenceTagRecordChecksum(record *[blockDeviceBackedReferenceTagRecordSize]byte) uint64 {
	h := uint64(14695981039346656037)
	for _, c := range record[:blockDeviceBackedReferenceTagRecordChecksumOffset] {
		h = (h ^ uint64(c)) * 1099511628211
	}
	return h
}

func (lra *blockDeviceBackedTagRecordArray) Get(index uint64, unused struct{}) (lossymap.Record[tag.Key, ValueWithLease], error) {
	// Read the record from disk.
	var record [blockDeviceBackedReferenceTagRecordSize]byte
	if _, err := lra.device.ReadAt(record[:], int64(index)*blockDeviceBackedReferenceTagRecordSize); err != nil {
		return lossymap.Record[tag.Key, ValueWithLease]{}, err
	}

	if binary.LittleEndian.Uint64(record[blockDeviceBackedReferenceTagRecordChecksumOffset:]) != blockDeviceBackedReferenceTagRecordChecksum(&record) {
		return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
	}

	// Read the tag.
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(record[:]),
		Hash:               *(*[sha256.Size]byte)(record[ed25519.PublicKeySize:]),
	}

	// Read the value.
	valueReference, err := object.SHA256V1ReferenceFormat.NewLocalReference(
		record[blockDeviceBackedReferenceTagRecordReferenceOffset:blockDeviceBackedReferenceTagRecordTimestampOffset],
	)
	if err != nil {
		return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
	}
	valueTimestamp := int64(binary.LittleEndian.Uint64(record[blockDeviceBackedReferenceTagRecordTimestampOffset:]))
	value := tag.Value{
		Reference: valueReference,
		Timestamp: time.Unix(0, valueTimestamp),
	}
	if valueEpoch := int64(binary.LittleEndian.Uint64(record[blockDeviceBackedReferenceTagRecordEpochOffset:])); valueEpoch != blockDeviceBackedReferenceTagRecordNoEpoch {
		epoch := time.Unix(0, valueEpoch)
		value.Epoch = &epoch
	}

	// Verify the value's signature, unless the record was verified
	// recently, or the signature was verified when the record was
	// written and the checksum matches.
	signature := (*[ed25519.SignatureSize]byte)(record[blockDeviceBackedReferenceTagRecordSignatureOffset:])
	signedPart := (*[blockDeviceBackedReferenceTagRecordSignedSize]byte)(record[:])
	var signedValue tag.SignedValue
	if !lra.verifySignaturesOnRead || lra.isVerified(index, signedPart) {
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
			Attempt: uint8(record[blockDeviceBackedReferenceTagRecordAttemptOffset]),
		},
		Value: ValueWithLease{
			SignedValue: signedValue,
			Lease:       object_flatbacked.Lease(binary.LittleEndian.Uint64(record[blockDeviceBackedReferenceTagRecordLeaseOffset:])),
		},
	}, nil
}

func (lra *blockDeviceBackedTagRecordArray) Put(index uint64, record lossymap.Record[tag.Key, ValueWithLease], unused struct{}) error {
	value := &record.Value.SignedValue.Value
	if value.Reference.GetReferenceFormat().ToProto() != object_pb.ReferenceFormat_SHA256_V1 {
		return status.Error(codes.Unimplemented, "This implementation only supports reference format SHA256_V1")
	}

	// Marshal the reference and lease.
	var rawRecord [blockDeviceBackedReferenceTagRecordSize]byte
	copy(rawRecord[:], record.RecordKey.Key.SignaturePublicKey[:])
	copy(rawRecord[ed25519.PublicKeySize:], record.RecordKey.Key.Hash[:])
	copy(rawRecord[blockDeviceBackedReferenceTagRecordReferenceOffset:], value.Reference.GetRawReference())
	binary.LittleEndian.PutUint64(rawRecord[blockDeviceBackedReferenceTagRecordTimestampOffset:], uint64(value.Timestamp.UnixNano()))
	epoch := int64(blockDeviceBackedReferenceTagRecordNoEpoch)
	if value.Epoch != nil {
		epoch = value.Epoch.UnixNano()
	}
	binary.LittleEndian.PutUint64(rawRecord[blockDeviceBackedReferenceTagRecordEpochOffset:], uint64(epoch))
	copy(rawRecord[blockDeviceBackedReferenceTagRecordSignatureOffset:], record.Value.SignedValue.Signature[:])
	binary.LittleEndian.PutUint64(rawRecord[blockDeviceBackedReferenceTagRecordLeaseOffset:], uint64(record.Value.Lease))
	rawRecord[blockDeviceBackedReferenceTagRecordAttemptOffset] = record.RecordKey.Attempt
	binary.LittleEndian.PutUint64(rawRecord[blockDeviceBackedReferenceTagRecordChecksumOffset:], blockDeviceBackedReferenceTagRecordChecksum(&rawRecord))

	if _, err := lra.device.WriteAt(rawRecord[:], int64(index)*blockDeviceBackedReferenceTagRecordSize); err != nil {
		return util.StatusWrap(err, "Failed to write lease record")
	}
	return nil
}

func (*blockDeviceBackedTagRecordArray) Drop(record lossymap.Record[tag.Key, ValueWithLease], unused struct{}) {
}
