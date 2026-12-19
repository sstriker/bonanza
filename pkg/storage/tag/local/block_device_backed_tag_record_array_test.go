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
	blockDevice, _, _, err := blockdevice.NewBlockDeviceFromFile(filepath.Join(t.TempDir(), "tags"), 4*recordSize, true)
	require.NoError(t, err)
	recordArray := tag_local.TagRecordArrayFactory.NewBlockDeviceBackedRecordArray(blockDevice)

	_, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
		Hash:               sha256.Sum256([]byte("key")),
	}
	value := tag.Value{
		Reference: object.MustNewSHA256V1LocalReference("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", 100, 0, 0, 0),
		Timestamp: time.Unix(1000, 0),
	}
	signedValue, err := value.Sign(privateKey, key.Hash)
	require.NoError(t, err)
	record := lossymap.Record[tag.Key, tag_local.ValueWithLease]{
		RecordKey: lossymap.RecordKey[tag.Key]{Key: key, Attempt: 2},
		Value: tag_local.ValueWithLease{
			SignedValue: signedValue,
			Lease:       object_flatbacked.Lease(123),
		},
	}

	t.Run("RoundTrip", func(t *testing.T) {
		require.NoError(t, recordArray.Put(1, record, struct{}{}))

		// Reading the record multiple times must yield the
		// same result, regardless of whether its signature
		// was verified previously.
		for range 2 {
			readRecord, err := recordArray.Get(1, struct{}{})
			require.NoError(t, err)
			require.Equal(t, record.RecordKey, readRecord.RecordKey)
			require.True(t, readRecord.Value.SignedValue.Equal(signedValue))
			require.Equal(t, record.Value.Lease, readRecord.Value.Lease)
		}

		// Changing the lease, which is not covered by the
		// signature, must be reflected.
		renewedRecord := record
		renewedRecord.Value.Lease = 456
		require.NoError(t, recordArray.Put(1, renewedRecord, struct{}{}))
		readRecord, err := recordArray.Get(1, struct{}{})
		require.NoError(t, err)
		require.Equal(t, object_flatbacked.Lease(456), readRecord.Value.Lease)
	})

	t.Run("CorruptedAfterVerification", func(t *testing.T) {
		// A record whose contents change after its signature
		// was verified must be verified again.
		require.NoError(t, recordArray.Put(2, record, struct{}{}))
		_, err := recordArray.Get(2, struct{}{})
		require.NoError(t, err)

		var rawRecord [1]byte
		_, err = blockDevice.ReadAt(rawRecord[:], int64(3*recordSize-30))
		require.NoError(t, err)
		rawRecord[0] ^= 1
		_, err = blockDevice.WriteAt(rawRecord[:], int64(3*recordSize-30))
		require.NoError(t, err)

		_, err = recordArray.Get(2, struct{}{})
		require.Equal(t, lossymap.ErrRecordInvalidOrExpired, err)
	})
}

func TestBlockDeviceBackedTagRecordArrayEpoch(t *testing.T) {
	// Records must preserve whether the value has an epoch, and its
	// value. Otherwise signature verification fails.
	recordSize := tag_local.TagRecordArrayFactory.GetBlockDeviceBackedRecordSize()
	require.Equal(t, 193, recordSize)
	blockDevice, _, _, err := blockdevice.NewBlockDeviceFromFile(filepath.Join(t.TempDir(), "tags"), 4*recordSize, true)
	require.NoError(t, err)
	recordArray := tag_local.TagRecordArrayFactory.NewBlockDeviceBackedRecordArray(blockDevice)

	_, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
		Hash:               sha256.Sum256([]byte("key")),
	}
	zero := time.Unix(0, 0)
	nonZero := time.Unix(1234, 5678)
	for i, epoch := range []*time.Time{nil, &zero, &nonZero} {
		value := tag.Value{
			Reference: object.MustNewSHA256V1LocalReference("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", 100, 0, 0, 0),
			Timestamp: time.Unix(1000, 123),
			Epoch:     epoch,
		}
		signedValue, err := value.Sign(privateKey, key.Hash)
		require.NoError(t, err)
		require.NoError(t, recordArray.Put(uint64(i), lossymap.Record[tag.Key, tag_local.ValueWithLease]{
			RecordKey: lossymap.RecordKey[tag.Key]{Key: key},
			Value: tag_local.ValueWithLease{
				SignedValue: signedValue,
				Lease:       1,
			},
		}, struct{}{}))

		readRecord, err := recordArray.Get(uint64(i), struct{}{})
		require.NoError(t, err)
		require.True(t, readRecord.Value.SignedValue.Equal(signedValue))
		if epoch == nil {
			require.Nil(t, readRecord.Value.SignedValue.Value.Epoch)
		} else {
			require.True(t, readRecord.Value.SignedValue.Value.Epoch.Equal(*epoch))
		}
	}
}
