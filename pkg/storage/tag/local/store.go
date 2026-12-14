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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type store struct {
	clock                 clock.Clock
	getLeaseRenewalCutoff func() time.Time
	maximumTimestampSkew  time.Duration

	lock    sync.RWMutex
	tagsMap lossymap.Map[tag.Key, ValueWithLease, struct{}]
}

// ValueWithLease contains all of the properties of a tag that are
// tracked by the local storage backend.
type ValueWithLease struct {
	SignedValue tag.SignedValue
	Lease       object_flatbacked.Lease
}

// CompareValuesWithLease is the value comparator that should be used
// for maps of tags. Tags pointing to newer values are preferred. For
// tags with the same timestamp, the one with the newer lease is
// preferred. Without the latter, renewing the lease of a tag, which
// stores the same signed value with a newer lease, would be discarded,
// causing every subsequent resolution of the tag to renew it again.
func CompareValuesWithLease(a, b *ValueWithLease) int {
	if c := a.SignedValue.Value.Timestamp.Compare(b.SignedValue.Value.Timestamp); c != 0 {
		return c
	}
	return cmp.Compare(a.Lease, b.Lease)
}

// NewStore creates a tag store that is backed by local disks.
//
// Tags are reported as being complete if the lease of the object they
// reference is at or above the cutoff returned by
// getLeaseRenewalCutoff. This cutoff must not be below the watermark
// of the cluster. Tags with leases below it are reported as being
// incomplete, so that the caller renews them before they expire.
//
// Values whose timestamp lies further in the future than
// maximumTimestampSkew are rejected. As tags prefer values with higher
// timestamps, such values would otherwise prevent the tag from being
// updated until the current time catches up with them.
func NewStore(tagsMap lossymap.Map[tag.Key, ValueWithLease, struct{}], clock clock.Clock, getLeaseRenewalCutoff func() time.Time, maximumTimestampSkew time.Duration) tag.Store[object.Namespace, object_flatbacked.Lease] {
	return &store{
		clock:                 clock,
		getLeaseRenewalCutoff: getLeaseRenewalCutoff,
		maximumTimestampSkew:  maximumTimestampSkew,
		tagsMap:               tagsMap,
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

func (s *store) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease object_flatbacked.Lease) error {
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

	s.lock.Lock()
	defer s.lock.Unlock()

	if timestampInFuture {
		// Reject values whose timestamp lies too far in the
		// future. Only permit them if the value is already
		// stored, so that values stored before this check was
		// introduced can still have their leases renewed.
		//
		// OUT_OF_RANGE is used, as opposed to
		// INVALID_ARGUMENT, as the same value is accepted once
		// the current time has caught up with it. Clients can
		// use it to distinguish this from malformed requests.
		if existing, err := s.tagsMap.Get(key, struct{}{}); err != nil || !existing.SignedValue.Equal(value) {
			return status.Errorf(codes.OutOfRange, "Timestamp of value lies %s in the future, which exceeds the maximum permitted clock skew of %s", value.Value.Timestamp.Sub(now), s.maximumTimestampSkew)
		}
	}

	return s.tagsMap.Put(
		key,
		ValueWithLease{
			SignedValue: value,
			Lease:       lease,
		},
		struct{}{},
	)
}
