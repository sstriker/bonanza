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
)

type store struct {
	clock           clock.Clock
	getLeaseCutoffs func() object.LeaseCutoffs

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
// reference is at or above the completeness cutoff returned by
// getLeaseCutoffs. Tags with leases below it are reported as being
// incomplete, so that the caller renews them before they expire. Tags
// that are complete, but whose leases are below the renewal cutoff are
// reported as being due for renewal.
func NewStore(tagsMap lossymap.Map[tag.Key, ValueWithLease, struct{}], clock clock.Clock, getLeaseCutoffs func() object.LeaseCutoffs) tag.Store[object.Namespace, object_flatbacked.Lease] {
	return &store{
		clock:           clock,
		getLeaseCutoffs: getLeaseCutoffs,
		tagsMap:         tagsMap,
	}
}

func (s *store) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, bool, error) {
	s.lock.RLock()
	valueWithLease, err := s.tagsMap.Get(key, struct{}{})
	s.lock.RUnlock()
	if err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, false, err
	}
	leaseCutoffs := s.getLeaseCutoffs()
	complete := valueWithLease.Lease != 0 && valueWithLease.Lease >= object_flatbacked.NewLeaseFromTime(leaseCutoffs.Completeness)
	renewalDue := complete && valueWithLease.Lease < object_flatbacked.NewLeaseFromTime(leaseCutoffs.Renewal)
	return valueWithLease.SignedValue, complete, renewalDue, nil
}

func (s *store) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease object_flatbacked.Lease) error {
	// Leases are computed by the storage shard holding the object
	// the tag references, based on its own clock. Prevent clock
	// skew from causing leases to remain valid for longer than
	// intended by capping them to the current time. Watermarks
	// received from other shards are capped in the same way.
	if leaseNow := object_flatbacked.NewLeaseFromTime(s.clock.Now()); lease > leaseNow {
		lease = leaseNow
	}

	s.lock.Lock()
	defer s.lock.Unlock()

	return s.tagsMap.Put(
		key,
		ValueWithLease{
			SignedValue: value,
			Lease:       lease,
		},
		struct{}{},
	)
}
