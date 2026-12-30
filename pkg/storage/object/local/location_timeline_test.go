package local

import (
	"testing"
	"time"

	pb "bonanza.build/pkg/proto/storage/object/local"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestLocationTimeline(t *testing.T) {
	t0 := time.Unix(1700000000, 0).UTC()

	t.Run("SafeSinceAndWatermark", func(t *testing.T) {
		// Use buckets of 100 bytes.
		lt := newLocationTimelineFromPersistentState(nil, nil, 0, 100*locationTimelineBuckets)
		lt.record(0, t0, time.Time{})
		lt.record(100, t0.Add(10*time.Second), time.Time{})
		lt.record(200, t0.Add(20*time.Second), time.Time{})

		// Entries that are too close to each other in time or
		// location, or don't increase the location are ignored.
		lt.record(300, t0.Add(20*time.Second+time.Millisecond), time.Time{})
		lt.record(150, t0.Add(30*time.Second), time.Time{})
		lt.record(250, t0.Add(30*time.Second), time.Time{})

		require.Equal(t, t0, lt.getSafeSince(0))
		require.Equal(t, t0, lt.getSafeSince(99))
		require.Equal(t, t0.Add(10*time.Second), lt.getSafeSince(100))
		require.Equal(t, t0.Add(20*time.Second), lt.getSafeSince(1000))

		// Once data before location 50 is gone, objects stored
		// at locations 0 to 99 may no longer be present.
		require.Equal(t, t0.Add(10*time.Second), lt.getWatermark(50, t0.Add(40*time.Second)))
		require.True(t, lt.getSafeSince(99).Before(lt.getWatermark(50, t0.Add(40*time.Second))))
		require.False(t, lt.getSafeSince(100).Before(lt.getWatermark(50, t0.Add(40*time.Second))))

		// If all data is about to be overwritten, the watermark
		// is the current time.
		require.Equal(t, t0.Add(40*time.Second), lt.getWatermark(201, t0.Add(40*time.Second)))

		// The watermark never decreases.
		require.Equal(t, t0.Add(40*time.Second), lt.getWatermark(0, t0.Add(50*time.Second)))
	})

	t.Run("DiscardLocation", func(t *testing.T) {
		var lt locationTimeline
		lt.record(0, t0, time.Time{})
		lt.record(100, t0.Add(10*time.Second), time.Time{})
		lt.record(200, t0.Add(20*time.Second), time.Time{})

		// Discarding the reference-location map entry of an
		// object stored at location 150 invalidates the leases
		// of all objects stored before location 200.
		lt.discardLocation(150)
		watermark := lt.getWatermark(0, t0.Add(30*time.Second))
		require.True(t, lt.getSafeSince(150).Before(watermark))
		require.True(t, lt.getSafeSince(199).Before(watermark))
		require.False(t, lt.getSafeSince(200).Before(watermark))
	})

	t.Run("DiscardLocationAfterThinning", func(t *testing.T) {
		// Fill up the timeline using entries that are spaced
		// equally, except that one is followed more closely by
		// the next. That entry is the first one to be removed.
		lt := locationTimeline{bucketSizeBytes: 1}
		const removedEntry = 100
		for i := 0; i < locationTimelineMaximumEntries; i++ {
			location := uint64(i * 1000)
			if i == removedEntry+1 {
				location -= 500
			}
			lt.record(location, t0.Add(time.Duration(i)*time.Second), time.Time{})
		}
		location := uint64(removedEntry * 1000)
		safeSince := lt.getSafeSince(location)
		require.Equal(t, t0.Add(removedEntry*time.Second), safeSince)
		now := t0.Add(locationTimelineMaximumEntries * time.Second)
		lt.record(locationTimelineMaximumEntries*1000, now, time.Time{})
		require.True(t, lt.getSafeSince(location).Before(safeSince))

		// Discarding the object should invalidate the lease that
		// was handed out before the entry was removed.
		lt.discardLocation(location)
		watermark := lt.getWatermark(0, now)
		require.True(t, safeSince.Before(watermark))
		require.False(t, lt.getSafeSince(location+1000).Before(watermark))
	})

	t.Run("Statistics", func(t *testing.T) {
		// Data that was written before the timeline started has
		// no lease, meaning it is below any cutoff.
		var lt locationTimeline
		lt.record(100, t0.Add(10*time.Second), time.Time{})
		lt.record(150, t0.Add(20*time.Second), time.Time{})
		require.Equal(t, uint64(100), lt.getBytesBelow(t0, 0, 400))
		require.Equal(t, uint64(100), lt.getBytesBelow(t0.Add(10*time.Second), 0, 400))
		require.Equal(t, uint64(150), lt.getBytesBelow(t0.Add(11*time.Second), 0, 400))
		require.Equal(t, uint64(400), lt.getBytesBelow(t0.Add(21*time.Second), 0, 400))

		// Data that has been overwritten is not considered.
		require.Equal(t, uint64(30), lt.getBytesBelow(t0.Add(11*time.Second), 120, 400))
		require.Equal(t, uint64(0), lt.getBytesBelow(t0.Add(11*time.Second), 160, 400))

		// The largest bucket may be the one that is currently
		// being written, or the one preceding the timeline.
		require.Equal(t, uint64(250), lt.getLargestBucketBytes(0, 400))
		require.Equal(t, uint64(100), lt.getLargestBucketBytes(0, 180))
		require.Equal(t, uint64(50), lt.getLargestBucketBytes(80, 180))
	})

	t.Run("ThinningPreservesValidity", func(t *testing.T) {
		// Reload a timeline that has an entry for every second,
		// as written by older versions, and hand out leases
		// while writing one object of 1000 bytes per second.
		// Leases of objects that are overwritten must always be
		// lower than the watermark, even if entries of the
		// timeline are removed in the meantime. Leases of
		// objects that are still present may only decrease, and
		// only those of reloaded objects, as their entries are
		// the most closely spaced. Objects that have not been
		// overwritten may not expire.
		const maximumLocationSpan = 8_000_000
		var entries []*pb.LocationTimelineEntry
		for i := 0; i < locationTimelineMaximumEntries; i++ {
			entries = append(entries, pb.LocationTimelineEntry_builder{
				Location: uint64(i * 1000),
				Time:     timestamppb.New(t0.Add(time.Duration(i) * time.Second)),
			}.Build())
		}
		lt := newLocationTimelineFromPersistentState(entries, timestamppb.New(t0), locationTimelineMaximumEntries*1000, maximumLocationSpan)
		type issuedLease struct {
			location  uint64
			safeSince time.Time
			reloaded  bool
		}
		var leases []issuedLease
		for i := 0; i < locationTimelineMaximumEntries; i++ {
			lease := issuedLease{
				location:  uint64(i*1000 + 999),
				safeSince: t0.Add(time.Duration(i) * time.Second),
				reloaded:  true,
			}
			require.Equal(t, lease.safeSince, lt.getSafeSince(lease.location))
			leases = append(leases, lease)
		}

		var lastWatermark time.Time
		for i := locationTimelineMaximumEntries; i < 20000; i++ {
			location := uint64(i * 1000)
			now := t0.Add(time.Duration(i) * time.Second)
			lt.record(location, now, time.Time{})
			leases = append(leases, issuedLease{
				location:  location,
				safeSince: lt.getSafeSince(location),
			})
			require.LessOrEqual(t, len(lt.entries), locationTimelineMaximumEntries)

			var minimumLocation uint64
			if maximumLocation := location + 1000; maximumLocation > maximumLocationSpan {
				minimumLocation = maximumLocation - maximumLocationSpan
			}
			lt.prune(minimumLocation)
			watermark := lt.getWatermark(minimumLocation, now)
			require.False(t, watermark.Before(lastWatermark))
			if minimumLocation == 0 {
				require.Equal(t, t0, watermark)
			}
			lastWatermark = watermark
			if i%64 == 0 {
				for _, lease := range leases {
					if lease.location < minimumLocation {
						require.True(t, lease.safeSince.Before(watermark))
					} else if lease.reloaded {
						require.False(t, lt.getSafeSince(lease.location).After(lease.safeSince))
					} else {
						require.Equal(t, lease.safeSince, lt.getSafeSince(lease.location))
					}
				}
				for len(leases) > 0 && leases[0].location < minimumLocation {
					leases = leases[1:]
				}
			}

			// Once the reloaded entries have been
			// overwritten, there is one entry per bucket.
			if minimumLocation > locationTimelineMaximumEntries*1000 {
				require.LessOrEqual(t, len(lt.entries), maximumLocationSpan/(maximumLocationSpan/locationTimelineBuckets)+2)
			}
		}
	})

	t.Run("PersistentState", func(t *testing.T) {
		var lt locationTimeline
		lt.record(0, t0, time.Time{})
		lt.record(100, t0.Add(10*time.Second), time.Time{})
		lt.record(200, t0.Add(20*time.Second), time.Time{})
		lt.raiseFloor(t0.Add(5 * time.Second))

		// Entries that refer to data that has not been
		// synchronized are not persisted.
		entries, watermark := lt.getPersistentState(150)
		require.Equal(t, []*pb.LocationTimelineEntry{
			pb.LocationTimelineEntry_builder{Location: 0, Time: timestamppb.New(t0)}.Build(),
			pb.LocationTimelineEntry_builder{Location: 100, Time: timestamppb.New(t0.Add(10 * time.Second))}.Build(),
		}, entries)
		require.Equal(t, timestamppb.New(t0.Add(5*time.Second)), watermark)

		reloaded := newLocationTimelineFromPersistentState(entries, watermark, 150, 10000)
		require.Equal(t, t0.Add(10*time.Second), reloaded.getSafeSince(120))
		require.Equal(t, t0.Add(5*time.Second), reloaded.getWatermark(0, t0.Add(30*time.Second)))
	})

	t.Run("ReloadFromPreviousVersion", func(t *testing.T) {
		// Previous versions added an entry for every second in
		// which data was written. Reload a full timeline as
		// written by them, covering a location-blob map that
		// has wrapped and holds 1024 seconds of writing at
		// 8000 bytes per second, i.e. two seconds per bucket.
		const (
			rate                = 8000
			maximumLocationSpan = locationTimelineMaximumEntries * rate
			bucket              = maximumLocationSpan / locationTimelineBuckets
			base                = 3 * maximumLocationSpan
		)
		var entries []*pb.LocationTimelineEntry
		for i := 0; i < locationTimelineMaximumEntries; i++ {
			entries = append(entries, pb.LocationTimelineEntry_builder{
				Location: base + uint64(i*rate),
				Time:     timestamppb.New(t0.Add(time.Duration(i) * time.Second)),
			}.Build())
		}
		persistedWatermark := t0.Add(122 * time.Second)
		testClock := &fixedClock{now: t0.Add(1084 * time.Second)}
		minimumLocation, maximumLocation := uint64(base), uint64(base+maximumLocationSpan)
		lt := newLeaseTracker(
			&LeaseTrackingConfiguration{
				Clock:                testClock,
				WatermarkLookahead:   time.Minute,
				LeaseRenewalFraction: 0.5,
			},
			pb.LeaseTrackingState_builder{
				LocationTimeline: entries,
				Watermark:        timestamppb.New(persistedWatermark),
				Incarnation:      []byte("incarnation"),
			}.Build(),
			maximumLocation,
			maximumLocationSpan,
		)
		lt.update(minimumLocation, maximumLocation)

		// All entries are retained, meaning that the leases of
		// all objects and the watermark are unchanged.
		require.Len(t, lt.locationTimeline.entries, locationTimelineMaximumEntries)
		for i := 0; i < locationTimelineMaximumEntries; i++ {
			require.Equal(t, t0.Add(time.Duration(i)*time.Second), lt.getSafeSince(base+uint64(i*rate)))
			require.Equal(t, t0.Add(time.Duration(i)*time.Second), lt.getSafeSince(base+uint64(i*rate+rate-1)))
		}
		require.Equal(t, persistedWatermark, lt.getLeaseCutoffs().Watermark)
		require.Equal(t, t0.Add(514*time.Second), lt.getLeaseCutoffs().Renewal)
		incarnation, _ := lt.getIncarnation()
		require.Equal(t, []byte("incarnation"), incarnation)

		// Continue writing at the same rate until the reloaded
		// data has been overwritten twice. The timeline may not
		// exceed the maximum number of entries. Entries that are
		// added are a bucket apart, and objects in the half of
		// the location-blob map that is overwritten last keep a
		// valid lease. Leases of reloaded objects may only
		// decrease.
		lastWatermark := lt.getLeaseCutoffs().Watermark
		for s := 1; s <= 2*locationTimelineMaximumEntries; s++ {
			testClock.now = t0.Add(time.Duration(1084+s) * time.Second)
			lt.record(maximumLocation, time.Time{})
			maximumLocation += rate
			minimumLocation = maximumLocation - maximumLocationSpan
			lt.update(minimumLocation, maximumLocation)

			entries := lt.locationTimeline.entries
			require.LessOrEqual(t, len(entries), locationTimelineMaximumEntries)
			if last := entries[len(entries)-1]; last.location > base+maximumLocationSpan {
				require.GreaterOrEqual(t, last.location-entries[len(entries)-2].location, uint64(bucket))
			}
			watermark := lt.getLeaseCutoffs().Watermark
			require.False(t, watermark.Before(lastWatermark))
			lastWatermark = watermark
			require.False(t, lt.getSafeSince(minimumLocation+maximumLocationSpan/2).Before(watermark), "Lease at step %d", s)
			for i := 0; i < locationTimelineMaximumEntries; i++ {
				if location := base + uint64(i*rate); location >= minimumLocation {
					require.False(t, lt.getSafeSince(location).After(t0.Add(time.Duration(i)*time.Second)))
				}
			}
		}

		// Once the reloaded data has been overwritten, there is
		// one entry per bucket.
		require.LessOrEqual(t, len(lt.locationTimeline.entries), locationTimelineBuckets+2)

		// The persisted timeline is strictly increasing in both
		// location and time. Previous versions therefore reload
		// all of its entries.
		state := lt.getPersistentState(maximumLocation, true)
		require.Len(t, state.GetLocationTimeline(), len(lt.locationTimeline.entries))
		for i, entry := range state.GetLocationTimeline()[1:] {
			previous := state.GetLocationTimeline()[i]
			require.Greater(t, entry.GetLocation(), previous.GetLocation())
			require.True(t, entry.GetTime().AsTime().After(previous.GetTime().AsTime()))
		}
		require.Equal(t, timestamppb.New(lastWatermark), state.GetWatermark())
	})
}

// fixedClock is a clock that returns a time that is set by the test.
type fixedClock struct {
	clock.Clock
	now time.Time
}

func (c *fixedClock) Now() time.Time {
	return c.now
}
