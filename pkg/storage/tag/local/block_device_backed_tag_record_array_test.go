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
		require.NoError(t, recordArray.Put(uint64(i), record, struct{}{}))

		readRecord, err := recordArray.Get(uint64(i), struct{}{})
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
