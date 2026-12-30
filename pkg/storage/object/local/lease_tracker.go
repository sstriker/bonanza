package local

import (
	"crypto/rand"
	"time"

	pb "bonanza.build/pkg/proto/storage/object/local"
	"bonanza.build/pkg/storage/object"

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

	// GetLeaseCutoffs returns the cutoffs of the cluster. Objects
	// whose lease is below the completeness cutoff are rewritten
	// when UploadObject() is called, so that they get a new lease.
	// If the caller requests that leases are renewed, this is also
	// done if the lease is below the renewal cutoff. This is only
	// used by Store.
	GetLeaseCutoffs func() object.LeaseCutoffs

	// LeaseRefreshBudget limits the rate at which objects are
	// rewritten as part of renewing leases in the background. This
	// is only used by Store.
	LeaseRefreshBudget LeaseRefreshBudget

	// The renewal cutoff reported by EpochList.GetLeaseCutoffs() is
	// computed as if, on top of the data that is overwritten
	// within the watermark lookahead, this fraction of the capacity
	// of the location-blob map is overwritten as well. Leases of
	// objects stored in that part of the location-blob map should
	// be renewed proactively. As long as the location-blob map has
	// enough free space, no data gets overwritten, and the cutoff
	// is equal to the watermark.
	LeaseRenewalFraction float64

	// The completeness cutoff reported by
	// EpochList.GetLeaseCutoffs() is computed in the same way, using
	// this fraction of the capacity. It must not exceed
	// LeaseRenewalFraction.
	LeaseReadMarginFraction float64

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
}

// LeaseTrackingStatistics contains properties of the data stored in a
// local object store that are relevant to the renewal of leases. They
// are only used to expose metrics.
type LeaseTrackingStatistics struct {
	// The highest location up to which data has been written. It
	// keeps increasing after the location-blob map has filled up.
	MaximumLocation uint64

	// The amount of data whose lease is below the watermark and the
	// renewal cutoff, respectively. As it is not known which data
	// is still being used, or has been superseded by a newer copy,
	// this is an upper bound on the amount of data that will be
	// rewritten to renew leases.
	ExpiredBytes    uint64
	RenewalDueBytes uint64

	// The number of points in time at which writes are tracked, and
	// the largest amount of data having the same lease. The latter
	// is the amount of data that may become due for renewal at once.
	TimelineEntries            int
	TimelineLargestBucketBytes uint64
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

	// Data is overwritten once the maximum location exceeds it by
	// this amount.
	maximumLocationSpan uint64

	// The amounts of data, beyond what is written during the
	// watermark lookahead, that are assumed to be overwritten when
	// computing the completeness and renewal cutoffs.
	leaseReadMarginBytes uint64
	leaseRenewalBytes    uint64

	// The incarnation of the store, and the last incarnations hash
	// that was persisted alongside it.
	incarnation          []byte
	lastIncarnationsHash []byte

	locationTimeline locationTimeline
	leaseCutoffs     object.LeaseCutoffs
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
		maximumLocationSpan:     maximumLocationSpan,
		leaseReadMarginBytes:    uint64(configuration.LeaseReadMarginFraction * float64(maximumLocationSpan)),
		leaseRenewalBytes:       uint64(configuration.LeaseRenewalFraction * float64(maximumLocationSpan)),
		incarnation:             state.GetIncarnation(),
		lastIncarnationsHash:    state.GetLastIncarnationsHash(),
		locationTimeline: newLocationTimelineFromPersistentState(
			state.GetLocationTimeline(),
			state.GetWatermark(),
			maximumLocation,
			maximumLocationSpan,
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

// record that writing data at a given location starts now. Data written
// preferably gets a lease that is not below minimumSafeSince. This is
// best effort, as entries are added to the location timeline at most
// once per second, using the current time.
func (lt *leaseTracker) record(location uint64, minimumSafeSince time.Time) {
	if lt != nil {
		lt.locationTimeline.record(location, lt.clock.Now(), minimumSafeSince)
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
		futureMaximumLocation := maximumLocation + lt.locationTimeline.getLookaheadBytes(maximumLocation, lt.watermarkLookahead, now)
		getOverwrittenLocation := func(additionalBytes uint64) uint64 {
			if l := futureMaximumLocation + additionalBytes; l > minimumLocation+lt.maximumLocationSpan {
				return l - lt.maximumLocationSpan
			}
			return minimumLocation
		}
		watermark := lt.locationTimeline.getWatermark(getOverwrittenLocation(0), now)

		// Compute the other cutoffs in the same way, but assume
		// that more data is overwritten. Objects that are not at
		// risk of being overwritten in the near future don't
		// need to have their leases renewed, regardless of how
		// long ago they were written.
		lt.leaseCutoffs = object.LeaseCutoffs{
			Watermark:    watermark,
			Completeness: lt.locationTimeline.peekWatermark(getOverwrittenLocation(lt.leaseReadMarginBytes), now),
			Renewal:      lt.locationTimeline.peekWatermark(getOverwrittenLocation(lt.leaseRenewalBytes), now),
		}.RaiseTo(watermark)
	}
}

// invalidate raises the watermark to the current time, thereby
// invalidating the leases of all objects.
func (lt *leaseTracker) invalidate() {
	if lt != nil {
		lt.locationTimeline.raiseFloor(lt.clock.Now())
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

func (lt *leaseTracker) getLeaseCutoffs() object.LeaseCutoffs {
	if lt == nil {
		return object.LeaseCutoffs{}
	}
	return lt.leaseCutoffs
}

// getStatistics returns properties of the data stored between the
// minimum and maximum location that are exposed as metrics.
func (lt *leaseTracker) getStatistics(leaseCutoffs object.LeaseCutoffs, minimumLocation, maximumLocation uint64) LeaseTrackingStatistics {
	statistics := LeaseTrackingStatistics{
		MaximumLocation: maximumLocation,
	}
	if lt != nil {
		statistics.ExpiredBytes = lt.locationTimeline.getBytesBelow(leaseCutoffs.Watermark, minimumLocation, maximumLocation)
		statistics.RenewalDueBytes = lt.locationTimeline.getBytesBelow(leaseCutoffs.Renewal, minimumLocation, maximumLocation)
		statistics.TimelineEntries = len(lt.locationTimeline.entries)
		statistics.TimelineLargestBucketBytes = lt.locationTimeline.getLargestBucketBytes(minimumLocation, maximumLocation)
	}
	return statistics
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
