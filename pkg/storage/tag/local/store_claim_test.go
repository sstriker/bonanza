package local_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	"bonanza.build/pkg/storage/tag"
	tag_local "bonanza.build/pkg/storage/tag/local"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// steppingClock is a clock that advances by one microsecond every time
// it is read, so that records get distinct ages.
type steppingClock struct {
	clock.Clock
	now time.Time
}

func (c *steppingClock) Now() time.Time {
	c.now = c.now.Add(time.Microsecond)
	return c.now
}

func newClaimTestStore(slots, getAttempts, putAttempts int, now, watermark time.Time) tag.Store[object.Namespace, object_flatbacked.Lease] {
	tagsMap := lossymap.NewHashMap(
		tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(slots),
		func(k *lossymap.RecordKey[tag.Key]) uint64 {
			h := uint64(14695981039346656037)
			for _, c := range k.Key.Hash {
				h = (h ^ uint64(c)) * 1099511628211
			}
			return (h ^ uint64(k.Attempt)) * 1099511628211
		},
		uint64(slots),
		tag_local.CompareValuesWithLease,
		uint8(getAttempts),
		putAttempts,
		"test",
	)
	return tag_local.NewStore(
		tagsMap,
		&steppingClock{now: now},
		func() time.Time { return watermark },
		func() time.Time { return watermark },
	)
}

// newClaim creates a claim. Signatures are not checked by in-memory
// record arrays, so it is left unsigned.
func newClaim(referenceIndex int, timestamp time.Time) tag.SignedValue {
	return tag.SignedValue{
		Value: tag.Value{
			Reference: object.MustNewSHA256V1LocalReference(fmt.Sprintf("%064x", referenceIndex), 100, 0, 0, 0),
			Timestamp: timestamp,
			KeepFirst: true,
		},
	}
}

// getClaimsTotal returns the number of writes of claims to local tag
// stores that had a given outcome.
func getClaimsTotal(t *testing.T, outcome string) float64 {
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == "bonanza_tag_local_store_claims_total" {
			for _, metric := range family.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "outcome" && label.GetValue() == outcome {
						return metric.GetCounter().GetValue()
					}
				}
			}
		}
	}
	return 0
}

func TestStoreClaims(t *testing.T) {
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Unix(10000, 0)
	watermark := now.Add(-time.Hour)
	liveLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))
	expiredLease := object_flatbacked.NewLeaseFromTime(now.Add(-2 * time.Hour))
	key := tag.Key{Hash: [...]byte{1, 31: 0}}
	early := newClaim(1, now.Add(-3*time.Second))
	late := newClaim(2, now.Add(-2*time.Second))
	lateTie := newClaim(3, now.Add(-2*time.Second))

	t.Run("NoRecord", func(t *testing.T) {
		store := newClaimTestStore(16, 4, 4, now, watermark)
		kept, err := store.UpdateTag(ctx, namespace, key, late, liveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(late))
	})

	t.Run("ValueThatIsNotAClaim", func(t *testing.T) {
		// A tag key either holds claims or other values. A
		// claim replaces another value.
		store := newClaimTestStore(16, 4, 4, now, watermark)
		value := tag.SignedValue{Value: tag.Value{Timestamp: now.Add(time.Hour)}}
		kept, err := store.UpdateTag(ctx, namespace, key, value, liveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(value))
		kept, err = store.UpdateTag(ctx, namespace, key, late, liveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(late))
		resolved, _, err := store.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		require.True(t, resolved.Equal(late))
	})

	t.Run("Expired", func(t *testing.T) {
		// A claim whose lease is below the watermark may
		// reference objects that are gone. Any claim replaces
		// it, while a claim whose lease is at the watermark is
		// not replaced by one that was signed later.
		store := newClaimTestStore(16, 4, 4, now, watermark)
		_, err := store.UpdateTag(ctx, namespace, key, early, expiredLease)
		require.NoError(t, err)
		kept, err := store.UpdateTag(ctx, namespace, key, late, liveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(late))

		store = newClaimTestStore(16, 4, 4, now, watermark)
		_, err = store.UpdateTag(ctx, namespace, key, early, object_flatbacked.NewLeaseFromTime(watermark))
		require.NoError(t, err)
		kept, err = store.UpdateTag(ctx, namespace, key, late, liveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(early))

		// A claim whose lease is below the watermark does not
		// replace a live claim, even if it was signed earlier.
		store = newClaimTestStore(16, 4, 4, now, watermark)
		_, err = store.UpdateTag(ctx, namespace, key, late, liveLease)
		require.NoError(t, err)
		kept, err = store.UpdateTag(ctx, namespace, key, early, expiredLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(late))
	})

	t.Run("SignedEarlier", func(t *testing.T) {
		// The claim that was signed first is kept, regardless
		// of the order in which claims arrive.
		store := newClaimTestStore(16, 4, 4, now, watermark)
		_, err := store.UpdateTag(ctx, namespace, key, late, liveLease)
		require.NoError(t, err)
		kept, err := store.UpdateTag(ctx, namespace, key, early, liveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(early))
		kept, err = store.UpdateTag(ctx, namespace, key, late, liveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(early))
	})

	t.Run("Renewal", func(t *testing.T) {
		// The same claim with a later lease is stored, so that
		// renewing it makes the tag complete.
		store := newClaimTestStore(16, 4, 4, now, now.Add(-30*time.Second))
		_, err := store.UpdateTag(ctx, namespace, key, early, liveLease)
		require.NoError(t, err)
		_, complete, err := store.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		require.False(t, complete)

		renewedLease := object_flatbacked.NewLeaseFromTime(now)
		kept, err := store.UpdateTag(ctx, namespace, key, early, renewedLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(early))
		_, complete, err = store.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		require.True(t, complete)

		// An older lease does not undo the renewal.
		_, err = store.UpdateTag(ctx, namespace, key, early, liveLease)
		require.NoError(t, err)
		_, complete, err = store.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		require.True(t, complete)
	})

	t.Run("RenewedExpired", func(t *testing.T) {
		// Renewing the lease of the stored claim after it
		// expired is a renewal, as opposed to the claim being
		// replaced as having expired.
		store := newClaimTestStore(16, 4, 4, now, watermark)
		_, err := store.UpdateTag(ctx, namespace, key, early, expiredLease)
		require.NoError(t, err)

		renewedBefore := getClaimsTotal(t, "renewed")
		replacedExpiredBefore := getClaimsTotal(t, "replaced_expired")
		kept, err := store.UpdateTag(ctx, namespace, key, early, liveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(early))
		require.Equal(t, renewedBefore+1, getClaimsTotal(t, "renewed"))
		require.Equal(t, replacedExpiredBefore, getClaimsTotal(t, "replaced_expired"))
		_, complete, err := store.ResolveTag(ctx, namespace, key, nil)
		require.NoError(t, err)
		require.True(t, complete)
	})

	t.Run("SameTimestamp", func(t *testing.T) {
		// Of claims that were signed at the same time, the one
		// with the lowest reference is kept, regardless of the
		// order in which they arrive.
		for _, order := range [][]tag.SignedValue{{late, lateTie}, {lateTie, late}} {
			store := newClaimTestStore(16, 4, 4, now, watermark)
			for _, claim := range order {
				_, err := store.UpdateTag(ctx, namespace, key, claim, liveLease)
				require.NoError(t, err)
			}
			kept, _, err := store.ResolveTag(ctx, namespace, key, nil)
			require.NoError(t, err)
			require.True(t, kept.Equal(late))
		}
	})

	t.Run("OrderIndependence", func(t *testing.T) {
		// Every order of three live claims ends with the claim
		// that was signed first, also if claims are written
		// more than once.
		claims := []tag.SignedValue{late, early, lateTie}
		for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}, {2, 1, 0, 2, 1}} {
			store := newClaimTestStore(16, 4, 4, now, watermark)
			for _, i := range order {
				_, err := store.UpdateTag(ctx, namespace, key, claims[i], liveLease)
				require.NoError(t, err)
			}
			kept, _, err := store.ResolveTag(ctx, namespace, key, nil)
			require.NoError(t, err)
			require.True(t, kept.Equal(early), "Order %v", order)
		}
	})
}

func TestStoreClaimsLossyMap(t *testing.T) {
	// Write claims for many keys into a map that is too small to
	// hold all of them, so that records displace each other. Every
	// read must return the claim that the last write of the key
	// reported as kept, nothing, or a claim whose lease is below
	// the watermark that was left behind when it was replaced. In
	// particular, a live claim that was replaced may not reappear.
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Unix(10000, 0)
	watermark := now.Add(-time.Hour)
	expiredLease := object_flatbacked.NewLeaseFromTime(now.Add(-2 * time.Hour))
	liveLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))
	getKey := func(k int) tag.Key {
		return tag.Key{Hash: [32]byte{byte(k), byte(k >> 8)}}
	}

	for _, putAttempts := range []int{64, 20} {
		r := rand.New(rand.NewPCG(1, uint64(putAttempts)))
		store := newClaimTestStore(1009, 16, putAttempts, now, watermark)
		const keysCount = 3000
		decided := make([]*tag.SignedValue, keysCount)
		for i := range 100000 {
			k := r.IntN(keysCount)
			claim := newClaim(i, now.Add(time.Duration(r.IntN(1000))*time.Millisecond))
			lease := liveLease
			switch p := r.IntN(100); {
			case p < 20 && decided[k] != nil:
				// Renewal of the claim that is kept.
				claim = *decided[k]
				lease = object_flatbacked.NewLeaseFromTime(now.Add(time.Duration(i) * time.Microsecond))
			case p < 25:
				lease = expiredLease
			}
			kept, err := store.UpdateTag(ctx, namespace, getKey(k), claim, lease)
			require.NoError(t, err)
			decided[k] = &kept

			if i%97 == 0 {
				for k, expected := range decided {
					if expected == nil {
						continue
					}
					got, complete, err := store.ResolveTag(ctx, namespace, getKey(k), nil)
					if status.Code(err) == codes.NotFound {
						continue
					}
					require.NoError(t, err)
					require.True(t, got.Equal(*expected) || !complete, "Key %d returned a live claim that was replaced", k)
				}
			}
		}
	}
}
