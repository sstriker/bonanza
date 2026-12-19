package local_test

import (
	"context"
	"testing"
	"time"

	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	"bonanza.build/pkg/storage/tag"
	tag_local "bonanza.build/pkg/storage/tag/local"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestStoreLeaseClockSkew(t *testing.T) {
	// Leases of tags are computed by the storage shard holding
	// the object the tag references. If that shard's clock is
	// ahead, leases may lie in the future. These must be capped
	// to the current time, as received watermarks are capped in
	// the same way. Otherwise the tag could remain complete after
	// the watermark has been raised to the current time.
	tagsMap := lossymap.NewHashMap(
		tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(16),
		func(k *lossymap.RecordKey[tag.Key]) uint64 { return uint64(k.Key.Hash[0]) + uint64(k.Attempt) },
		16,
		tag_local.CompareValuesForEviction,
		4,
		4,
		"test",
		lossymap.WithSameKeyReplacer(tag_local.ReplaceExistingValue),
	)
	var watermark time.Time
	store := tag_local.NewStore(tagsMap, clock.SystemClock, func() time.Time { return watermark }, func() time.Time { return watermark }, time.Minute)

	ctx := context.Background()
	var namespace object.Namespace
	key := tag.Key{Hash: [...]byte{1, 31: 0}}
	signedValue := tag.SignedValue{
		Value: tag.Value{Timestamp: time.Unix(1000, 0)},
	}

	futureLease := object_flatbacked.NewLeaseFromTime(time.Now().Add(time.Hour))
	require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, signedValue, futureLease)))

	// With a watermark well in the past, the tag is complete.
	watermark = time.Now().Add(-time.Hour)
	_, complete, err := store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.True(t, complete)

	// Once the watermark is raised to the current time, the tag
	// must no longer be complete, even though the lease that was
	// provided lies in the future.
	watermark = time.Now().Add(time.Second)
	_, complete, err = store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.False(t, complete)
}

func TestStoreLeaseRenewal(t *testing.T) {
	// Renewing the lease of a tag stores the same signed value with
	// a newer lease. That must replace the existing record, even
	// though the timestamp of the value is unchanged. Otherwise the
	// tag remains incomplete, and every subsequent resolution renews
	// its lease again.
	tagsMap := lossymap.NewHashMap(
		tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(16),
		func(k *lossymap.RecordKey[tag.Key]) uint64 { return uint64(k.Key.Hash[0]) + uint64(k.Attempt) },
		16,
		tag_local.CompareValuesForEviction,
		4,
		4,
		"test",
		lossymap.WithSameKeyReplacer(tag_local.ReplaceExistingValue),
	)
	now := time.Now()
	cutoff := now.Add(-time.Hour)
	store := tag_local.NewStore(tagsMap, clock.SystemClock, func() time.Time { return cutoff }, func() time.Time { return cutoff }, time.Minute)
	oldLease := object_flatbacked.NewLeaseFromTime(now.Add(-90 * time.Minute))
	newLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))

	ctx := context.Background()
	var namespace object.Namespace
	key := tag.Key{Hash: [...]byte{1, 31: 0}}
	signedValue := tag.SignedValue{
		Value: tag.Value{Timestamp: time.Unix(900, 0)},
	}

	// A lease below the renewal cutoff is incomplete.
	require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, signedValue, oldLease)))
	_, complete, err := store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.False(t, complete)

	// After renewing the lease, the tag is complete.
	require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, signedValue, newLease)))
	_, complete, err = store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.True(t, complete)

	// A record with an older lease for the same value must not
	// replace it.
	require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, signedValue, oldLease)))
	_, complete, err = store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.True(t, complete)
}

func TestStoreFutureTimestamp(t *testing.T) {
	// Tags prefer values with higher timestamps. A value whose
	// timestamp lies far in the future would prevent the tag from
	// being updated until the current time catches up with it.
	// Such values must therefore be rejected.
	tagsMap := lossymap.NewHashMap(
		tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(16),
		func(k *lossymap.RecordKey[tag.Key]) uint64 { return uint64(k.Key.Hash[0]) + uint64(k.Attempt) },
		16,
		tag_local.CompareValuesForEviction,
		4,
		4,
		"test",
		lossymap.WithSameKeyReplacer(tag_local.ReplaceExistingValue),
	)
	now := time.Now()
	cutoff := now.Add(-time.Hour)
	store := tag_local.NewStore(tagsMap, clock.SystemClock, func() time.Time { return cutoff }, func() time.Time { return cutoff }, time.Minute)
	lease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))

	ctx := context.Background()
	var namespace object.Namespace
	key := tag.Key{Hash: [...]byte{1, 31: 0}}

	t.Run("WithinSkew", func(t *testing.T) {
		signedValue := tag.SignedValue{
			Value: tag.Value{Timestamp: now.Add(30 * time.Second)},
		}
		require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, signedValue, lease)))
		storedValue, _, err := store.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		require.True(t, storedValue.Equal(signedValue))
	})

	t.Run("BeyondSkew", func(t *testing.T) {
		signedValue := tag.SignedValue{
			Value: tag.Value{Timestamp: now.Add(time.Hour)},
		}
		testutil.RequirePrefixedStatus(t, status.Error(codes.OutOfRange, "Timestamp or epoch of value lies in the future"), updateTagError(store.UpdateTag(ctx, namespace, key, signedValue, lease)))
		storedValue, _, err := store.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		require.True(t, storedValue.Value.Timestamp.Equal(now.Add(30*time.Second)))
	})

	t.Run("AlreadyStored", func(t *testing.T) {
		// Values that were stored before the check was put in
		// place must still have their leases renewed.
		otherKey := tag.Key{Hash: [...]byte{2, 31: 0}}
		signedValue := tag.SignedValue{
			Value: tag.Value{Timestamp: now.Add(time.Hour)},
		}
		permissiveStore := tag_local.NewStore(tagsMap, clock.SystemClock, func() time.Time { return cutoff }, func() time.Time { return cutoff }, 2*time.Hour)
		require.NoError(t, updateTagError(permissiveStore.UpdateTag(ctx, namespace, otherKey, signedValue, object_flatbacked.NewLeaseFromTime(now.Add(-90*time.Minute)))))

		require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, otherKey, signedValue, lease)))
		_, complete, err := store.ResolveTag(ctx, namespace, otherKey, nil)
		require.NoError(t, err)
		require.True(t, complete)
	})
}

func TestStoreUpdateOutcomes(t *testing.T) {
	tagsMap := lossymap.NewHashMap(
		tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(16),
		func(k *lossymap.RecordKey[tag.Key]) uint64 { return uint64(k.Key.Hash[0]) + uint64(k.Attempt) },
		16,
		tag_local.CompareValuesForEviction,
		4,
		4,
		"test",
		lossymap.WithSameKeyReplacer(tag_local.ReplaceExistingValue),
	)
	now := time.Now()
	cutoff := now.Add(-time.Hour)
	store := tag_local.NewStore(tagsMap, clock.SystemClock, func() time.Time { return cutoff }, func() time.Time { return cutoff }, time.Minute)
	oldLease := object_flatbacked.NewLeaseFromTime(now.Add(-2 * time.Minute))
	newLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))

	ctx := context.Background()
	var namespace object.Namespace
	key := tag.Key{Hash: [...]byte{1, 31: 0}}
	referenceA := object.MustNewSHA256V1LocalReference("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", 100, 0, 0, 0)
	referenceB := object.MustNewSHA256V1LocalReference("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", 100, 0, 0, 0)
	older := tag.SignedValue{Value: tag.Value{Reference: referenceA, Timestamp: time.Unix(1000, 0)}}
	newer := tag.SignedValue{Value: tag.Value{Reference: referenceB, Timestamp: time.Unix(2000, 0)}}

	requireValue := func(t *testing.T, expected tag.SignedValue) {
		actual, _, err := store.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		require.True(t, actual.Equal(expected))
	}

	requireOutcome := func(t *testing.T, outcome string, update func()) {
		before := getUpdatesTotal(t, outcome)
		update()
		require.Equal(t, before+1, getUpdatesTotal(t, outcome))
	}

	t.Run("Inserted", func(t *testing.T) {
		requireOutcome(t, "inserted", func() {
			require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, older, oldLease)))
		})
		requireValue(t, older)
	})

	t.Run("ReplacedNewer", func(t *testing.T) {
		requireOutcome(t, "replaced_newer", func() {
			require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, newer, oldLease)))
		})
		requireValue(t, newer)
	})

	t.Run("KeptOlder", func(t *testing.T) {
		// Newest value wins. An older value with a newer lease
		// must not replace it.
		requireOutcome(t, "kept_different_reference", func() {
			require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, older, newLease)))
		})
		requireValue(t, newer)
	})

	t.Run("KeptSameWithOlderLease", func(t *testing.T) {
		requireOutcome(t, "kept_same_reference", func() {
			require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, newer, oldLease)))
		})
		requireValue(t, newer)
	})

	t.Run("ReturnsKeptValue", func(t *testing.T) {
		// The value that is kept should be returned, together
		// with whether its lease is valid.
		kept, complete, err := store.UpdateTag(ctx, namespace, key, older, newLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(newer))
		require.True(t, complete)

		otherKey := tag.Key{Hash: [...]byte{2, 31: 0}}
		kept, complete, err = store.UpdateTag(ctx, namespace, otherKey, older, 0)
		require.NoError(t, err)
		require.True(t, kept.Equal(older))
		require.False(t, complete)
	})

	t.Run("Renewed", func(t *testing.T) {
		requireOutcome(t, "renewed", func() {
			require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, key, newer, newLease)))
		})
		_, complete, err := store.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		require.True(t, complete)
	})

	t.Run("NotLive", func(t *testing.T) {
		// Values whose lease is valid are preferred over values
		// whose lease is not, regardless of their timestamps, as
		// the objects referenced by the latter may be gone.
		otherKey := tag.Key{Hash: [...]byte{2, 31: 0}}
		notLiveLease := object_flatbacked.NewLeaseFromTime(now.Add(-2 * time.Hour))
		require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, otherKey, newer, notLiveLease)))
		requireOutcome(t, "replaced_not_live_different_reference", func() {
			require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, otherKey, older, oldLease)))
		})
		requireOutcome(t, "kept_different_reference", func() {
			require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, otherKey, newer, notLiveLease)))
		})
		actual, _, err := store.ResolveTag(ctx, namespace, otherKey, nil)
		require.NoError(t, err)
		require.True(t, actual.Equal(older))
	})
}

func getUpdatesTotal(t *testing.T, outcome string) float64 {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, metricFamily := range metricFamilies {
		if metricFamily.GetName() != "bonanza_tag_local_store_updates_total" {
			continue
		}
		for _, metric := range metricFamily.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "outcome" && label.GetValue() == outcome {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func TestStoreEvictionByLease(t *testing.T) {
	// If records of different tags collide, the one having the
	// oldest lease should be displaced. Tags whose value was
	// created long ago, but are still in use, have recent leases.
	// These must not be displaced by tags whose value is newer,
	// but are no longer in use.
	tagsMap := lossymap.NewHashMap(
		tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(1),
		func(k *lossymap.RecordKey[tag.Key]) uint64 { return 0 },
		1,
		tag_local.CompareValuesForEviction,
		1,
		1,
		"test",
		lossymap.WithSameKeyReplacer(tag_local.ReplaceExistingValue),
	)
	now := time.Now()
	store := tag_local.NewStore(tagsMap, clock.SystemClock, func() time.Time { return now.Add(-time.Hour) }, func() time.Time { return now.Add(-time.Hour) }, time.Minute)

	ctx := context.Background()
	var namespace object.Namespace
	keyA := tag.Key{Hash: [...]byte{1, 31: 0}}
	keyB := tag.Key{Hash: [...]byte{2, 31: 0}}
	keyC := tag.Key{Hash: [...]byte{3, 31: 0}}
	oldValue := tag.SignedValue{Value: tag.Value{Timestamp: time.Unix(1000, 0)}}
	newValue := tag.SignedValue{Value: tag.Value{Timestamp: time.Unix(2000, 0)}}

	require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, keyA, oldValue, object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute)))))

	// A tag with a newer value but an older lease is dropped.
	require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, keyB, newValue, object_flatbacked.NewLeaseFromTime(now.Add(-2*time.Minute)))))
	_, _, err := store.ResolveTag(ctx, namespace, keyA, nil)
	require.NoError(t, err)
	_, _, err = store.ResolveTag(ctx, namespace, keyB, nil)
	testutil.RequireEqualStatus(t, status.Error(codes.NotFound, "Record not found"), err)

	// A tag with a newer lease displaces it.
	require.NoError(t, updateTagError(store.UpdateTag(ctx, namespace, keyC, oldValue, object_flatbacked.NewLeaseFromTime(now.Add(-30*time.Second)))))
	_, _, err = store.ResolveTag(ctx, namespace, keyA, nil)
	testutil.RequireEqualStatus(t, status.Error(codes.NotFound, "Record not found"), err)
	_, _, err = store.ResolveTag(ctx, namespace, keyC, nil)
	require.NoError(t, err)
}

// updateTagError discards the value that is returned by
// tag.Updater.UpdateTag(), only returning the error.
func updateTagError(kept tag.SignedValue, complete bool, err error) error {
	return err
}
