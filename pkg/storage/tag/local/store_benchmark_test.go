package local_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"path/filepath"
	"testing"
	"time"

	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	"bonanza.build/pkg/storage/tag"
	tag_local "bonanza.build/pkg/storage/tag/local"

	"github.com/buildbarn/bb-storage/pkg/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/stretchr/testify/require"
)

const benchmarkTagsCount = 1024

type benchmarkTag struct {
	key         tag.Key
	signedValue tag.SignedValue
}

func newBenchmarkStore(b *testing.B, onBlockDevice bool) tag.Store[object.Namespace, object_flatbacked.Lease] {
	const recordCount = 16411
	recordArray := tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(recordCount)
	if onBlockDevice {
		blockDevice, _, _, err := blockdevice.NewBlockDeviceFromFile(
			filepath.Join(b.TempDir(), "tags"),
			recordCount*tag_local.TagRecordArrayFactory.GetBlockDeviceBackedRecordSize(),
			true,
		)
		require.NoError(b, err)
		recordArray = tag_local.TagRecordArrayFactory.NewBlockDeviceBackedRecordArray(blockDevice)
	}
	tagsMap := lossymap.NewHashMap(
		recordArray,
		func(k *lossymap.RecordKey[tag.Key]) uint64 {
			return binary.LittleEndian.Uint64(k.Key.Hash[:]) + uint64(k.Attempt)
		},
		recordCount,
		tag_local.CompareValuesForEviction,
		16,
		64,
		"benchmark",
		lossymap.WithSameKeyReplacer(tag_local.ReplaceExistingValue),
	)
	now := time.Now()
	return tag_local.NewStore(tagsMap, clock.SystemClock, func() time.Time { return now.Add(-time.Hour) }, func() time.Time { return now.Add(-time.Hour) }, time.Minute)
}

func newBenchmarkTags(b *testing.B, timestamp time.Time) []benchmarkTag {
	_, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(b, err)
	tags := make([]benchmarkTag, 0, benchmarkTagsCount)
	for i := range benchmarkTagsCount {
		key := tag.Key{
			SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
			Hash:               sha256.Sum256(binary.LittleEndian.AppendUint64(nil, uint64(i))),
		}
		value := tag.Value{
			Reference: object.MustNewSHA256V1LocalReference("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", 100, 0, 0, 0),
			Timestamp: timestamp,
		}
		signedValue, err := value.Sign(privateKey, key.Hash)
		require.NoError(b, err)
		tags = append(tags, benchmarkTag{key: key, signedValue: signedValue})
	}
	return tags
}

// BenchmarkStoreUpdateTag measures the cost of UpdateTag() against the
// local tag store, for the cases that occur in practice: writing a
// value that is not stored yet, renewing the lease of a stored value,
// and writing a value that loses against the stored one.
func BenchmarkStoreUpdateTag(b *testing.B) {
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Now()
	for _, backend := range []struct {
		name          string
		onBlockDevice bool
	}{
		{"InMemory", false},
		{"OnBlockDevice", true},
	} {
		b.Run(backend.name, func(b *testing.B) {
			b.Run("Insert", func(b *testing.B) {
				tags := newBenchmarkTags(b, now.Add(-time.Hour))
				lease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; {
					b.StopTimer()
					store := newBenchmarkStore(b, backend.onBlockDevice)
					b.StartTimer()
					for j := 0; j < benchmarkTagsCount && i < b.N; j, i = j+1, i+1 {
						t := &tags[j]
						if _, _, err := store.UpdateTag(ctx, namespace, t.key, t.signedValue, lease); err != nil {
							b.Fatal(err)
						}
					}
				}
			})

			b.Run("Renew", func(b *testing.B) {
				store := newBenchmarkStore(b, backend.onBlockDevice)
				tags := newBenchmarkTags(b, now.Add(-time.Hour))
				leaseTime := now.Add(-time.Minute)
				for i := range tags {
					t := &tags[i]
					require.NoError(b, updateTagError(store.UpdateTag(ctx, namespace, t.key, t.signedValue, object_flatbacked.NewLeaseFromTime(leaseTime))))
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					t := &tags[i%benchmarkTagsCount]
					lease := object_flatbacked.NewLeaseFromTime(leaseTime.Add(time.Duration(i/benchmarkTagsCount+1) * time.Microsecond))
					if _, _, err := store.UpdateTag(ctx, namespace, t.key, t.signedValue, lease); err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("Kept", func(b *testing.B) {
				store := newBenchmarkStore(b, backend.onBlockDevice)
				newerTags := newBenchmarkTags(b, now.Add(-time.Hour))
				lease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))
				for i := range newerTags {
					t := &newerTags[i]
					require.NoError(b, updateTagError(store.UpdateTag(ctx, namespace, t.key, t.signedValue, lease)))
				}
				// Values with an older timestamp for the same
				// keys, signed by the same key.
				olderTags := make([]benchmarkTag, 0, len(newerTags))
				for _, t := range newerTags {
					t.signedValue.Value.Timestamp = now.Add(-2 * time.Hour)
					olderTags = append(olderTags, t)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					t := &olderTags[i%benchmarkTagsCount]
					if _, _, err := store.UpdateTag(ctx, namespace, t.key, t.signedValue, lease); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
