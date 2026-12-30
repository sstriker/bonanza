package local_test

import (
	"testing"
	"time"

	pb "bonanza.build/pkg/proto/storage/object/local"
	"bonanza.build/pkg/storage/object/local"

	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestLeaseTracking(t *testing.T) {
	t0 := time.Unix(1700000000, 0).UTC()

	// One object of 1000 bytes is written every second into a
	// location-blob map of 8 MB, which wraps after 8000 seconds.
	// The timeline is expected to have one entry per bucket of
	// 1/512th of the location-blob map, which is 16 seconds.
	const (
		maximumLocationSpan = 8_000_000
		objectSizeBytes     = 1000
		bucket              = 16 * time.Second
	)

	for _, epochListType := range []struct {
		name         string
		newEpochList func(leaseTracking *local.LeaseTrackingConfiguration) local.EpochList
	}{
		{
			name: "Volatile",
			newEpochList: func(leaseTracking *local.LeaseTrackingConfiguration) local.EpochList {
				return local.NewVolatileEpochList(maximumLocationSpan, random.NewFastSingleThreadedGenerator(), leaseTracking)
			},
		},
		{
			name: "Persistent",
			newEpochList: func(leaseTracking *local.LeaseTrackingConfiguration) local.EpochList {
				return local.NewPersistentEpochList(maximumLocationSpan, random.NewFastSingleThreadedGenerator(), leaseTracking, &pb.PersistentState{})
			},
		},
	} {
		// newEpochList creates an EpochList, and returns a
		// function for writing the object of second i.
		newEpochList := func(t *testing.T) (local.EpochList, func(i int, minimumSafeSince time.Time)) {
			ctrl := gomock.NewController(t)
			now := t0
			clock := NewMockClock(ctrl)
			clock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
			el := epochListType.newEpochList(&local.LeaseTrackingConfiguration{
				Clock:                clock,
				WatermarkLookahead:   time.Minute,
				LeaseRenewalFraction: 0.5,
			})
			return el, func(i int, minimumSafeSince time.Time) {
				now = t0.Add(time.Duration(i) * time.Second)
				require.NoError(t, el.FinalizeWriteUpToLocation(uint64(i*objectSizeBytes), minimumSafeSince))
			}
		}

		t.Run(epochListType.name, func(t *testing.T) {
			t.Run("SteadyState", func(t *testing.T) {
				el, write := newEpochList(t)
				lastWatermark := el.GetLeaseCutoffs().Watermark
				for i := 1; i <= 20000; i++ {
					write(i, time.Time{})
					watermark := el.GetLeaseCutoffs().Watermark
					require.LessOrEqual(t, watermark.Sub(lastWatermark), 2*bucket, "Watermark at step %d", i)
					lastWatermark = watermark

					location := uint64(i * objectSizeBytes)
					if location <= maximumLocationSpan {
						continue
					}
					minimumLocation := location - maximumLocationSpan

					// Objects in the half of the
					// location-blob map that is
					// overwritten last have a valid
					// lease.
					require.False(t, el.GetSafeSince(minimumLocation+maximumLocationSpan/2).Before(watermark), "Lease at step %d", i)

					// The leases of objects that are
					// overwritten within the next
					// 4000 seconds need to be renewed.
					require.InDelta(t, 4000*time.Second, el.GetLeaseCutoffs().Renewal.Sub(watermark), float64(2*bucket), "Lease renewal cutoff at step %d", i)
				}
			})

			t.Run("InvalidateLeases", func(t *testing.T) {
				// Objects written right after leases are
				// invalidated must get a valid lease, even
				// though little data has been written since
				// the last entry of the timeline was added
				// at 10001 seconds.
				el, write := newEpochList(t)
				for i := 1; i <= 10008; i++ {
					write(i, time.Time{})
				}
				el.InvalidateLeases()
				watermark := el.GetLeaseCutoffs().Watermark
				require.Equal(t, t0.Add(10008*time.Second), watermark)
				write(10009, time.Time{})
				require.False(t, el.GetSafeSince(10008*objectSizeBytes).Before(watermark))
			})

			t.Run("MinimumSafeSince", func(t *testing.T) {
				// Similarly, objects that are written
				// must not get a lease that is due for
				// renewal immediately. This can happen if
				// the cluster's watermark is raised by
				// another shard.
				el, write := newEpochList(t)
				for i := 1; i <= 10008; i++ {
					write(i, time.Time{})
				}
				minimumSafeSince := t0.Add(10005 * time.Second)
				write(10009, minimumSafeSince)
				require.False(t, el.GetSafeSince(10008*objectSizeBytes).Before(minimumSafeSince))
			})

			t.Run("DiscardLocation", func(t *testing.T) {
				// Discarding the reference-location map
				// entry of an object should only invalidate
				// the leases of objects in the same bucket
				// or before it.
				el, write := newEpochList(t)
				for i := 1; i <= 10000; i++ {
					write(i, time.Time{})
				}
				safeSince := el.GetSafeSince(5000 * objectSizeBytes)
				el.DiscardLocation(5000 * objectSizeBytes)
				require.True(t, safeSince.Before(el.GetLeaseCutoffs().Watermark))
				require.False(t, el.GetSafeSince(5016*objectSizeBytes).Before(el.GetLeaseCutoffs().Watermark))
			})
		})
	}
}
