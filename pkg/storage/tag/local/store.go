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
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	storePrometheusMetrics sync.Once

	storeClaimsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag_local_store",
			Name:      "claims_total",
			Help:      "Number of requests to write claims, partitioned by whether the provided claim was stored, and why",
		},
		[]string{"outcome"},
	)
)

type store struct {
	clock                 clock.Clock
	getLeaseCutoffs       func() object.LeaseCutoffs
	claimsInserted        prometheus.Counter
	claimsReplacedExpired prometheus.Counter
	claimsReplacedEarlier prometheus.Counter
	claimsRenewed         prometheus.Counter
	claimsKeptSame        prometheus.Counter
	claimsKeptOther       prometheus.Counter

	lock    sync.RWMutex
	tagsMap lossymap.Map[tag.Key, ValueWithLease, tag.Key]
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
// reference is at or above the completeness cutoff returned by
// getLeaseCutoffs. Tags with leases below it are reported as being
// incomplete, so that the caller renews them before they expire. Tags
// that are complete, but whose leases are below the renewal cutoff are
// reported as being due for renewal. Claims whose lease is below the
// watermark returned by getLeaseCutoffs may reference objects that
// are gone, and are replaced by any claim that is written.
func NewStore(tagsMap lossymap.Map[tag.Key, ValueWithLease, tag.Key], clock clock.Clock, getLeaseCutoffs func() object.LeaseCutoffs) tag.Store[object.Namespace, object_flatbacked.Lease] {
	storePrometheusMetrics.Do(func() {
		prometheus.MustRegister(storeClaimsTotal)
	})

	return &store{
		clock:                 clock,
		getLeaseCutoffs:       getLeaseCutoffs,
		claimsInserted:        storeClaimsTotal.WithLabelValues("inserted"),
		claimsReplacedExpired: storeClaimsTotal.WithLabelValues("replaced_expired"),
		claimsReplacedEarlier: storeClaimsTotal.WithLabelValues("replaced_earlier"),
		claimsRenewed:         storeClaimsTotal.WithLabelValues("renewed"),
		claimsKeptSame:        storeClaimsTotal.WithLabelValues("kept_same"),
		claimsKeptOther:       storeClaimsTotal.WithLabelValues("kept_other"),

		tagsMap: tagsMap,
	}
}

func (s *store) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, bool, error) {
	s.lock.RLock()
	valueWithLease, err := s.tagsMap.Get(key, key)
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

// laterThan returns a time that lies at least 1 ns after a given time,
// and that is not before now. It is used to give a record an age that
// makes it compare as younger than the record it replaces.
func laterThan(t, now time.Time) time.Time {
	if t = t.Add(time.Nanosecond); t.After(now) {
		return t
	}
	return now
}

func (s *store) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease object_flatbacked.Lease) (tag.SignedValue, error) {
	// Leases are computed by the storage shard holding the object
	// the tag references, based on its own clock. Prevent clock
	// skew from causing leases to remain valid for longer than
	// intended by capping them to the current time. Watermarks
	// received from other shards are capped in the same way.
	now := s.clock.Now()
	if leaseNow := object_flatbacked.NewLeaseFromTime(now); lease > leaseNow {
		lease = leaseNow
	}
	b := ValueWithLease{
		SignedValue: value,
		Lease:       lease,
	}

	s.lock.Lock()
	defer s.lock.Unlock()

	if !value.Value.KeepFirst {
		if err := s.tagsMap.Put(key, b, key); err != nil {
			var badSignedValue tag.SignedValue
			return badSignedValue, err
		}
		return value, nil
	}

	// Decide whether the claim replaces the record that is stored,
	// and give the record that is written an age that makes the
	// map's own comparison of records of the same key agree. A
	// claim that replaces a live claim is given an age within 1 ns
	// of the claim it replaces, so that it is written into the
	// same slot of the map.
	//
	// Among live claims, the one that tag.CompareClaims() prefers
	// is kept, as the mirrored layer does when replicas differ.
	a, err := s.tagsMap.Get(key, key)
	watermarkLease := object_flatbacked.NewLeaseFromTime(s.getLeaseCutoffs().Watermark)
	switch {
	case status.Code(err) == codes.NotFound:
		b.StoredAt = now
		s.claimsInserted.Inc()
	case err != nil:
		var badSignedValue tag.SignedValue
		return badSignedValue, err
	case !a.SignedValue.Value.KeepFirst:
		// A tag key either holds claims or other values, so
		// this only happens if a tag is misused. Let the claim
		// replace the value.
		b.StoredAt = laterThan(a.getAge(), now)
		s.claimsInserted.Inc()
	case b.SignedValue.Equal(a.SignedValue):
		// The same claim, even if its lease has expired. A
		// later lease is a renewal, which is stored with the
		// age of the stored record, so that it is written into
		// the same slot of the map.
		if b.Lease <= a.Lease {
			s.claimsKeptSame.Inc()
			return a.SignedValue, nil
		}
		b.StoredAt = a.StoredAt
		s.claimsRenewed.Inc()
	case a.Lease < watermarkLease:
		// The objects referenced by the stored claim may be
		// gone. As it can no longer be used, any claim may
		// replace it.
		b.StoredAt = laterThan(a.StoredAt, now)
		s.claimsReplacedExpired.Inc()
	case b.Lease < watermarkLease:
		// The objects referenced by the provided claim may be
		// gone, while the stored claim, which is another one,
		// can still be used.
		s.claimsKeptOther.Inc()
		return a.SignedValue, nil
	case tag.CompareClaims(&b.SignedValue, &a.SignedValue) < 0:
		// The claim was signed before the stored one, or at
		// the same time and has a lower reference.
		b.StoredAt = a.StoredAt.Add(time.Nanosecond)
		s.claimsReplacedEarlier.Inc()
	default:
		// The claim was signed after the stored one, or at
		// the same time and has a higher reference.
		s.claimsKeptOther.Inc()
		return a.SignedValue, nil
	}
	if err := s.tagsMap.Put(key, b, key); err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, err
	}
	return b.SignedValue, nil
}
