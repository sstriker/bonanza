package mirrored_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"testing"
	"time"

	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	object_mirrored "bonanza.build/pkg/storage/object/mirrored"
	"bonanza.build/pkg/storage/tag"
	tag_local "bonanza.build/pkg/storage/tag/local"
	tag_mirrored "bonanza.build/pkg/storage/tag/mirrored"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/stretchr/testify/require"
)

func newConvergenceTestStore(watermark time.Time) tag.Store[object.Namespace, object_flatbacked.Lease] {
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
	getWatermark := func() time.Time { return watermark }
	return tag_local.NewStore(tagsMap, clock.SystemClock, getWatermark, getWatermark, time.Minute)
}

func TestConvergence(t *testing.T) {
	// Replicas may receive values in different orders, and one of
	// them may hold a value whose lease is no longer valid. After
	// the tag is resolved once and its lease is renewed, both
	// replicas must hold the same value.
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Now()
	watermark := now.Add(-time.Hour)
	liveLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))
	notLiveLease := object_flatbacked.NewLeaseFromTime(now.Add(-2 * time.Hour))

	_, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
		Hash:               sha256.Sum256([]byte("key")),
	}
	zero := time.Unix(0, 0)
	sign := func(reference string, timestamp time.Time) tag.SignedValue {
		signedValue, err := (&tag.Value{
			Reference: object.MustNewSHA256V1LocalReference(reference, 100, 0, 0, 0),
			Timestamp: timestamp,
			Epoch:     &zero,
		}).Sign(privateKey, key.Hash)
		require.NoError(t, err)
		return signedValue
	}
	first := sign("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", now.Add(-3*time.Hour))
	second := sign("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", now.Add(-2*time.Hour))

	// resolveAndRenew resolves the tag through the mirrored
	// resolver, and writes the resulting value back with fresh
	// leases if it is not complete, as the lease renewing resolver
	// does.
	resolveAndRenew := func(t *testing.T, replicaA, replicaB tag.Store[object.Namespace, object_flatbacked.Lease]) {
		resolver := tag_mirrored.NewResolver[object.Namespace](replicaA, replicaB)
		updater := tag_mirrored.NewUpdater[object.Namespace](replicaA, replicaB)
		signedValue, complete, err := resolver.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		if !complete {
			_, _, err := updater.UpdateTag(ctx, namespace, key, signedValue, object_mirrored.Lease[object_flatbacked.Lease, object_flatbacked.Lease]{
				LeaseA: liveLease,
				LeaseB: liveLease,
			})
			require.NoError(t, err)
		}
	}
	requireConverged := func(t *testing.T, replicaA, replicaB tag.Store[object.Namespace, object_flatbacked.Lease], expected tag.SignedValue) {
		for _, replica := range []tag.Store[object.Namespace, object_flatbacked.Lease]{replicaA, replicaB} {
			signedValue, complete, err := replica.ResolveTag(ctx, namespace, key, nil)
			require.NoError(t, err)
			require.True(t, signedValue.Equal(expected))
			require.True(t, complete)
		}
	}

	t.Run("OppositeOrders", func(t *testing.T) {
		replicaA := newConvergenceTestStore(watermark)
		replicaB := newConvergenceTestStore(watermark)
		for _, signedValue := range []tag.SignedValue{second, first} {
			_, _, err := replicaA.UpdateTag(ctx, namespace, key, signedValue, liveLease)
			require.NoError(t, err)
		}
		for _, signedValue := range []tag.SignedValue{first, second} {
			_, _, err := replicaB.UpdateTag(ctx, namespace, key, signedValue, liveLease)
			require.NoError(t, err)
		}
		resolveAndRenew(t, replicaA, replicaB)
		requireConverged(t, replicaA, replicaB, first)
	})

	t.Run("OneReplicaNotLive", func(t *testing.T) {
		// Replica A only holds the first value, but its lease
		// has expired. Replica B holds the second value, whose
		// lease is valid. As the objects of the first value can
		// no longer be assumed to be present, the second value
		// must win on both replicas.
		replicaA := newConvergenceTestStore(watermark)
		replicaB := newConvergenceTestStore(watermark)
		_, _, err := replicaA.UpdateTag(ctx, namespace, key, first, notLiveLease)
		require.NoError(t, err)
		_, _, err = replicaB.UpdateTag(ctx, namespace, key, second, liveLease)
		require.NoError(t, err)
		resolveAndRenew(t, replicaA, replicaB)
		requireConverged(t, replicaA, replicaB, second)
	})

	t.Run("OnlyInOneReplica", func(t *testing.T) {
		replicaA := newConvergenceTestStore(watermark)
		replicaB := newConvergenceTestStore(watermark)
		_, _, err := replicaB.UpdateTag(ctx, namespace, key, second, liveLease)
		require.NoError(t, err)
		resolveAndRenew(t, replicaA, replicaB)
		requireConverged(t, replicaA, replicaB, second)
	})
}
