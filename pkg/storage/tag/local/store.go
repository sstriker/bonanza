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

	lock    sync.RWMutex
	tagsMap lossymap.Map[tag.Key, ValueWithLease, struct{}]
}

// ValueWithLease contains all of the properties of a tag that are
// tracked by the local storage backend.
type ValueWithLease struct {
	SignedValue tag.SignedValue
	Lease       object_flatbacked.Lease

	// For a claim (a value having KeepFirst set), the age of the
	// record, which is set by the storage shard. It only orders the
	// displacement of records in the map. It is not signed, and
	// not returned to clients.
	StoredAt time.Time
}

// getAge returns the age of a record of a tag. For claims it is the
// time at which the shard stored the record. For other values it is
// the timestamp of the value.
func (v *ValueWithLease) getAge() time.Time {
	if v.SignedValue.Value.KeepFirst {
		return v.StoredAt
	}
	return v.SignedValue.Value.Timestamp
}

// CompareValuesWithLease is the value comparator that should be used
// for maps of tags. Younger records are preferred: for values that
// are not claims, newer values. For records of the same age, the one
// with the newer lease is preferred. Without the latter, renewing the
// lease of a tag, which stores the same signed value with a newer
// lease, would be discarded, causing every subsequent resolution of
// the tag to renew it again.
//
// For claims the age is the time at which the record was stored, as
// opposed to the timestamp of the value. Which claim is kept is
// decided by the store before it writes a record, and the store gives
// the record an age that makes this comparator agree.
func CompareValuesWithLease(a, b *ValueWithLease) int {
	if c := a.getAge().Compare(b.getAge()); c != 0 {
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
func NewStore(tagsMap lossymap.Map[tag.Key, ValueWithLease, struct{}], clock clock.Clock, getLeaseRenewalCutoff func() time.Time) tag.Store[object.Namespace, object_flatbacked.Lease] {
	return &store{
		clock:                 clock,
		getLeaseRenewalCutoff: getLeaseRenewalCutoff,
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

// capLease caps a lease to the current time. Leases are computed by
// the storage shard holding the object the tag references, based on
// its own clock. This prevents clock skew from causing leases to remain
// valid for longer than intended. Watermarks received from other shards
// are capped in the same way.
func capLease(lease object_flatbacked.Lease, now time.Time) object_flatbacked.Lease {
	if leaseNow := object_flatbacked.NewLeaseFromTime(now); lease > leaseNow {
		return leaseNow
	}
	return lease
}

func (s *store) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease object_flatbacked.Lease) error {
	if value.Value.KeepFirst {
		return status.Error(codes.InvalidArgument, "Values that are claims cannot be written through UpdateTag()")
	}
	lease = capLease(lease, s.clock.Now())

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
