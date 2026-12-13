package local

import (
	"crypto/rand"
	"time"

	pb "bonanza.build/pkg/proto/storage/object/local"

	"github.com/buildbarn/bb-storage/pkg/clock"
)

// LeaseTrackingConfiguration contains the parameters for tracking
// leases of objects and the watermark of a local object store. Lease
// tracking is only needed when the store is used by storage shards.
type LeaseTrackingConfiguration struct {
	Clock clock.Clock

	// The watermark is computed as if all data that will be
	// overwritten within this amount of time is already gone.
	WatermarkLookahead time.Duration

	// If set, objects whose lease is lower than the value returned
	// by this function are rewritten when UploadObject() is called,
	// so that they get a new lease. This is only used by Store.
	MinimumSafeSince func() time.Time

	// The lease renewal cutoff reported by GetLeaseRenewalCutoff()
	// is computed as if, on top of the data that is overwritten
	// within the watermark lookahead, this fraction of the capacity
	// of the location-blob map is overwritten as well. Leases of
	// objects stored in that part of the location-blob map should
	// be renewed proactively. As long as the location-blob map has
	// enough free space, no data gets overwritten, and the cutoff
	// is equal to the watermark.
	LeaseRenewalFraction float64

	// If set, the value returned by this function is persisted as
	// part of a clean shutdown, and reported by GetIncarnation()
	// after the next startup. This is used by storage shards to
	// preserve the last LeaseValidationContext.incarnations_hash
	// they received across restarts.
	GetLastIncarnationsHash func() []byte

	// If set, this function is called as part of a clean shutdown,
	// before the lease tracking state is persisted. Leases stored
	// in other data structures (e.g., maps of leases or tags) are
	// only valid after a restart if the lease tracking state is
	// present. This function can be used to ensure that such data
	// structures are written to persistent storage first.
	SyncOnCleanShutdown func() error

	// If set, this function returns the highest watermark of the
	// cluster that has been observed. It is used by storage shards
	// to ensure that data written after a raise of the watermark
	// of the cluster gets a lease at or above it, as opposed to
	// one derived from the timeline entry that was recorded before
	// the raise. It is called once for every write that raises the
	// maximum location of the store, while holding the store's
	// lock, so it must be cheap and must not acquire that lock.
	GetClusterWatermark func() time.Time
}

// incarnationSizeBytes is the size of incarnations that are generated
// when no lease tracking state is present.
const incarnationSizeBytes = 16

// leaseTracker keeps track of the points in time at which data was
// written to the location-blob map, so that leases of objects and the
// watermark of the store can be computed.
//
// A nil leaseTracker is valid, and corresponds to lease tracking being
// disabled. All leases and the watermark are then reported as the zero
// time, and no state is persisted.
type leaseTracker struct {
	clock                   clock.Clock
	watermarkLookahead      time.Duration
	getLastIncarnationsHash func() []byte
	getClusterWatermark     func() time.Time

	// Data is overwritten once the maximum location exceeds it by
	// this amount.
	maximumLocationSpan uint64

	// The amount of data, beyond what is written during the
	// watermark lookahead, that is assumed to be overwritten when
	// computing the lease renewal cutoff.
	leaseRenewalBytes uint64

	// The incarnation of the store, and the last incarnations hash
	// that was persisted alongside it.
	incarnation          []byte
	lastIncarnationsHash []byte

	locationTimeline   locationTimeline
	watermark          time.Time
	leaseRenewalCutoff time.Time
}

// newLeaseTracker creates a leaseTracker. State is only persisted when
// the previous instance shut down cleanly, in which case the timeline
// and the incarnation are reloaded from it. Otherwise, data written
// after the persistent state was written may have been lost, even
// though leases of such data may have been handed out. The watermark is
// then raised to the current time to invalidate them, and a new
// incarnation is generated.
func newLeaseTracker(configuration *LeaseTrackingConfiguration, state *pb.LeaseTrackingState, maximumLocation, maximumLocationSpan uint64) *leaseTracker {
	if configuration == nil {
		return nil
	}
	lt := &leaseTracker{
		clock:                   configuration.Clock,
		watermarkLookahead:      configuration.WatermarkLookahead,
		getLastIncarnationsHash: configuration.GetLastIncarnationsHash,
		getClusterWatermark:     configuration.GetClusterWatermark,
		maximumLocationSpan:     maximumLocationSpan,
		leaseRenewalBytes:       uint64(configuration.LeaseRenewalFraction * float64(maximumLocationSpan)),
		incarnation:             state.GetIncarnation(),
		lastIncarnationsHash:    state.GetLastIncarnationsHash(),
		locationTimeline: newLocationTimelineFromPersistentState(
			state.GetLocationTimeline(),
			state.GetWatermark(),
			maximumLocation,
		),
	}
	now := lt.clock.Now()
	if state == nil {
		lt.locationTimeline.raiseFloor(now)
	}
	if len(lt.incarnation) == 0 {
		lt.incarnation = make([]byte, incarnationSizeBytes)
		rand.Read(lt.incarnation)
		lt.lastIncarnationsHash = nil
	}
	lt.locationTimeline.record(maximumLocation, now, time.Time{})
	return lt
}

// reset is called when all data stored in the location-blob map is
// lost.
func (lt *leaseTracker) reset() {
	if lt != nil {
		lt.locationTimeline.reset(lt.clock.Now())
	}
}

// record that writing data at a given location starts now.
//
// Leases derived from timeline entries older than the watermark are
// no longer valid. Provide the effective watermark (the highest of the
// store's own watermark and that of the cluster), so that the timeline
// can start a new entry if the latest one has dropped below it.
// Otherwise, data written up to a second after a raise of the
// watermark would get a lease that is already invalid.
func (lt *leaseTracker) record(location uint64) {
	if lt != nil {
		watermark := lt.watermark
		if lt.getClusterWatermark != nil {
			if clusterWatermark := lt.getClusterWatermark(); watermark.Before(clusterWatermark) {
				watermark = clusterWatermark
			}
		}
		lt.locationTimeline.record(location, lt.clock.Now(), watermark)
	}
}

// update the watermark after the minimum or maximum location of the
// data stored in the location-blob map has changed.
func (lt *leaseTracker) update(minimumLocation, maximumLocation uint64) {
	if lt != nil {
		now := lt.clock.Now()
		lt.locationTimeline.prune(minimumLocation)
		// Account for the data that gets overwritten during the
		// lookahead.
		overwrittenLocation := minimumLocation
		futureMaximumLocation := maximumLocation + lt.locationTimeline.getLookaheadBytes(maximumLocation, lt.watermarkLookahead, now)
		if futureMaximumLocation > minimumLocation+lt.maximumLocationSpan {
			overwrittenLocation = futureMaximumLocation - lt.maximumLocationSpan
		}
		lt.watermark = lt.locationTimeline.getWatermark(overwrittenLocation, now)

		// Compute the lease renewal cutoff in the same way, but
		// assume that more data is overwritten. Objects that are
		// not at risk of being overwritten in the near future
		// don't need to have their leases renewed, regardless of
		// how long ago they were written.
		renewalOverwrittenLocation := minimumLocation
		if renewalMaximumLocation := futureMaximumLocation + lt.leaseRenewalBytes; renewalMaximumLocation > minimumLocation+lt.maximumLocationSpan {
			renewalOverwrittenLocation = renewalMaximumLocation - lt.maximumLocationSpan
		}
		lt.leaseRenewalCutoff = lt.locationTimeline.peekWatermark(renewalOverwrittenLocation, now)
		if lt.leaseRenewalCutoff.Before(lt.watermark) {
			lt.leaseRenewalCutoff = lt.watermark
		}
	}
}

// invalidate raises the watermark to the current time, thereby
// invalidating the leases of all objects.
func (lt *leaseTracker) invalidate() {
	if lt != nil {
		lt.locationTimeline.invalidate(lt.clock.Now())
	}
}

// discardLocation is called when a reference-location map entry
// pointing to a given location is discarded.
func (lt *leaseTracker) discardLocation(location uint64) {
	if lt != nil {
		lt.locationTimeline.discardLocation(location)
	}
}

func (lt *leaseTracker) getSafeSince(location uint64) time.Time {
	if lt == nil {
		return time.Time{}
	}
	return lt.locationTimeline.getSafeSince(location)
}

func (lt *leaseTracker) getIncarnation() ([]byte, []byte) {
	if lt == nil {
		return nil, nil
	}
	return lt.incarnation, lt.lastIncarnationsHash
}

func (lt *leaseTracker) getWatermark() time.Time {
	if lt == nil {
		return time.Time{}
	}
	return lt.watermark
}

func (lt *leaseTracker) getLeaseRenewalCutoff() time.Time {
	if lt == nil {
		return time.Time{}
	}
	return lt.leaseRenewalCutoff
}

// getPersistentState returns the state that needs to be persisted to
// be able to compute leases of objects after a restart. As the state is
// only valid if no data is written after it, it is only returned as
// part of a clean shutdown.
func (lt *leaseTracker) getPersistentState(maximumLocation uint64, cleanShutdown bool) *pb.LeaseTrackingState {
	if lt == nil || !cleanShutdown {
		return nil
	}
	entries, watermark := lt.locationTimeline.getPersistentState(maximumLocation)
	state := pb.LeaseTrackingState_builder{
		LocationTimeline: entries,
		Watermark:        watermark,
	}.Build()
	if lt.incarnation != nil {
		state.SetIncarnation(lt.incarnation)
	}
	if lt.getLastIncarnationsHash != nil {
		state.SetLastIncarnationsHash(lt.getLastIncarnationsHash())
	}
	return state
}
