package local

import (
	"context"
	"encoding/binary"
	"sync"
	"time"

	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Store of objects that is backed by locally connected disks. In
// addition to providing the regular object store operations, it is
// capable of reporting its watermark: the point in time at or after
// which all data written to the store is still present.
//
// Leases returned by UploadObject() are expressed as points in time.
// The object is guaranteed to be present as long as the watermark does
// not exceed the lease. UploadObject() does not report whether leases
// are due for renewal. Callers can determine this by comparing leases
// against GetLeaseCutoffs().
type Store interface {
	object.Store[object.FlatReference, time.Time]

	// GetLeaseCutoffs returns the watermark of the store, and the
	// point in time below which leases should be renewed
	// proactively. See EpochList.GetLeaseCutoffs().
	GetLeaseCutoffs() object.LeaseCutoffs

	// GetLeaseTrackingStatistics returns properties of the data
	// stored that are relevant to the renewal of leases.
	GetLeaseTrackingStatistics() LeaseTrackingStatistics

	// GetIncarnation returns the incarnation of the store, and the
	// last incarnations hash that was persisted alongside it. See
	// EpochList.GetIncarnation().
	GetIncarnation() (incarnation, lastIncarnationsHash []byte)

	// InvalidateLeases raises the watermark to the current time,
	// thereby invalidating the leases of all objects stored. This is
	// used by storage shards when the incarnations hash provided by
	// storage frontends changes, as objects referenced by existing
	// leases may then no longer be present on the storage shards to
	// which they are assigned.
	InvalidateLeases()
}

// refreshCause indicates why an object that is present in the store
// needs to be refreshed by rewriting it.
type refreshCause int

const (
	refreshCauseNone refreshCause = iota
	refreshCausePosition
	refreshCauseLeaseExpired
	refreshCauseLeaseDue
)

var (
	storePrometheusMetrics sync.Once

	// The values of the "cause" label of writes, indexed by
	// refreshCause. Objects that don't need to be refreshed are
	// only written if they are absent.
	storeWriteCauses = [...]string{
		refreshCauseNone:         "new",
		refreshCausePosition:     "refresh_position",
		refreshCauseLeaseExpired: "refresh_lease_expired",
		refreshCauseLeaseDue:     "refresh_lease_due",
	}

	storeWritesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "local_store_writes_total",
			Help:      "Number of objects written to the local object store, labeled with the operation that wrote it (\"download\", \"upload\", or \"renew\" for uploads that request leases to be renewed), and whether the object was absent (\"new\") or needed to be refreshed due to its position in the ring buffer (\"refresh_position\"), its lease being below the watermark (\"refresh_lease_expired\"), or its lease being close to the watermark, or at least below the renewal cutoff if the operation is \"renew\" (\"refresh_lease_due\"). Objects needing to be refreshed both due to their position and their lease are counted as \"refresh_position\". Writes are counted once the contents of the object are written, even if indexing the object fails afterwards.",
		},
		[]string{"operation", "cause"},
	)
	storeWrittenBytesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "local_store_written_bytes_total",
			Help:      "Number of bytes of objects written to the local object store, labeled in the same way as bonanza_object_local_store_writes_total.",
		},
		[]string{"operation", "cause"},
	)
	storeRedundantWritesSkippedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "object",
			Name:      "local_store_redundant_writes_skipped_total",
			Help:      "Number of times an object was going to be written to the local object store, but was found to be present and not in need of a refresh after acquiring the write lock, for example because another client wrote it in the meantime.",
		},
		[]string{"operation"},
	)
)

// storeOperationMetrics contains the Prometheus metrics of the writes
// performed by one of the operations of the store.
type storeOperationMetrics struct {
	writesTotal                 [len(storeWriteCauses)]prometheus.Counter
	writtenBytesTotal           [len(storeWriteCauses)]prometheus.Counter
	redundantWritesSkippedTotal prometheus.Counter
}

func newStoreOperationMetrics(operation string) storeOperationMetrics {
	m := storeOperationMetrics{
		redundantWritesSkippedTotal: storeRedundantWritesSkippedTotal.WithLabelValues(operation),
	}
	for cause, label := range storeWriteCauses {
		m.writesTotal[cause] = storeWritesTotal.WithLabelValues(operation, label)
		m.writtenBytesTotal[cause] = storeWrittenBytesTotal.WithLabelValues(operation, label)
	}
	return m
}

// storeOperation contains the properties of an operation of the store
// that affect how it writes objects.
type storeOperation struct {
	// The cutoffs below which the operation refreshes leases.
	getLeaseCutoffs func() object.LeaseCutoffs

	metrics storeOperationMetrics
}

type store struct {
	currentRegionSizeBytes uint64
	newRegionSizeBytes     uint64
	getLeaseCutoffs        func() object.LeaseCutoffs
	leaseRefreshBudget     LeaseRefreshBudget
	downloadOperation      storeOperation
	uploadOperation        storeOperation
	renewOperation         storeOperation

	lock                 *sync.RWMutex
	referenceLocationMap ReferenceLocationMap
	locationBlobMap      LocationBlobMap
	epochList            EpochList

	writeLocks [1 << 8]sync.Mutex
}

// NewStore creates an object store that uses locally connected disks as
// its backing store.
//
// Objects whose lease is below the completeness cutoff returned by
// getLeaseCutoffs are rewritten when UploadObject() is called, or if
// renewLeases is set, those whose lease is below the renewal cutoff.
// This ensures that the leases returned by UploadObject() remain valid
// for a sufficient amount of time.
//
// If renewLeases is set, the rate at which objects are rewritten is
// limited by leaseRefreshBudget. This includes objects that are at risk
// of being overwritten, as those tend to be the ones whose leases are
// due for renewal.
func NewStore(
	lock *sync.RWMutex,
	referenceLocationMap ReferenceLocationMap,
	locationBlobMap LocationBlobMap,
	epochList EpochList,
	currentRegionSizeBytes uint64,
	newRegionSizeBytes uint64,
	getLeaseCutoffs func() object.LeaseCutoffs,
	leaseRefreshBudget LeaseRefreshBudget,
) Store {
	storePrometheusMetrics.Do(func() {
		prometheus.MustRegister(storeWritesTotal)
		prometheus.MustRegister(storeWrittenBytesTotal)
		prometheus.MustRegister(storeRedundantWritesSkippedTotal)
	})

	return &store{
		lock:                 lock,
		referenceLocationMap: referenceLocationMap,
		locationBlobMap:      locationBlobMap,
		epochList:            epochList,

		currentRegionSizeBytes: currentRegionSizeBytes,
		newRegionSizeBytes:     newRegionSizeBytes,
		getLeaseCutoffs:        getLeaseCutoffs,
		leaseRefreshBudget:     leaseRefreshBudget,
		downloadOperation: storeOperation{
			// Leases are only handed out by
			// UploadObject(). Don't let reads pay for
			// renewing them.
			getLeaseCutoffs: func() object.LeaseCutoffs { return object.LeaseCutoffs{} },
			metrics:         newStoreOperationMetrics("download"),
		},
		uploadOperation: storeOperation{
			// Callers wait for uploads to complete. Leave
			// renewal of leases that are merely due to
			// calls that request it.
			getLeaseCutoffs: func() object.LeaseCutoffs {
				leaseCutoffs := getLeaseCutoffs()
				leaseCutoffs.Renewal = leaseCutoffs.Completeness
				return leaseCutoffs
			},
			metrics: newStoreOperationMetrics("upload"),
		},
		renewOperation: storeOperation{
			getLeaseCutoffs: getLeaseCutoffs,
			metrics:         newStoreOperationMetrics("renew"),
		},
	}
}

// getObjectLocation returns the location of an object, whether an
// operation needs to refresh it, and its lease.
func (s *store) getObjectLocation(reference object.FlatReference, operation *storeOperation) (uint64, refreshCause, time.Time, error) {
	s.lock.RLock()
	location, err := s.referenceLocationMap.Get(reference, s.epochList)
	var safeSince time.Time
	if err == nil {
		safeSince = s.epochList.GetSafeSince(location)
	}
	s.lock.RUnlock()
	if err != nil {
		return 0, refreshCauseNone, time.Time{}, err
	}

	// Determine whether the object needs to be refreshed based on
	// its position within the ring buffer. Each object has a
	// deterministic refresh threshold within the current region,
	// derived from the object's reference. This spreads refresh
	// operations evenly across all objects.
	distanceFromMaximum := int64(s.locationBlobMap.GetNextPutLocation() - location)

	// Compute a deterministic threshold for this object within the
	// current region. Objects whose distance from maximum goes
	// above (newRegionSizeBytes + threshold) need to be refreshed.
	// XOR with location ensures the threshold changes each time the
	// object is relocated, preventing the same objects from always
	// being refreshed earlier than others.
	threshold := (location ^ binary.LittleEndian.Uint64(reference.GetRawFlatReference())) % s.currentRegionSizeBytes
	if distanceFromMaximum > int64(s.newRegionSizeBytes+threshold) {
		return location, refreshCausePosition, safeSince, nil
	}

	// Also refresh the object if its lease is too low. Without
	// this, leases of objects could not be renewed.
	leaseCutoffs := operation.getLeaseCutoffs()
	if safeSince.Before(leaseCutoffs.Watermark) {
		return location, refreshCauseLeaseExpired, safeSince, nil
	}
	if safeSince.Before(leaseCutoffs.Renewal) {
		return location, refreshCauseLeaseDue, safeSince, nil
	}
	return location, refreshCauseNone, safeSince, nil
}

func (s *store) readObjectAtLocation(reference object.FlatReference, location uint64) (*object.Contents, error) {
	sizeBytes := reference.GetSizeBytes()
	data, err := s.locationBlobMap.Get(location, sizeBytes)
	if err != nil {
		return nil, err
	}

	contents, err := object.NewContentsFromFullData(reference.GetLocalReference(), data)
	if err != nil {
		// The data we read from disk was corrupted. This can
		// happen due to misconfiguration (e.g., pointing
		// multiple storage backends to the same block device)
		// or actual data loss. It can also happen under normal
		// operation if the object was positioned right after
		// the write cursor, and additional objects were
		// uploaded while the object was being read. This causes
		// the object to be overwritten.
		//
		// Report the object as being absent. Also discard all
		// data up to and including this object, as we can no
		// longer trust that data.
		s.lock.Lock()
		s.epochList.DiscardUpToLocation(location + uint64(sizeBytes))
		s.lock.Unlock()
		return nil, status.Error(codes.NotFound, "Object was assumed to exist, but its contents were invalid")
	}
	return contents, nil
}

// getWriteLock returns the lock that must be held while writing an
// object, to ensure that no data is written redundantly. Let the first
// byte of the reference determine which lock to acquire, so that we can
// still write objects in parallel.
func (s *store) getWriteLock(reference object.FlatReference) *sync.Mutex {
	return &s.writeLocks[reference.GetRawFlatReference()[0]]
}

// maybeWriteObject writes an object to storage, if and only if it does
// not exist or needs to be refreshed. This filters out redundant object
// uploads or refreshes, which may occur if multiple clients interact
// with the same object.
//
// In addition to the lease of the object, it returns the reason the
// object was refreshed, if any.
func (s *store) maybeWriteObject(reference object.FlatReference, contents *object.Contents, operation *storeOperation) (time.Time, refreshCause, error) {
	writeLock := s.getWriteLock(reference)
	writeLock.Lock()
	defer writeLock.Unlock()
	return s.maybeWriteObjectLocked(reference, contents, operation)
}

func (s *store) maybeWriteObjectLocked(reference object.FlatReference, contents *object.Contents, operation *storeOperation) (time.Time, refreshCause, error) {
	// Check whether the object exists or needs to be refreshed.
	// Determine the cause of the write while holding the lock, as
	// the state observed by the caller may be outdated.
	_, cause, currentSafeSince, err := s.getObjectLocation(reference, operation)
	if err != nil {
		if status.Code(err) != codes.NotFound {
			return time.Time{}, refreshCauseNone, err
		}
	} else if cause == refreshCauseNone {
		operation.metrics.redundantWritesSkippedTotal.Inc()
		return currentSafeSince, refreshCauseNone, nil
	}

	// Object does not exist. Allocate space for storing the object
	// and write its contents to disk.
	data := contents.GetFullData()
	location, err := s.locationBlobMap.Put(data)
	if err != nil {
		return time.Time{}, refreshCauseNone, err
	}
	operation.metrics.writesTotal[cause].Inc()
	operation.metrics.writtenBytesTotal[cause].Add(float64(len(data)))

	// Ensure that the object doesn't get a lease that needs to be
	// renewed right away. Obtain the cutoffs before locking, as
	// computing them may call into this store.
	minimumSafeSince := s.getLeaseCutoffs().Renewal

	s.lock.Lock()
	var safeSince time.Time
	err = s.epochList.FinalizeWriteUpToLocation(location+uint64(len(data)), minimumSafeSince)
	if err == nil {
		err = s.referenceLocationMap.Put(reference, location, s.epochList)
		if err == nil {
			safeSince = s.epochList.GetSafeSince(location)
		} else {
			// The reference-location map may have
			// displaced an existing entry before failing,
			// meaning an object of which we don't know the
			// location may no longer be accessible. Its
			// lease may have been handed out, so invalidate
			// all leases.
			s.epochList.InvalidateLeases()
		}
	}
	s.lock.Unlock()
	return safeSince, cause, err
}

func (s *store) DownloadObject(ctx context.Context, reference object.FlatReference) (*object.Contents, error) {
	location, cause, _, err := s.getObjectLocation(reference, &s.downloadOperation)
	if err != nil {
		return nil, err
	}
	contents, err := s.readObjectAtLocation(reference, location)
	if err != nil {
		return nil, err
	}
	if cause != refreshCauseNone {
		// Refreshing can be done by any subsequent download of
		// the object. Don't let reads wait for writes of other
		// objects to complete.
		if writeLock := s.getWriteLock(reference); writeLock.TryLock() {
			defer writeLock.Unlock()
			if _, _, err := s.maybeWriteObjectLocked(reference, contents, &s.downloadOperation); err != nil {
				return nil, err
			}
		}
	}
	return contents, nil
}

func (s *store) UploadObject(ctx context.Context, reference object.FlatReference, contents *object.Contents, childrenLeases []time.Time, wantContentsIfIncomplete, renewLeases bool) (object.UploadObjectResult[time.Time], error) {
	operation := &s.uploadOperation
	if renewLeases {
		operation = &s.renewOperation
	}
	refreshed := refreshCauseNone
	location, cause, safeSince, err := s.getObjectLocation(reference, operation)
	if renewLeases && err == nil && cause != refreshCauseNone {
		// Wait for budget before reading the object and
		// acquiring the write lock, so that waiting does not
		// block other operations.
		if err := s.leaseRefreshBudget.Acquire(ctx, reference.GetSizeBytes()); err != nil {
			return nil, util.StatusWrap(err, "Failed to acquire budget for refreshing object")
		}
		defer func() {
			if refreshed == refreshCauseNone {
				s.leaseRefreshBudget.Release(reference.GetSizeBytes())
			}
		}()

		// The object may have been refreshed by another caller
		// or have been overwritten in the meantime.
		location, cause, safeSince, err = s.getObjectLocation(reference, operation)
	}
	if err != nil {
		if status.Code(err) != codes.NotFound {
			return nil, err
		}

		if contents == nil {
			return object.UploadObjectMissing[time.Time]{}, nil
		}
		safeSince, refreshed, err = s.maybeWriteObject(reference, contents, operation)
		if err != nil {
			return nil, err
		}
	} else if cause != refreshCauseNone {
		if contents == nil {
			contents, err = s.readObjectAtLocation(reference, location)
			if err != nil {
				if status.Code(err) != codes.NotFound {
					return nil, err
				}
				return object.UploadObjectMissing[time.Time]{}, nil
			}
		}
		safeSince, refreshed, err = s.maybeWriteObject(reference, contents, operation)
		if err != nil {
			return nil, err
		}
	}
	return object.UploadObjectComplete[time.Time]{
		Lease: safeSince,
	}, nil
}

func (s *store) GetIncarnation() ([]byte, []byte) {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.epochList.GetIncarnation()
}

func (s *store) InvalidateLeases() {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.epochList.InvalidateLeases()
}

func (s *store) GetLeaseCutoffs() object.LeaseCutoffs {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.epochList.GetLeaseCutoffs()
}

func (s *store) GetLeaseTrackingStatistics() LeaseTrackingStatistics {
	// Obtain the cutoffs before locking, as computing them may call
	// into this store.
	leaseCutoffs := s.getLeaseCutoffs()

	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.epochList.GetLeaseTrackingStatistics(leaseCutoffs)
}
