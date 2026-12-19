package local

import (
	"cmp"
	"context"
	"sync"
	"time"

	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	storePrometheusMetrics sync.Once

	storeUpdatesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag_local_store",
			Name:      "updates_total",
			Help:      "Number of requests to update tags, partitioned by whether the provided value was stored, and why",
		},
		[]string{"outcome"},
	)
)

type store struct {
	clock                 clock.Clock
	getWatermark          func() time.Time
	getLeaseRenewalCutoff func() time.Time
	maximumTimestampSkew  time.Duration

	lock    sync.RWMutex
	tagsMap lossymap.Map[tag.Key, ValueWithLease, struct{}]

	updatesInserted                          prometheus.Counter
	updatesRenewed                           prometheus.Counter
	updatesKeptSameReference                 prometheus.Counter
	updatesKeptDifferentReference            prometheus.Counter
	updatesReplacedNewer                     prometheus.Counter
	updatesReplacedSameTimestamp             prometheus.Counter
	updatesReplacedNotLiveSameReference      prometheus.Counter
	updatesReplacedNotLiveDifferentReference prometheus.Counter
}

// ValueWithLease contains all of the properties of a tag that are
// tracked by the local storage backend.
type ValueWithLease struct {
	SignedValue tag.SignedValue
	Lease       object_flatbacked.Lease
}

// CompareValuesForEviction is the value comparator that should be used
// for hash maps of tags. If records of different tags collide in the
// hash map, the record having the oldest lease is displaced first.
// Leases of tags that are in use are renewed, regardless of when their
// value was created. Ordering records by the timestamp of their value
// would cause tags that have not been updated for a long time to be
// displaced first, even if they are used frequently.
//
// Whether the value of an existing tag is replaced by a new value is
// not determined by this comparator, but by the store itself. Hash maps
// of tags must therefore be created with
// lossymap.WithSameKeyReplacer(ReplaceExistingValue).
func CompareValuesForEviction(a, b *ValueWithLease) int {
	if c := cmp.Compare(a.Lease, b.Lease); c != 0 {
		return c
	}
	return a.SignedValue.Value.Timestamp.Compare(b.SignedValue.Value.Timestamp)
}

// ReplaceExistingValue is the same key replacer that should be used for
// hash maps of tags. The store only writes values into the hash map
// after determining that they should replace the existing value of the
// tag. The hash map must therefore always replace it.
func ReplaceExistingValue(oldValue, newValue *ValueWithLease) bool {
	return true
}

// NewStore creates a tag store that is backed by local disks.
//
// Tags are reported as being complete if the lease of the object they
// reference is at or above the cutoff returned by
// getLeaseRenewalCutoff. This cutoff must not be below the watermark
// of the cluster, which is returned by getWatermark. Tags with leases
// below the cutoff are reported as being incomplete, so that the caller
// renews them before they expire.
//
// If a value is written for a tag that already has a value, the value
// whose lease is valid (i.e., at or above the watermark) is preferred.
// The objects referenced by such values are guaranteed to be present.
// If both or neither of the values have a valid lease, the value having
// the highest timestamp is kept.
//
// Values whose timestamp lies further in the future than
// maximumTimestampSkew are rejected. As tags prefer values with higher
// timestamps, such values would otherwise prevent the tag from being
// updated until the current time catches up with them.
func NewStore(tagsMap lossymap.Map[tag.Key, ValueWithLease, struct{}], clock clock.Clock, getWatermark, getLeaseRenewalCutoff func() time.Time, maximumTimestampSkew time.Duration) tag.Store[object.Namespace, object_flatbacked.Lease] {
	storePrometheusMetrics.Do(func() {
		prometheus.MustRegister(storeUpdatesTotal)
	})

	return &store{
		clock:                 clock,
		getWatermark:          getWatermark,
		getLeaseRenewalCutoff: getLeaseRenewalCutoff,
		maximumTimestampSkew:  maximumTimestampSkew,
		tagsMap:               tagsMap,

		updatesInserted:                          storeUpdatesTotal.WithLabelValues("inserted"),
		updatesRenewed:                           storeUpdatesTotal.WithLabelValues("renewed"),
		updatesKeptSameReference:                 storeUpdatesTotal.WithLabelValues("kept_same_reference"),
		updatesKeptDifferentReference:            storeUpdatesTotal.WithLabelValues("kept_different_reference"),
		updatesReplacedNewer:                     storeUpdatesTotal.WithLabelValues("replaced_newer"),
		updatesReplacedSameTimestamp:             storeUpdatesTotal.WithLabelValues("replaced_same_timestamp"),
		updatesReplacedNotLiveSameReference:      storeUpdatesTotal.WithLabelValues("replaced_not_live_same_reference"),
		updatesReplacedNotLiveDifferentReference: storeUpdatesTotal.WithLabelValues("replaced_not_live_different_reference"),
	}
}

func (s *store) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	s.lock.RLock()
	valueWithLease, err := s.tagsMap.Get(key, struct{}{})
	s.lock.RUnlock()
	if err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, err
	}
	leaseIncompleteCutoff := object_flatbacked.NewLeaseFromTime(s.getLeaseRenewalCutoff())
	return valueWithLease.SignedValue, valueWithLease.Lease != 0 && valueWithLease.Lease >= leaseIncompleteCutoff, nil
}

func (s *store) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease object_flatbacked.Lease) (tag.SignedValue, bool, error) {
	var badSignedValue tag.SignedValue
	now := s.clock.Now()
	timestampInFuture := value.Value.Timestamp.After(now.Add(s.maximumTimestampSkew))

	// Leases are computed by the storage shard holding the object
	// the tag references, based on its own clock. Prevent clock
	// skew from causing leases to remain valid for longer than
	// intended by capping them to the current time. Watermarks
	// received from other shards are capped in the same way.
	if leaseNow := object_flatbacked.NewLeaseFromTime(now); lease > leaseNow {
		lease = leaseNow
	}
	leaseInvalidCutoff := object_flatbacked.NewLeaseFromTime(s.getWatermark())
	leaseIncompleteCutoff := object_flatbacked.NewLeaseFromTime(s.getLeaseRenewalCutoff())

	s.lock.Lock()
	defer s.lock.Unlock()

	existingValue, err := s.tagsMap.Get(key, struct{}{})
	found := true
	if err != nil {
		if status.Code(err) != codes.NotFound {
			return badSignedValue, false, util.StatusWrap(err, "Failed to get existing value of tag")
		}
		found = false
	}

	if timestampInFuture && (!found || !existingValue.SignedValue.Equal(value)) {
		// Reject values whose timestamp lies too far in the
		// future. Only permit them if the value is already
		// stored, so that values stored before this check was
		// introduced can still have their leases renewed.
		//
		// OUT_OF_RANGE is used, as opposed to
		// INVALID_ARGUMENT, as the same value is accepted once
		// the current time has caught up with it. Clients can
		// use it to distinguish this from malformed requests.
		return badSignedValue, false, status.Errorf(codes.OutOfRange, "Timestamp of value lies %s in the future, which exceeds the maximum permitted clock skew of %s", value.Value.Timestamp.Sub(now), s.maximumTimestampSkew)
	}

	// Determine whether the provided value should replace the
	// existing one. Values having a higher timestamp are preferred.
	// If the timestamps are equal, the one having the higher lease
	// is preferred. Without the latter, renewing the lease of a
	// tag, which stores the same signed value with a higher lease,
	// would be discarded, causing every subsequent resolution of the
	// tag to renew it again.
	keepExisting := func(outcome prometheus.Counter) (tag.SignedValue, bool, error) {
		outcome.Inc()
		return existingValue.SignedValue, existingValue.Lease != 0 && existingValue.Lease >= leaseIncompleteCutoff, nil
	}
	if found {
		if existingValue.SignedValue.Equal(value) {
			if lease <= existingValue.Lease {
				return keepExisting(s.updatesKeptSameReference)
			}
			s.updatesRenewed.Inc()
		} else {
			// Prefer values whose lease is valid, as the
			// objects referenced by them are guaranteed to
			// be present. Values whose leases are invalid
			// may refer to objects that no longer exist.
			//
			// Replacements are reported separately depending
			// on whether the reference changes, as only
			// those that change it affect what readers of
			// the tag obtain.
			sameReference := existingValue.SignedValue.Value.Reference == value.Value.Reference
			existingLive := existingValue.Lease != 0 && existingValue.Lease >= leaseInvalidCutoff
			newLive := lease != 0 && lease >= leaseInvalidCutoff
			if existingLive && !newLive {
				if sameReference {
					return keepExisting(s.updatesKeptSameReference)
				}
				return keepExisting(s.updatesKeptDifferentReference)
			} else if !existingLive && newLive {
				if sameReference {
					s.updatesReplacedNotLiveSameReference.Inc()
				} else {
					s.updatesReplacedNotLiveDifferentReference.Inc()
				}
			} else {
				switch existingValue.SignedValue.Value.Timestamp.Compare(value.Value.Timestamp) {
				case -1:
					s.updatesReplacedNewer.Inc()
				case 0:
					if lease <= existingValue.Lease {
						return keepExisting(s.updatesKeptDifferentReference)
					}
					s.updatesReplacedSameTimestamp.Inc()
				case 1:
					if sameReference {
						return keepExisting(s.updatesKeptSameReference)
					}
					return keepExisting(s.updatesKeptDifferentReference)
				}
			}
		}
	} else {
		s.updatesInserted.Inc()
	}

	if err := s.tagsMap.Put(
		key,
		ValueWithLease{
			SignedValue: value,
			Lease:       lease,
		},
		struct{}{},
	); err != nil {
		return badSignedValue, false, err
	}
	return value, lease != 0 && lease >= leaseIncompleteCutoff, nil
}
