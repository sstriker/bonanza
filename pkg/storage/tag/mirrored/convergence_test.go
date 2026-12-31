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
		tag_local.CompareValuesWithLease,
		4,
		4,
		"test",
	)
	getWatermark := func() time.Time { return watermark }
	return tag_local.NewStore(tagsMap, clock.SystemClock, getWatermark, getWatermark)
}

func TestClaimConvergence(t *testing.T) {
	// Replicas may receive claims in different orders, and one of
	// them may hold a claim whose lease is no longer valid. After
	// the tag is resolved once and the lease of the claim that is
	// returned is renewed, both replicas must hold the same claim.
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Now()
	watermark := now.Add(-time.Hour)
	liveLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))
	expiredLease := object_flatbacked.NewLeaseFromTime(now.Add(-2 * time.Hour))

	_, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
		Hash:               sha256.Sum256([]byte("key")),
	}
	sign := func(reference string, timestamp time.Time) tag.SignedValue {
		signedValue, err := (&tag.Value{
			Reference: object.MustNewSHA256V1LocalReference(reference, 100, 0, 0, 0),
			Timestamp: timestamp,
			KeepFirst: true,
		}).Sign(privateKey, key.Hash)
		require.NoError(t, err)
		return signedValue
	}
	first := sign("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", now.Add(-3*time.Hour))
	second := sign("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", now.Add(-2*time.Hour))

	// resolveAndRenew resolves the tag through the mirrored
	// resolver, and writes the resulting claim back with fresh
	// leases if it is not complete, as the lease renewing resolver
	// does when the objects of the claim are present.
	resolveAndRenew := func(t *testing.T, replicaA, replicaB tag.Store[object.Namespace, object_flatbacked.Lease]) {
		resolver := tag_mirrored.NewResolver[object.Namespace](replicaA, replicaB)
		updater := tag_mirrored.NewUpdater[object.Namespace](replicaA, replicaB)
		signedValue, complete, err := resolver.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		if !complete {
			kept, err := updater.UpdateTag(ctx, namespace, key, signedValue, object_mirrored.Lease[object_flatbacked.Lease, object_flatbacked.Lease]{
				LeaseA: liveLease,
				LeaseB: liveLease,
			})
			require.NoError(t, err)
			require.True(t, kept.Equal(signedValue))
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
			_, err := replicaA.UpdateTag(ctx, namespace, key, signedValue, liveLease)
			require.NoError(t, err)
		}
		for _, signedValue := range []tag.SignedValue{first, second} {
			_, err := replicaB.UpdateTag(ctx, namespace, key, signedValue, liveLease)
			require.NoError(t, err)
		}
		requireConverged(t, replicaA, replicaB, first)
	})

	t.Run("DifferentClaims", func(t *testing.T) {
		// Each replica missed the claim that the other one
		// received. The mirrored updater answers with the claim
		// that both would keep, and resolving the tag repairs
		// the replica that holds the other one.
		replicaA := newConvergenceTestStore(watermark)
		replicaB := newConvergenceTestStore(watermark)
		_, err := replicaA.UpdateTag(ctx, namespace, key, first, liveLease)
		require.NoError(t, err)
		_, err = replicaB.UpdateTag(ctx, namespace, key, second, liveLease)
		require.NoError(t, err)
		resolveAndRenew(t, replicaA, replicaB)
		requireConverged(t, replicaA, replicaB, first)
	})

	t.Run("OneReplicaExpired", func(t *testing.T) {
		// Replica A holds the first claim with a lease that
		// has expired. Renewing it on both replicas makes it
		// replace the second claim, as it was signed first.
		replicaA := newConvergenceTestStore(watermark)
		replicaB := newConvergenceTestStore(watermark)
		_, err := replicaA.UpdateTag(ctx, namespace, key, first, expiredLease)
		require.NoError(t, err)
		_, err = replicaB.UpdateTag(ctx, namespace, key, second, liveLease)
		require.NoError(t, err)
		resolveAndRenew(t, replicaA, replicaB)
		requireConverged(t, replicaA, replicaB, first)
	})

	t.Run("SameTimestamp", func(t *testing.T) {
		// Each replica holds another claim that was signed at
		// the same time. Both replicas keep the one with the
		// lowest reference once they receive it.
		lower := sign("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", now.Add(-time.Hour))
		higher := sign("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", now.Add(-time.Hour))
		for _, claims := range [][2]tag.SignedValue{{lower, higher}, {higher, lower}} {
			replicaA := newConvergenceTestStore(watermark)
			replicaB := newConvergenceTestStore(watermark)
			_, err := replicaA.UpdateTag(ctx, namespace, key, claims[0], liveLease)
			require.NoError(t, err)
			_, err = replicaB.UpdateTag(ctx, namespace, key, claims[1], liveLease)
			require.NoError(t, err)
			resolveAndRenew(t, replicaA, replicaB)
			requireConverged(t, replicaA, replicaB, lower)
		}
	})

	t.Run("OnlyInOneReplica", func(t *testing.T) {
		replicaA := newConvergenceTestStore(watermark)
		replicaB := newConvergenceTestStore(watermark)
		_, err := replicaB.UpdateTag(ctx, namespace, key, second, liveLease)
		require.NoError(t, err)
		resolveAndRenew(t, replicaA, replicaB)
		requireConverged(t, replicaA, replicaB, second)
	})
}
