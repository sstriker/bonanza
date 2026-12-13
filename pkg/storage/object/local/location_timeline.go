package local

import (
	"sort"
	"time"

	pb "bonanza.build/pkg/proto/storage/object/local"

	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// locationTimelineGranularity is the minimum amount of time
	// between successive entries in a locationTimeline.
	locationTimelineGranularity = time.Second

	// locationTimelineFineGranularity is the minimum amount of time
	// between successive entries during the period of
	// locationTimelineGranularity after leases are invalidated.
	// Other storage servers in the cluster tend to invalidate their
	// leases shortly afterwards, raising the watermark of the
	// cluster. Recording entries at a finer granularity ensures
	// that only data written before such a raise ends up with a
	// lease below it, even if this storage server only learns about
	// the raise much later.
	//
	// This does not cover all cases. The period starts when this
	// storage server invalidates its leases. If another storage
	// server only does so more than locationTimelineGranularity
	// later (e.g., because it receives its first request carrying
	// the new incarnations hash late), up to
	// locationTimelineGranularity worth of data written after the
	// resulting watermark may still get a lease below it. Similarly,
	// the watermark is computed using the clock of the storage
	// server that raised it, meaning that clock skew between
	// storage servers extends the period during which data may get
	// a lease below it by the amount of skew. In both cases, the
	// leases of such objects are merely renewed sooner than needed.
	locationTimelineFineGranularity = 10 * time.Millisecond

	// locationTimelineMaximumEntries is the maximum number of
	// entries a locationTimeline retains. When exceeded, the
	// resolution of the oldest half of the timeline is halved.
	locationTimelineMaximumEntries = 1024
)

type locationTimelineEntry struct {
	location uint64
	time     time.Time
}

// locationTimeline keeps track of the points in time at which data was
// written to locations in the location-blob map. It is used to compute
// leases ("safe since" timestamps) for objects and the watermark of the
// store.
//
// Entries are strictly increasing in both location and time. Leases
// and the watermark are derived from the same entries, which ensures
// that the lease of an object that is no longer present is always
// lower than the watermark. Removing entries only causes leases to
// become lower and the watermark to become higher, meaning that the
// timeline may be thinned out at any point without compromising
// correctness.
type locationTimeline struct {
	entries []locationTimelineEntry

	// floor is a lower bound on the watermark. It is raised when
	// data is lost in ways that cannot be expressed by raising the
	// minimum location of the epoch list (e.g., records being
	// discarded from the reference-location map).
	floor time.Time

	// lastWatermark ensures that the watermark never decreases.
	lastWatermark time.Time

	// Until this point in time, entries are recorded at
	// locationTimelineFineGranularity. This is not persisted.
	fineGranularityUntil time.Time
}

func newLocationTimelineFromPersistentState(entries []*pb.LocationTimelineEntry, watermark *timestamppb.Timestamp, maximumLocation uint64) locationTimeline {
	var lt locationTimeline
	for _, entry := range entries {
		e := locationTimelineEntry{
			location: entry.GetLocation(),
			time:     entry.GetTime().AsTime(),
		}
		// Discard entries that refer to data that was not
		// synchronized, or are not properly ordered.
		if e.location > maximumLocation {
			break
		}
		if len(lt.entries) > 0 {
			last := &lt.entries[len(lt.entries)-1]
			if e.location <= last.location || !e.time.After(last.time) {
				continue
			}
		}
		lt.entries = append(lt.entries, e)
	}
	if watermark != nil {
		lt.floor = watermark.AsTime()
		lt.lastWatermark = lt.floor
	}
	return lt
}

// reset discards all entries in the timeline. This is called when all
// data stored in the location-blob map is lost.
func (lt *locationTimeline) reset(now time.Time) {
	lt.entries = lt.entries[:0]
	lt.raiseFloor(now)
}

// raiseFloor raises the lower bound of the watermark.
func (lt *locationTimeline) raiseFloor(t time.Time) {
	if lt.floor.Before(t) {
		lt.floor = t
	}
}

// invalidate the leases of all objects, by raising the lower bound of
// the watermark to the current time. Record entries at a finer
// granularity for a while, as the watermark may be raised further by
// other storage servers that invalidate their leases shortly after.
func (lt *locationTimeline) invalidate(now time.Time) {
	lt.raiseFloor(now)
	lt.fineGranularityUntil = now.Add(locationTimelineGranularity)
}

// record that writing data at a given location starts at a given point
// in time.
//
// Entries are normally at least locationTimelineGranularity apart
// (locationTimelineFineGranularity shortly after invalidating leases).
// However, if the watermark has been raised above the time of the last
// entry, any lease derived from that entry is already invalid. Data
// written from now on would then be considered stale immediately,
// until the next entry is recorded. Prevent this by recording an entry
// right away.
//
// To ensure that a watermark that keeps on rising (e.g., because the
// store is nearly full) doesn't cause an entry to be recorded for
// every write, such an entry replaces the last entry if that entry was
// itself recorded early. Apart from the fine-grained entries recorded
// shortly after invalidating leases, entries thus remain at least
// locationTimelineGranularity apart, except for the last one, meaning
// the number of entries recorded per unit of time does not increase.
// Removing the last entry only lowers the leases of data written since,
// which were already below the watermark.
//
// Entries are never recorded with a time later than the current time,
// as that could cause data to get leases that aren't invalidated by a
// subsequent raise of the watermark to a value below them. If the
// watermark is ahead of the current time (e.g., because the clock was
// stepped back), only the regular granularity is respected.
func (lt *locationTimeline) record(location uint64, now, watermark time.Time) {
	if n := len(lt.entries); n > 0 {
		last := &lt.entries[n-1]
		if location < last.location {
			return
		}
		if !last.time.Before(watermark) || now.Before(watermark) {
			// Leases derived from the last entry are still
			// valid, or no entry at or above the watermark
			// can be recorded. Respect the granularity.
			granularity := locationTimelineGranularity
			if now.Before(lt.fineGranularityUntil) {
				granularity = locationTimelineFineGranularity
			}
			if location == last.location || now.Before(last.time.Add(granularity)) {
				return
			}
		} else if location == last.location || (n > 1 && last.time.Before(lt.entries[n-2].time.Add(locationTimelineGranularity))) {
			// No data is stored at or after the location of
			// the last entry, or the last entry was recorded
			// early. Replace it. Data at or after its
			// location gets the lease of the entry before
			// it, which is lower.
			last.location = location
			last.time = now
			return
		}
	}
	if len(lt.entries) >= locationTimelineMaximumEntries {
		// Halve the resolution of the oldest half of the
		// timeline.
		half := len(lt.entries) / 2
		kept := 0
		for i := 0; i < half; i += 2 {
			lt.entries[kept] = lt.entries[i]
			kept++
		}
		kept += copy(lt.entries[kept:], lt.entries[half:])
		lt.entries = lt.entries[:kept]
	}
	lt.entries = append(lt.entries, locationTimelineEntry{
		location: location,
		time:     now,
	})
}

// prune entries that are no longer needed, because the data they
// describe has been overwritten. The last entry at or before the
// minimum location is retained, as it's needed to compute leases of
// objects stored right after it.
func (lt *locationTimeline) prune(minimumLocation uint64) {
	i := 0
	for i+1 < len(lt.entries) && lt.entries[i+1].location <= minimumLocation {
		i++
	}
	if i > 0 {
		lt.entries = lt.entries[:copy(lt.entries, lt.entries[i:])]
	}
}

// getSafeSince returns the lease of an object stored at a given
// location. The zero time is returned if the location precedes all
// entries in the timeline, meaning the object needs to be rewritten
// before a valid lease can be handed out.
func (lt *locationTimeline) getSafeSince(location uint64) time.Time {
	i := sort.Search(len(lt.entries), func(i int) bool {
		return lt.entries[i].location > location
	})
	if i == 0 {
		return time.Time{}
	}
	return lt.entries[i-1].time
}

// getLookaheadBytes estimates the number of bytes of data that will be
// written within a given amount of time, based on the amount of data
// written during the same amount of time in the past. The estimate is
// doubled to account for fluctuations in the write rate.
func (lt *locationTimeline) getLookaheadBytes(maximumLocation uint64, lookahead time.Duration, now time.Time) uint64 {
	if lookahead <= 0 || len(lt.entries) == 0 {
		return 0
	}
	cutoff := now.Add(-lookahead)
	i := sort.Search(len(lt.entries), func(i int) bool {
		return lt.entries[i].time.After(cutoff)
	})
	if i > 0 {
		i--
	}
	if start := lt.entries[i].location; maximumLocation > start {
		return 2 * (maximumLocation - start)
	}
	return 0
}

// getWatermark returns the point in time at or after which all data
// written to the location-blob map will still be present once the
// minimum location has been raised to a given value.
func (lt *locationTimeline) getWatermark(minimumLocation uint64, now time.Time) time.Time {
	watermark := lt.peekWatermark(minimumLocation, now)
	if watermark.Before(lt.lastWatermark) {
		watermark = lt.lastWatermark
	}
	lt.lastWatermark = watermark
	return watermark
}

// peekWatermark is identical to getWatermark, except that it does not
// guarantee that the value returned never decreases, and does not
// affect values returned by subsequent calls to getWatermark. It can
// be used to compute what the watermark would be if the minimum
// location were raised further than it is going to be.
func (lt *locationTimeline) peekWatermark(minimumLocation uint64, now time.Time) time.Time {
	i := sort.Search(len(lt.entries), func(i int) bool {
		return lt.entries[i].location >= minimumLocation
	})
	var watermark time.Time
	if i < len(lt.entries) {
		watermark = lt.entries[i].time
	} else {
		// All data that is currently stored is about to be
		// overwritten. Only data written in the future is
		// considered to be safe.
		watermark = now
		if n := len(lt.entries); n > 0 && !watermark.After(lt.entries[n-1].time) {
			watermark = lt.entries[n-1].time.Add(time.Nanosecond)
		}
	}
	if watermark.Before(lt.floor) {
		watermark = lt.floor
	}
	return watermark
}

// discardLocation is called when the reference-location map entry for
// an object stored at a given location is discarded. Even though the
// data of the object is still present, it can no longer be accessed.
// Raise the floor of the watermark above the lease of the object.
func (lt *locationTimeline) discardLocation(location uint64) {
	if safeSince := lt.getSafeSince(location); !safeSince.IsZero() {
		lt.raiseFloor(safeSince.Add(time.Nanosecond))
	}
}

func (lt *locationTimeline) getPersistentState(maximumLocation uint64) ([]*pb.LocationTimelineEntry, *timestamppb.Timestamp) {
	entries := make([]*pb.LocationTimelineEntry, 0, len(lt.entries))
	for _, entry := range lt.entries {
		if entry.location > maximumLocation {
			break
		}
		entries = append(entries, pb.LocationTimelineEntry_builder{
			Location: entry.location,
			Time:     timestamppb.New(entry.time),
		}.Build())
	}
	watermark := lt.floor
	if watermark.Before(lt.lastWatermark) {
		watermark = lt.lastWatermark
	}
	var watermarkMessage *timestamppb.Timestamp
	if !watermark.IsZero() {
		watermarkMessage = timestamppb.New(watermark)
	}
	return entries, watermarkMessage
}
