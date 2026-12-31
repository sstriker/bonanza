package flatbacked

import (
	"context"
	"sync"
	"time"

	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type store struct {
	base            object.Store[object.FlatReference, time.Time]
	clock           clock.Clock
	getLeaseCutoffs func() object.LeaseCutoffs

	lock      sync.RWMutex
	leasesMap lossymap.Map[object.LocalReference, Lease, Lease]
}

// LeasesMap is used by this storage backend to keep track of leases of
// children that were confirmed to exist.
type LeasesMap = lossymap.Map[object.LocalReference, Lease, Lease]

// NewStore creates an object store that is implemented on top of a
// storage backend that is only capable of storing objects in a flat
// namespace (e.g., a key-value store).
//
// As flat storage backends do not provide facilities for checking that
// all transitive children of a node are present, this backend
// compensates for it by handing out timestamp based leases. The base
// storage backend returns a "safe since" timestamp for each object,
// meaning that the object is guaranteed to be present as long as the
// watermark of the cluster does not exceed it. The lease of a parent
// object is the minimum of its own timestamp and that of its children.
//
// Leases of children are compared against the cutoffs returned by
// getLeaseCutoffs. Leases below the completeness cutoff need to be
// renewed before the object is reported as being complete. Leases below
// the renewal cutoff are only reported as being due for renewal, unless
// the caller requests that leases are renewed.
func NewStore(
	base object.Store[object.FlatReference, time.Time],
	clock clock.Clock,
	getLeaseCutoffs func() object.LeaseCutoffs,
	leasesMap LeasesMap,
) object.Store[object.LocalReference, Lease] {
	return &store{
		base:            base,
		clock:           clock,
		getLeaseCutoffs: getLeaseCutoffs,
		leasesMap:       leasesMap,
	}
}

func (s *store) DownloadObject(ctx context.Context, reference object.LocalReference) (*object.Contents, error) {
	flatContents, err := s.base.DownloadObject(ctx, reference.Flatten())
	if err != nil {
		return nil, err
	}
	contents, err := flatContents.Unflatten(reference.GetLocalReference())
	if err != nil {
		return nil, util.StatusWrap(err, "Unflatten object contents")
	}
	return contents, nil
}

func (s *store) UploadObject(ctx context.Context, reference object.LocalReference, contents *object.Contents, childrenLeases []Lease, wantContentsIfIncomplete, renewLeases bool) (object.UploadObjectResult[Lease], error) {
	leaseNow := Lease(s.clock.Now().UnixNano())

	// Upload a flattened version of the object to the backing store.
	var flatContents *object.Contents
	if contents != nil {
		flatContents = contents.FlattenContents()
	}
	result, err := s.base.UploadObject(ctx, reference.Flatten(), flatContents, nil, false, renewLeases)
	if err != nil {
		return nil, err
	}

	switch resultType := result.(type) {
	case object.UploadObjectComplete[time.Time]:
		degree := reference.GetDegree()
		if degree > 0 && contents == nil {
			// The object has outgoing references. Make sure
			// we have access to them if the caller did not
			// provide the object contents explicitly.
			contents, err = s.DownloadObject(ctx, reference)
			if err != nil {
				if status.Code(err) == codes.NotFound {
					return nil, status.Error(codes.Internal, "Backend reported that the object does not exist, even though uploading it reported it as being complete")
				}
				return nil, err
			}
		}

		// Obtain the cutoffs after uploading the object, as
		// that may take long. Leases should not be checked
		// against an old watermark.
		leaseCutoffs := s.getLeaseCutoffs()
		lease := NewLeaseFromTime(resultType.Lease)
		if degree > 0 {
			// Leases below the watermark are expired.
			// Leases close to the watermark are reported
			// as being incomplete, so that they get renewed
			// before they expire. If the caller is in the
			// process of renewing leases, also do this for
			// ones that are further away.
			//
			// Lease renewing involves calling UploadObject()
			// without children leases first, followed by
			// another one where any expired leases are updated.
			//
			// Because there is some time between these calls
			// and we don't want to tell the caller that one or
			// more children leases have expired, be less strict
			// during the second call.
			leaseExpirationCutoff := NewLeaseFromTime(leaseCutoffs.Watermark)
			leaseIncompleteCutoff := leaseExpirationCutoff
			if len(childrenLeases) == 0 {
				if renewLeases {
					leaseIncompleteCutoff = NewLeaseFromTime(leaseCutoffs.Renewal)
				} else {
					leaseIncompleteCutoff = NewLeaseFromTime(leaseCutoffs.Completeness)
				}
			}

			// Writes of objects provide leases of all
			// children, of which some are typically new.
			// Insert these into the cache directly. Other
			// calls provide few leases, which are often
			// already stored, as children are shared by
			// many parents. Look these up under a read
			// lock, so that these calls don't exclude each
			// other, and only insert the ones that are
			// newer.
			putDirectly := flatContents != nil && len(childrenLeases) > 0
			locker := s.lock.RLocker()
			if putDirectly {
				locker = &s.lock
			}
			wantOutgoingReferencesLeases := make([]int, 0, degree)
			var newerChildrenLeases []int
			locker.Lock()
			for i := 0; i < degree; i++ {
				childReference := contents.GetOutgoingReference(i)
				var childLease Lease
				if len(childrenLeases) > 0 {
					childLease = min(childrenLeases[i], leaseNow)
				}
				if putDirectly && childLease >= leaseExpirationCutoff {
					if err := s.leasesMap.Put(childReference, childLease, leaseExpirationCutoff); err != nil {
						locker.Unlock()
						return nil, util.StatusWrapf(err, "Failed to update lease for reference %#v", childReference.String())
					}
				} else {
					storedChildLease, err := s.leasesMap.Get(childReference, leaseExpirationCutoff)
					if err != nil {
						if status.Code(err) != codes.NotFound {
							locker.Unlock()
							return nil, util.StatusWrapf(err, "Failed to obtain lease for reference %#v", childReference.String())
						}
						storedChildLease = 0
					}
					if childLease > storedChildLease && childLease >= leaseExpirationCutoff {
						newerChildrenLeases = append(newerChildrenLeases, i)
					} else {
						childLease = storedChildLease
					}
				}

				if childLease < leaseIncompleteCutoff {
					wantOutgoingReferencesLeases = append(wantOutgoingReferencesLeases, i)
				} else if lease > childLease {
					// The parent is only present as
					// long as all of its children are.
					lease = childLease
				}
			}
			locker.Unlock()

			// Other calls may have inserted newer leases
			// since they were looked up. Put() retains
			// those.
			if len(newerChildrenLeases) > 0 {
				s.lock.Lock()
				for _, i := range newerChildrenLeases {
					childReference := contents.GetOutgoingReference(i)
					if err := s.leasesMap.Put(childReference, min(childrenLeases[i], leaseNow), leaseExpirationCutoff); err != nil {
						s.lock.Unlock()
						return nil, util.StatusWrapf(err, "Failed to update lease for reference %#v", childReference.String())
					}
				}
				s.lock.Unlock()
			}

			if len(wantOutgoingReferencesLeases) > 0 {
				result := object.UploadObjectIncomplete[Lease]{
					WantOutgoingReferencesLeases: wantOutgoingReferencesLeases,
				}
				if wantContentsIfIncomplete {
					result.Contents = contents
				}
				return result, nil
			}
		}

		return object.UploadObjectComplete[Lease]{
			Lease:      lease,
			RenewalDue: lease < NewLeaseFromTime(leaseCutoffs.Renewal),
		}, nil
	case object.UploadObjectMissing[time.Time]:
		return object.UploadObjectMissing[Lease]{}, nil
	default:
		panic("unknown upload object result type")
	}
}
