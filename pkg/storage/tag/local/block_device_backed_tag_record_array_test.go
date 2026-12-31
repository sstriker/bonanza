package local_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"path/filepath"
	"testing"
	"time"

	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	"bonanza.build/pkg/storage/tag"
	tag_local "bonanza.build/pkg/storage/tag/local"

	"github.com/buildbarn/bb-storage/pkg/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/stretchr/testify/require"
)

func TestBlockDeviceBackedTagRecordArray(t *testing.T) {
	recordSize := tag_local.TagRecordArrayFactory.GetBlockDeviceBackedRecordSize()
	require.Equal(t, 194, recordSize)
	blockDevice, _, _, err := blockdevice.NewBlockDeviceFromFile(filepath.Join(t.TempDir(), "tags"), 4*recordSize, true)
	require.NoError(t, err)
	recordArray := tag_local.TagRecordArrayFactory.NewBlockDeviceBackedRecordArray(blockDevice)

	_, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
		Hash:               sha256.Sum256([]byte("key")),
	}

	for i, keepFirst := range []bool{false, true} {
		// Both kinds of values are preserved, together with
		// the lease and probing attempt. The time at which a
		// claim was stored is preserved as well, while it is
		// not stored for other values.
		value := tag.Value{
			Reference: object.MustNewSHA256V1LocalReference("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", 100, 0, 0, 0),
			Timestamp: time.Unix(1000, 123),
			KeepFirst: keepFirst,
		}
		signedValue, err := value.Sign(privateKey, key.Hash)
		require.NoError(t, err)
		record := lossymap.Record[tag.Key, tag_local.ValueWithLease]{
			RecordKey: lossymap.RecordKey[tag.Key]{Key: key, Attempt: 2},
			Value: tag_local.ValueWithLease{
				SignedValue: signedValue,
				Lease:       object_flatbacked.Lease(123),
				StoredAt:    time.Unix(2000, 456),
			},
		}
		require.NoError(t, recordArray.Put(uint64(i), record, key))

		readRecord, err := recordArray.Get(uint64(i), key)
		require.NoError(t, err)
		require.Equal(t, record.RecordKey, readRecord.RecordKey)
		require.True(t, readRecord.Value.SignedValue.Equal(signedValue))
		require.Equal(t, object_flatbacked.Lease(123), readRecord.Value.Lease)
		if keepFirst {
			require.True(t, readRecord.Value.StoredAt.Equal(time.Unix(2000, 456)))
		} else {
			require.True(t, readRecord.Value.StoredAt.IsZero())
		}
	}
	require.NoError(t, blockDevice.Close())
}

func TestBlockDeviceBackedReferenceTagRecordArray(t *testing.T) {
	blockDevice, _, _, err := blockdevice.NewBlockDeviceFromFile(
		filepath.Join(t.TempDir(), "tags"),
		2*tag_local.TagRecordArrayFactory.GetBlockDeviceBackedRecordSize(),
		/* zeroInitialize = */ true,
	)
	require.NoError(t, err)
	recordArray := tag_local.NewBlockDeviceBackedReferenceTagRecordArray(blockDevice)

	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: [ed25519.PublicKeySize]byte(publicKey),
		Hash:               [sha256.Size]byte{1},
	}
	otherKey := tag.Key{
		SignaturePublicKey: [ed25519.PublicKeySize]byte(publicKey),
		Hash:               [sha256.Size]byte{2},
	}
	value := tag.Value{
		Reference: object.MustNewSHA256V1LocalReference("1ef1272045cce7d38071c287742edf54ef0c016e78352d2bc8ba11691414c150", 99543, 7, 40, 375665),
		Timestamp: time.Unix(1762284528, 0),
	}
	signedValue, err := value.Sign(privateKey, key.Hash)
	require.NoError(t, err)
	badSignedValue := signedValue
	badSignedValue.Signature[0] ^= 1

	record := lossymap.Record[tag.Key, tag_local.ValueWithLease]{
		RecordKey: lossymap.RecordKey[tag.Key]{Key: key, Attempt: 3},
		Value:     tag_local.ValueWithLease{SignedValue: signedValue, Lease: 42},
	}
	badRecord := record
	badRecord.Value.SignedValue = badSignedValue
	require.NoError(t, recordArray.Put(0, record, key))
	require.NoError(t, recordArray.Put(1, badRecord, key))

	t.Run("EmptyRecord", func(t *testing.T) {
		// Zero-initialized records must not be returned.
		blockDevice, _, _, err := blockdevice.NewBlockDeviceFromFile(
			filepath.Join(t.TempDir(), "tags"),
			tag_local.TagRecordArrayFactory.GetBlockDeviceBackedRecordSize(),
			/* zeroInitialize = */ true,
		)
		require.NoError(t, err)
		_, err = tag_local.NewBlockDeviceBackedReferenceTagRecordArray(blockDevice).Get(0, key)
		require.Equal(t, lossymap.ErrRecordInvalidOrExpired, err)
	})

	t.Run("ValidSignature", func(t *testing.T) {
		got, err := recordArray.Get(0, key)
		require.NoError(t, err)
		require.Equal(t, record.RecordKey, got.RecordKey)
		require.True(t, signedValue.Equal(got.Value.SignedValue))
		require.Equal(t, record.Value.Lease, got.Value.Lease)
	})

	t.Run("InvalidSignature", func(t *testing.T) {
		// Records of the key that is looked up must have a
		// valid signature.
		_, err := recordArray.Get(1, key)
		require.Equal(t, lossymap.ErrRecordInvalidOrExpired, err)
	})

	t.Run("InvalidSignatureOtherKey", func(t *testing.T) {
		// Records of other keys are only used for probing, so
		// their signatures are not validated.
		got, err := recordArray.Get(1, otherKey)
		require.NoError(t, err)
		require.Equal(t, badRecord.RecordKey, got.RecordKey)
		require.True(t, badSignedValue.Equal(got.Value.SignedValue))
	})

	t.Run("CorruptRecordOfOtherKey", func(t *testing.T) {
		// A corrupt record of another key that is encountered
		// while probing should not hide the record that is
		// looked up.
		tagsMap := lossymap.NewHashMap(
			recordArray,
			// Hash for which the first attempt uses index 1,
			// and the second one uses index 0.
			func(k *tag.Key) uint64 { return 0 },
			2,
			tag_local.CompareValuesWithLease,
			2,
			2,
			"CorruptRecordOfOtherKey",
		)
		otherRecord := badRecord
		otherRecord.RecordKey = lossymap.RecordKey[tag.Key]{Key: otherKey, Attempt: 1}
		require.NoError(t, recordArray.Put(1, otherRecord, otherKey))
		goodRecord := record
		goodRecord.RecordKey = lossymap.RecordKey[tag.Key]{Key: key, Attempt: 1}
		require.NoError(t, recordArray.Put(0, goodRecord, key))

		got, err := tagsMap.Get(key, key)
		require.NoError(t, err)
		require.True(t, signedValue.Equal(got.SignedValue))
	})
}
