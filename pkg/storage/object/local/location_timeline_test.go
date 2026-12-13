package local

import (
	"fmt"
	"testing"
	"time"

	pb "bonanza.build/pkg/proto/storage/object/local"

	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestLocationTimeline(t *testing.T) {
	t0 := time.Unix(1700000000, 0).UTC()

	t.Run("SafeSinceAndWatermark", func(t *testing.T) {
		var lt locationTimeline
		lt.record(0, t0, time.Time{})
		lt.record(100, t0.Add(10*time.Second), time.Time{})
		lt.record(200, t0.Add(20*time.Second), time.Time{})

		// Entries that are too close to each other in time,
		// or don't increase the location are ignored.
		lt.record(300, t0.Add(20*time.Second+time.Millisecond), time.Time{})
		lt.record(150, t0.Add(30*time.Second), time.Time{})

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

	t.Run("RaisedWatermark", func(t *testing.T) {
		var lt locationTimeline
		lt.record(0, t0, time.Time{})

		// If no data has been written since the last entry was
		// recorded, its time can be raised.
		lt.record(0, t0.Add(10*time.Second), t0.Add(9*time.Second))
		require.Equal(t, t0.Add(10*time.Second), lt.getSafeSince(0))

		// Once data has been written, an entry is recorded
		// regardless of the granularity if the watermark is
		// raised above the last entry.
		lt.record(100, t0.Add(10*time.Second+time.Millisecond), time.Time{})
		lt.record(200, t0.Add(10*time.Second+3*time.Millisecond), t0.Add(10*time.Second+2*time.Millisecond))
		require.Equal(t, t0.Add(10*time.Second), lt.getSafeSince(199))
		require.Equal(t, t0.Add(10*time.Second+3*time.Millisecond), lt.getSafeSince(200))

		// Subsequent writes respect the granularity again.
		lt.record(300, t0.Add(10*time.Second+4*time.Millisecond), t0.Add(10*time.Second+3*time.Millisecond))
		require.Equal(t, t0.Add(10*time.Second+3*time.Millisecond), lt.getSafeSince(300))

		// If the watermark is raised again, the entry that was
		// recorded early is replaced.
		lt.record(400, t0.Add(10*time.Second+6*time.Millisecond), t0.Add(10*time.Second+5*time.Millisecond))
		require.Equal(t, []locationTimelineEntry{
			{location: 0, time: t0.Add(10 * time.Second)},
			{location: 400, time: t0.Add(10*time.Second + 6*time.Millisecond)},
		}, lt.entries)
	})

	t.Run("WatermarkAheadOfClock", func(t *testing.T) {
		// Entries must never be recorded with a time later than
		// the current time, even if the watermark is ahead of it.
		// Otherwise, data would get leases that a subsequent
		// raise of the watermark to a lower value would not
		// invalidate.
		var lt locationTimeline
		lt.record(0, t0, time.Time{})
		lt.record(100, t0.Add(10*time.Second), time.Time{})

		// The watermark may be one nanosecond above the last
		// entry (e.g., due to discardLocation()), while the
		// clock hasn't advanced.
		lt.record(200, t0.Add(10*time.Second), t0.Add(10*time.Second+time.Nanosecond))
		require.Equal(t, t0.Add(10*time.Second), lt.getSafeSince(200))

		// The clock may have been stepped back.
		lt.record(300, t0.Add(5*time.Second), t0.Add(10*time.Second+5*time.Millisecond))
		require.Equal(t, t0.Add(10*time.Second), lt.getSafeSince(300))

		// Once the clock has caught up, entries are recorded at
		// the regular granularity.
		lt.record(400, t0.Add(10*time.Second+500*time.Millisecond), t0.Add(10*time.Second+time.Second))
		require.Equal(t, t0.Add(10*time.Second), lt.getSafeSince(400))
		lt.record(500, t0.Add(11*time.Second), t0.Add(11*time.Second+time.Millisecond))
		require.Equal(t, t0.Add(11*time.Second), lt.getSafeSince(500))
		for _, entry := range lt.entries {
			require.False(t, entry.time.After(t0.Add(11*time.Second)))
		}
	})

	t.Run("FineGranularityAfterInvalidation", func(t *testing.T) {
		// After invalidating leases, entries are recorded at a
		// finer granularity for one regular granularity period.
		var lt locationTimeline
		lt.record(0, t0, time.Time{})
		tA := t0.Add(10 * time.Second)
		lt.invalidate(tA)
		location := uint64(0)
		for now := tA; now.Before(tA.Add(3 * time.Second)); now = now.Add(time.Millisecond) {
			lt.record(location, now, tA)
			location += 10
		}
		// The entry recorded at startup is raised, as no data
		// has been written after it. It is followed by an entry
		// every 10 ms during the first second, and one entry per
		// second afterwards.
		require.Len(t, lt.entries, 100+2)
		for i := 0; i < 100; i++ {
			require.Equal(t, tA.Add(time.Duration(i)*locationTimelineFineGranularity), lt.entries[i].time)
		}
		require.Equal(t, tA.Add(1990*time.Millisecond), lt.entries[100].time)
		require.Equal(t, tA.Add(2990*time.Millisecond), lt.entries[101].time)
	})

	t.Run("RisingWatermark", func(t *testing.T) {
		// A watermark that continuously trails the current time
		// should not cause an entry to be recorded for every
		// write. At most two entries per granularity.
		var lt locationTimeline
		now := t0
		for location := uint64(0); location < 100000; location += 10 {
			now = now.Add(time.Millisecond)
			lt.record(location, now, now.Add(-time.Microsecond))
			require.False(t, lt.getSafeSince(location).Before(now.Add(-time.Microsecond)))
		}
		require.LessOrEqual(t, len(lt.entries), 2*int(now.Sub(t0)/locationTimelineGranularity)+2)
	})

	for _, watermarkLag := range []time.Duration{0, 500 * time.Millisecond} {
		t.Run(fmt.Sprintf("ThinningPreservesValidity%s", watermarkLag), func(t *testing.T) {
			// Hand out leases while writing lots of data.
			// Leases of objects that are overwritten must
			// always be lower than the watermark, even if
			// entries of the timeline are thinned out or
			// replaced in the meantime.
			testThinningPreservesValidity(t, t0, watermarkLag)
		})
	}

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

		reloaded := newLocationTimelineFromPersistentState(entries, watermark, 150)
		require.Equal(t, t0.Add(10*time.Second), reloaded.getSafeSince(120))
		require.Equal(t, t0.Add(5*time.Second), reloaded.getWatermark(0, t0.Add(30*time.Second)))
	})
}

func testThinningPreservesValidity(t *testing.T, t0 time.Time, watermarkLag time.Duration) {
	const span = 10000
	var lt locationTimeline
	type issuedLease struct {
		location  uint64
		safeSince time.Time
	}
	var leases []issuedLease
	now := t0
	for location := uint64(0); location < 50*span; location += 37 {
		now = now.Add(700 * time.Millisecond)
		var watermark time.Time
		if watermarkLag > 0 {
			watermark = now.Add(-watermarkLag)
		}
		lt.record(location, now, watermark)
		leases = append(leases, issuedLease{
			location:  location,
			safeSince: lt.getSafeSince(location),
		})

		if location > span {
			minimumLocation := location - span
			lt.prune(minimumLocation)
			watermark := lt.getWatermark(minimumLocation, now)
			for _, lease := range leases {
				if lease.location < minimumLocation {
					require.True(t, lease.safeSince.Before(watermark))
				}
			}
			for len(leases) > 0 && leases[0].location < minimumLocation {
				leases = leases[1:]
			}
		}
		require.LessOrEqual(t, len(lt.entries), locationTimelineMaximumEntries)
	}
}
