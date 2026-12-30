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
	"github.com/stretchr/testify/require"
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
		func(k *tag.Key) uint64 { return uint64(k.Hash[0]) },
		16,
		tag_local.CompareValuesWithLease,
		4,
		4,
		"test",
	)
	var leaseCutoffs object.LeaseCutoffs
	store := tag_local.NewStore(tagsMap, clock.SystemClock, func() object.LeaseCutoffs { return leaseCutoffs })

	ctx := context.Background()
	var namespace object.Namespace
	key := tag.Key{Hash: [...]byte{1, 31: 0}}
	signedValue := tag.SignedValue{
		Value: tag.Value{Timestamp: time.Unix(1000, 0)},
	}

	futureLease := object_flatbacked.NewLeaseFromTime(time.Now().Add(time.Hour))
	require.NoError(t, store.UpdateTag(ctx, namespace, key, signedValue, futureLease))

	// With a watermark well in the past, the tag is complete.
	leaseCutoffs = leaseCutoffs.RaiseTo(time.Now().Add(-time.Hour))
	_, complete, renewalDue, err := store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.True(t, complete)
	require.False(t, renewalDue)

	// Once the watermark is raised to the current time, the tag
	// must no longer be complete, even though the lease that was
	// provided lies in the future.
	leaseCutoffs = leaseCutoffs.RaiseTo(time.Now().Add(time.Second))
	_, complete, renewalDue, err = store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.False(t, complete)
	require.False(t, renewalDue)
}

func TestStoreLeaseRenewal(t *testing.T) {
	// Renewing the lease of a tag stores the same signed value with
	// a newer lease. That must replace the existing record, even
	// though the timestamp of the value is unchanged. Otherwise the
	// tag remains incomplete, and every subsequent resolution renews
	// its lease again.
	tagsMap := lossymap.NewHashMap(
		tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(16),
		func(k *tag.Key) uint64 { return uint64(k.Hash[0]) },
		16,
		tag_local.CompareValuesWithLease,
		4,
		4,
		"test",
	)
	now := time.Now()
	leaseCutoffs := object.LeaseCutoffs{}.RaiseTo(now.Add(-time.Hour))
	store := tag_local.NewStore(tagsMap, clock.SystemClock, func() object.LeaseCutoffs { return leaseCutoffs })
	oldLease := object_flatbacked.NewLeaseFromTime(now.Add(-90 * time.Minute))
	newLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))

	ctx := context.Background()
	var namespace object.Namespace
	key := tag.Key{Hash: [...]byte{1, 31: 0}}
	signedValue := tag.SignedValue{
		Value: tag.Value{Timestamp: time.Unix(900, 0)},
	}

	// A lease below the completeness cutoff is incomplete.
	require.NoError(t, store.UpdateTag(ctx, namespace, key, signedValue, oldLease))
	_, complete, renewalDue, err := store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.False(t, complete)
	require.False(t, renewalDue)

	// After renewing the lease, the tag is complete.
	require.NoError(t, store.UpdateTag(ctx, namespace, key, signedValue, newLease))
	_, complete, renewalDue, err = store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.True(t, complete)
	require.False(t, renewalDue)

	// If the lease is valid, but below the completeness cutoff, the
	// tag is incomplete, as its lease may expire while clients are
	// still reading the objects it references.
	leaseCutoffs.Completeness = now
	leaseCutoffs.Renewal = now
	_, complete, renewalDue, err = store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.False(t, complete)
	require.False(t, renewalDue)
	leaseCutoffs = object.LeaseCutoffs{}.RaiseTo(now.Add(-time.Hour))

	// A record with an older lease for the same value must not
	// replace it.
	require.NoError(t, store.UpdateTag(ctx, namespace, key, signedValue, oldLease))
	_, complete, renewalDue, err = store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.True(t, complete)
	require.False(t, renewalDue)

	// If only the renewal cutoff exceeds the lease, the tag remains
	// complete, so that callers don't need to wait for its lease to
	// be renewed.
	leaseCutoffs.Renewal = now
	_, complete, renewalDue, err = store.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.True(t, complete)
	require.True(t, renewalDue)
}

func TestCompareValuesWithLease(t *testing.T) {
	older := tag_local.ValueWithLease{
		SignedValue: tag.SignedValue{Value: tag.Value{Timestamp: time.Unix(1000, 0)}},
		StoredAt:    time.Unix(3000, 0),
	}
	newer := tag_local.ValueWithLease{
		SignedValue: tag.SignedValue{Value: tag.Value{Timestamp: time.Unix(2000, 0)}},
		StoredAt:    time.Unix(500, 0),
	}

	t.Run("Values", func(t *testing.T) {
		// Values that are not claims are ordered by their
		// timestamp. The time at which they were stored is
		// ignored.
		require.Negative(t, tag_local.CompareValuesWithLease(&older, &newer))
		require.Positive(t, tag_local.CompareValuesWithLease(&newer, &older))

		renewed := older
		renewed.Lease = 1
		require.Negative(t, tag_local.CompareValuesWithLease(&older, &renewed))
	})

	t.Run("Claims", func(t *testing.T) {
		// Claims are ordered by the time at which the shard
		// stored them, as their timestamp determines which
		// claim is kept, not how long the record is kept.
		olderClaim, newerClaim := older, newer
		olderClaim.SignedValue.Value.KeepFirst = true
		newerClaim.SignedValue.Value.KeepFirst = true
		require.Positive(t, tag_local.CompareValuesWithLease(&olderClaim, &newerClaim))
		require.Negative(t, tag_local.CompareValuesWithLease(&newerClaim, &olderClaim))
	})
}

func TestStoreUpdateTagRefusesClaims(t *testing.T) {
	tagsMap := lossymap.NewHashMap(
		tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(16),
		func(k *tag.Key) uint64 { return uint64(k.Hash[0]) },
		16,
		tag_local.CompareValuesWithLease,
		4,
		4,
		"test",
	)
	store := tag_local.NewStore(tagsMap, clock.SystemClock, func() object.LeaseCutoffs { return object.LeaseCutoffs{}.RaiseTo(time.Now()) })
	require.Error(t, store.UpdateTag(
		context.Background(),
		object.Namespace{},
		tag.Key{Hash: [...]byte{1, 31: 0}},
		tag.SignedValue{Value: tag.Value{Timestamp: time.Unix(1000, 0), KeepFirst: true}},
		1,
	))
}
