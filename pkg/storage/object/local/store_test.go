package local_test

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	object_local "bonanza.build/pkg/storage/object/local"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// getZeroLeaseCutoffs returns lease cutoffs that prevent leases from
// being renewed.
func getZeroLeaseCutoffs() object.LeaseCutoffs {
	return object.LeaseCutoffs{}
}

// newTestStore creates a store with real in-memory implementations for testing.
func newTestStore(t *testing.T, bufferSize, currentRegionSizeBytes, newRegionSizeBytes uint64, leaseTrackingClock clock.Clock, getLeaseCutoffs func() object.LeaseCutoffs, leaseRefreshBudget object_local.LeaseRefreshBudget) (object_local.Store, object_local.EpochList) {
	var lock sync.RWMutex
	randomNumberGenerator := random.NewFastSingleThreadedGenerator()
	epochList := object_local.NewVolatileEpochList(bufferSize, randomNumberGenerator, &object_local.LeaseTrackingConfiguration{
		Clock: leaseTrackingClock,
	})

	recordArray := object_local.NewInMemoryReferenceLocationRecordArray(1024)
	referenceLocationMap := lossymap.NewHashMap(
		recordArray,
		func(k *lossymap.RecordKey[object.FlatReference]) uint64 {
			// FNV-1a hash.
			h := uint64(0)
			for _, c := range k.Key.GetRawFlatReference() {
				h ^= uint64(c)
				h *= 1099511628211
			}
			return h
		},
		1024,
		func(a, b *uint64) int { return cmp.Compare(*a, *b) },
		16,
		64,
		"test",
	)

	locationBlobMap := object_local.NewInMemoryLocationBlobMap(int(bufferSize))

	store := object_local.NewStore(
		&lock,
		referenceLocationMap,
		locationBlobMap,
		epochList,
		currentRegionSizeBytes,
		newRegionSizeBytes,
		getLeaseCutoffs,
		leaseRefreshBudget,
	)

	return store, epochList
}

func TestStoreRefreshObjectInOldRegion(t *testing.T) {
	// This test verifies that objects in the "old" region get refreshed
	// (copied to the end of the buffer) when accessed, preventing them
	// from being overwritten by the write cursor.
	store, epochList := newTestStore(
		t,
		/* bufferSizeBytes = */ 1000,
		/* currentRegionSize = */ 300,
		/* newRegionSizeBytes = */ 200,
		clock.SystemClock,
		getZeroLeaseCutoffs,
		object_local.UnlimitedLeaseRefreshBudget,
	)
	ctx := context.Background()

	// SHA256("Hello") = 185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969
	exampleData := []byte("Hello")
	ref := object.MustNewSHA256V1FlatReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(len(exampleData)))
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, exampleData)

	// Upload the object. It starts at location 0.
	_, err := store.UploadObject(ctx, ref, contents, nil, false, false)
	require.NoError(t, err)

	state, _ := epochList.GetCurrentEpochState()
	require.Equal(t, uint64(0), state.MinimumLocation)

	// Fill the buffer to push MinimumLocation forward, moving our
	// object into the "old" region.
	filler := make([]byte, 800)
	for i := range filler {
		filler[i] = byte(i)
	}
	fillerRef := object.MustNewSHA256V1FlatReference("cd2eb0837c9b4c962c22d2ff8b5441b7b45805887f051d39bf133b583baf6860", uint32(len(filler)))
	fillerContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, filler)

	_, err = store.UploadObject(ctx, fillerRef, fillerContents, nil, false, false)
	require.NoError(t, err)

	// Download triggers refresh for objects in the "old" region.
	downloadedContents, err := store.DownloadObject(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, exampleData, downloadedContents.GetFullData())

	// After more writes, the object should still be accessible because
	// it was refreshed to a new location.
	_, err = store.UploadObject(ctx, fillerRef, fillerContents, nil, false, false)
	require.NoError(t, err)

	downloadedContents, err = store.DownloadObject(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, exampleData, downloadedContents.GetFullData())
}

func TestStoreRenewLease(t *testing.T) {
	// Objects that are rewritten because their lease is below the
	// renewal cutoff must get a lease that is not below it, even if
	// little data has been written since the lease of the object
	// was handed out. This happens if the watermark of the cluster
	// is raised by other storage shards.
	ctrl := gomock.NewController(t)
	t0 := time.Unix(1700000000, 0).UTC()
	now := t0
	mockClock := NewMockClock(ctrl)
	mockClock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
	var leaseCutoffs object.LeaseCutoffs
	store, _ := newTestStore(
		t,
		/* bufferSizeBytes = */ 512000,
		/* currentRegionSize = */ 100000,
		/* newRegionSizeBytes = */ 400000,
		mockClock,
		func() object.LeaseCutoffs { return leaseCutoffs },
		object_local.UnlimitedLeaseRefreshBudget,
	)
	ctx := context.Background()

	exampleData := []byte("Hello")
	ref := object.MustNewSHA256V1FlatReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(len(exampleData)))
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, exampleData)

	result, err := store.UploadObject(ctx, ref, contents, nil, false, false)
	require.NoError(t, err)
	require.Equal(t, object.UploadObjectComplete[time.Time]{Lease: t0}, result)

	// If the lease is only below the renewal cutoff, uploading the
	// object again does not cause it to be rewritten.
	now = t0.Add(20 * time.Second)
	leaseCutoffs.Renewal = t0.Add(10 * time.Second)
	result, err = store.UploadObject(ctx, ref, contents, nil, false, false)
	require.NoError(t, err)
	require.Equal(t, object.UploadObjectComplete[time.Time]{Lease: t0}, result)

	// This is done when requesting that leases are renewed. As the
	// existing lease is below the renewal cutoff, the object gets a
	// lease based on the current time.
	result, err = store.UploadObject(ctx, ref, contents, nil, false, true)
	require.NoError(t, err)
	require.Equal(t, object.UploadObjectComplete[time.Time]{Lease: now}, result)
}

func TestStoreDownloadDoesNotWaitForWrites(t *testing.T) {
	// Obtaining the cutoffs is the last thing that is done before a
	// write is finalized. Use this to keep a write in progress.
	var beforeFinalize func()
	store, _ := newTestStore(
		t,
		/* bufferSizeBytes = */ 1000,
		/* currentRegionSize = */ 300,
		/* newRegionSizeBytes = */ 200,
		clock.SystemClock,
		func() object.LeaseCutoffs {
			beforeFinalize()
			return object.LeaseCutoffs{}
		},
		object_local.UnlimitedLeaseRefreshBudget,
	)
	ctx := context.Background()

	// Store an object, and move it into the old region.
	beforeFinalize = func() {}
	exampleData := []byte("Hello")
	ref := object.MustNewSHA256V1FlatReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(len(exampleData)))
	_, err := store.UploadObject(ctx, ref, object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, exampleData), nil, false, false)
	require.NoError(t, err)
	fillerContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, make([]byte, 800))
	_, err = store.UploadObject(ctx, fillerContents.GetLocalReference().Flatten(), fillerContents, nil, false, false)
	require.NoError(t, err)

	// While the object is being refreshed, it can still be
	// downloaded. This should not cause it to be written again.
	finalizing, finalize := make(chan struct{}), make(chan struct{})
	beforeFinalize = func() {
		close(finalizing)
		<-finalize
	}
	requireStoreMetricDeltas(t, map[string]float64{
		"bonanza_object_local_store_writes_total cause=refresh_position operation=upload":        1,
		"bonanza_object_local_store_written_bytes_total cause=refresh_position operation=upload": 5,
	}, func() {
		uploadErr := make(chan error, 1)
		go func() {
			_, err := store.UploadObject(ctx, ref, nil, nil, false, false)
			uploadErr <- err
		}()
		<-finalizing

		downloadedContents, err := store.DownloadObject(ctx, ref)
		require.NoError(t, err)
		require.Equal(t, exampleData, downloadedContents.GetFullData())

		close(finalize)
		require.NoError(t, <-uploadErr)
	})
}

// failingReferenceLocationMap is a reference-location map for which
// all objects are absent, and for which inserting entries fails.
type failingReferenceLocationMap struct{}

func (failingReferenceLocationMap) Get(key object.FlatReference, resolver object_local.EpochIDResolver) (uint64, error) {
	return 0, status.Error(codes.NotFound, "Object not found")
}

func (failingReferenceLocationMap) Put(key object.FlatReference, value uint64, resolver object_local.EpochIDResolver) error {
	return status.Error(codes.Internal, "Disk on fire")
}

func TestStoreReferenceLocationMapPutFailure(t *testing.T) {
	// If inserting an entry into the reference-location map fails,
	// it may have displaced an existing entry, meaning an object
	// for which a lease was handed out may no longer be
	// accessible. As it is unknown which object this is, the
	// leases of all objects must be invalidated.
	var lock sync.RWMutex
	epochList := object_local.NewVolatileEpochList(1000, random.NewFastSingleThreadedGenerator(), &object_local.LeaseTrackingConfiguration{
		Clock: clock.SystemClock,
	})
	store := object_local.NewStore(
		&lock,
		failingReferenceLocationMap{},
		object_local.NewInMemoryLocationBlobMap(1000),
		epochList,
		/* currentRegionSizeBytes = */ 300,
		/* newRegionSizeBytes = */ 200,
		getZeroLeaseCutoffs,
		object_local.UnlimitedLeaseRefreshBudget,
	)

	exampleData := []byte("Hello")
	ref := object.MustNewSHA256V1FlatReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(len(exampleData)))
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, exampleData)

	before := time.Now()
	_, err := store.UploadObject(context.Background(), ref, contents, nil, false, false)
	testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Disk on fire"), err)
	require.False(t, epochList.GetLeaseCutoffs().Watermark.Before(before))
}

// getStoreMetricValues returns the values of all metrics of the local
// object store, keyed by name and labels.
func getStoreMetricValues(t *testing.T) map[string]float64 {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	values := map[string]float64{}
	for _, metricFamily := range metricFamilies {
		if !strings.HasPrefix(metricFamily.GetName(), "bonanza_object_local_store_") {
			continue
		}
		for _, metric := range metricFamily.GetMetric() {
			key := metricFamily.GetName()
			for _, label := range metric.GetLabel() {
				key += fmt.Sprintf(" %s=%s", label.GetName(), label.GetValue())
			}
			values[key] = metric.GetCounter().GetValue()
		}
	}
	return values
}

// requireStoreMetricDeltas runs a function, and checks by how much the
// metrics of the local object store changed.
func requireStoreMetricDeltas(t *testing.T, expectedDeltas map[string]float64, f func()) {
	before := getStoreMetricValues(t)
	f()
	deltas := map[string]float64{}
	for key, value := range getStoreMetricValues(t) {
		if delta := value - before[key]; delta != 0 {
			deltas[key] = delta
		}
	}
	require.Equal(t, expectedDeltas, deltas)
}

func TestStoreWriteMetrics(t *testing.T) {
	// Successive calls to getLeaseCutoffs return the values in this
	// list. The last value is returned repeatedly.
	var leaseCutoffsValues []object.LeaseCutoffs
	store, _ := newTestStore(
		t,
		/* bufferSizeBytes = */ 1000,
		/* currentRegionSize = */ 300,
		/* newRegionSizeBytes = */ 200,
		clock.SystemClock,
		func() object.LeaseCutoffs {
			v := leaseCutoffsValues[0]
			if len(leaseCutoffsValues) > 1 {
				leaseCutoffsValues = leaseCutoffsValues[1:]
			}
			return v
		},
		object_local.UnlimitedLeaseRefreshBudget,
	)
	ctx := context.Background()
	allDue := object.LeaseCutoffs{Renewal: time.Now().Add(time.Hour)}
	allIncomplete := object.LeaseCutoffs{Completeness: allDue.Renewal, Renewal: allDue.Renewal}
	allExpired := object.LeaseCutoffs{}.RaiseTo(allDue.Renewal)

	exampleData := []byte("Hello")
	ref := object.MustNewSHA256V1FlatReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(len(exampleData)))
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, exampleData)

	t.Run("New", func(t *testing.T) {
		leaseCutoffsValues = []object.LeaseCutoffs{{}}
		requireStoreMetricDeltas(t, map[string]float64{
			"bonanza_object_local_store_writes_total cause=new operation=upload":        1,
			"bonanza_object_local_store_written_bytes_total cause=new operation=upload": 5,
		}, func() {
			_, err := store.UploadObject(ctx, ref, contents, nil, false, false)
			require.NoError(t, err)
		})
	})

	t.Run("Present", func(t *testing.T) {
		// Objects that are present and don't need to be
		// refreshed are not written.
		requireStoreMetricDeltas(t, map[string]float64{}, func() {
			_, err := store.UploadObject(ctx, ref, contents, nil, false, false)
			require.NoError(t, err)
			_, err = store.DownloadObject(ctx, ref)
			require.NoError(t, err)
		})
	})

	t.Run("RenewalNotRequested", func(t *testing.T) {
		// Objects whose lease is merely due for renewal are not
		// written if this was not requested.
		leaseCutoffsValues = []object.LeaseCutoffs{allDue}
		requireStoreMetricDeltas(t, map[string]float64{}, func() {
			_, err := store.UploadObject(ctx, ref, nil, nil, false, false)
			require.NoError(t, err)
		})
	})

	for _, tc := range []struct {
		cause        string
		operation    string
		leaseCutoffs object.LeaseCutoffs
	}{
		{"refresh_lease_due", "renew", allDue},
		{"refresh_lease_due", "upload", allIncomplete},
		{"refresh_lease_expired", "renew", allExpired},
		{"refresh_lease_expired", "upload", allExpired},
	} {
		t.Run(tc.cause+"_"+tc.operation, func(t *testing.T) {
			leaseCutoffsValues = []object.LeaseCutoffs{tc.leaseCutoffs}
			requireStoreMetricDeltas(t, map[string]float64{
				"bonanza_object_local_store_writes_total cause=" + tc.cause + " operation=" + tc.operation:        1,
				"bonanza_object_local_store_written_bytes_total cause=" + tc.cause + " operation=" + tc.operation: 5,
			}, func() {
				_, err := store.UploadObject(ctx, ref, nil, nil, false, tc.operation == "renew")
				require.NoError(t, err)
			})
		})
	}

	t.Run("DownloadDoesNotRenewLease", func(t *testing.T) {
		// Reads must not cause objects to be written for the
		// sole purpose of renewing their lease.
		leaseCutoffsValues = []object.LeaseCutoffs{allExpired}
		requireStoreMetricDeltas(t, map[string]float64{}, func() {
			downloadedContents, err := store.DownloadObject(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, exampleData, downloadedContents.GetFullData())
		})
	})

	t.Run("RedundantWriteSkipped", func(t *testing.T) {
		// If the object no longer needs to be refreshed after
		// acquiring the write lock, it is not written.
		leaseCutoffsValues = []object.LeaseCutoffs{allExpired, {}}
		requireStoreMetricDeltas(t, map[string]float64{
			"bonanza_object_local_store_redundant_writes_skipped_total operation=upload": 1,
		}, func() {
			_, err := store.UploadObject(ctx, ref, contents, nil, false, false)
			require.NoError(t, err)
		})
	})

	t.Run("RefreshPosition", func(t *testing.T) {
		// Move the object into the old region.
		filler := make([]byte, 800)
		for i := range filler {
			filler[i] = byte(i)
		}
		fillerRef := object.MustNewSHA256V1FlatReference("cd2eb0837c9b4c962c22d2ff8b5441b7b45805887f051d39bf133b583baf6860", uint32(len(filler)))
		fillerContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, filler)
		leaseCutoffsValues = []object.LeaseCutoffs{{}}
		_, err := store.UploadObject(ctx, fillerRef, fillerContents, nil, false, false)
		require.NoError(t, err)

		// The lease of the object is too low as well, but its
		// position takes precedence.
		leaseCutoffsValues = []object.LeaseCutoffs{allExpired}
		requireStoreMetricDeltas(t, map[string]float64{
			"bonanza_object_local_store_writes_total cause=refresh_position operation=upload":        1,
			"bonanza_object_local_store_written_bytes_total cause=refresh_position operation=upload": 5,
		}, func() {
			_, err := store.UploadObject(ctx, ref, nil, nil, false, false)
			require.NoError(t, err)
		})
	})
}

func TestStoreLeaseRefreshBudget(t *testing.T) {
	ctrl := gomock.NewController(t)
	leaseRefreshBudget := NewMockLeaseRefreshBudget(ctrl)
	now := time.Unix(1000, 0)
	leaseTrackingClock := NewMockClock(ctrl)
	leaseTrackingClock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
	var leaseCutoffs object.LeaseCutoffs
	store, _ := newTestStore(
		t,
		/* bufferSizeBytes = */ 1000,
		/* currentRegionSize = */ 300,
		/* newRegionSizeBytes = */ 200,
		leaseTrackingClock,
		func() object.LeaseCutoffs { return leaseCutoffs },
		leaseRefreshBudget,
	)
	ctx := context.Background()

	exampleData := []byte("Hello")
	ref := object.MustNewSHA256V1FlatReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(len(exampleData)))
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, exampleData)

	// Writing new objects, or uploading ones that don't need to be
	// refreshed does not require any budget.
	for i := 0; i < 2; i++ {
		_, err := store.UploadObject(ctx, ref, contents, nil, false, false)
		require.NoError(t, err)
	}

	farFuture := now.Add(time.Hour)
	allDue := object.LeaseCutoffs{Renewal: farFuture}
	allExpired := object.LeaseCutoffs{}.RaiseTo(farFuture)

	t.Run("Used", func(t *testing.T) {
		// Clients wait for leases that prevent objects from being
		// complete. Only renewing them proactively requires
		// budget.
		leaseCutoffs = allExpired
		_, err := store.UploadObject(ctx, ref, nil, nil, false, false)
		require.NoError(t, err)

		leaseCutoffs = allDue
		leaseRefreshBudget.EXPECT().Acquire(ctx, 5)
		_, err = store.UploadObject(ctx, ref, nil, nil, false, true)
		require.NoError(t, err)
	})

	filler := make([]byte, 800)
	for i := range filler {
		filler[i] = byte(i + 1)
	}
	fillerHash := sha256.Sum256(filler)
	fillerRef := object.MustNewSHA256V1FlatReference(hex.EncodeToString(fillerHash[:]), uint32(len(filler)))
	fillerContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, filler)
	uploadFiller := func() {
		_, err := store.UploadObject(ctx, fillerRef, fillerContents, nil, false, false)
		require.NoError(t, err)
	}

	t.Run("Position", func(t *testing.T) {
		// Objects that are refreshed due to their position also
		// require budget, even if their lease isn't due.
		leaseCutoffs = object.LeaseCutoffs{}
		uploadFiller()
		leaseRefreshBudget.EXPECT().Acquire(ctx, 5)
		requireStoreMetricDeltas(t, map[string]float64{
			"bonanza_object_local_store_writes_total cause=refresh_position operation=renew":        1,
			"bonanza_object_local_store_written_bytes_total cause=refresh_position operation=renew": 5,
		}, func() {
			_, err := store.UploadObject(ctx, ref, nil, nil, false, true)
			require.NoError(t, err)
		})
	})

	t.Run("Failure", func(t *testing.T) {
		leaseCutoffs = allDue
		leaseRefreshBudget.EXPECT().Acquire(ctx, 5).
			Return(status.Error(codes.Canceled, "Request canceled"))
		_, err := store.UploadObject(ctx, ref, nil, nil, false, true)
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "Failed to acquire budget for refreshing object: Request canceled"), err)
	})

	t.Run("RefreshedWhileWaiting", func(t *testing.T) {
		// If another caller refreshes the object in the
		// meantime, nothing should be written, and the budget
		// should be returned.
		now = now.Add(time.Minute)
		leaseCutoffs = object.LeaseCutoffs{}.RaiseTo(now)
		gomock.InOrder(
			leaseRefreshBudget.EXPECT().Acquire(ctx, 5).
				Do(func(context.Context, int) {
					_, err := store.UploadObject(ctx, ref, nil, nil, false, false)
					require.NoError(t, err)
				}),
			leaseRefreshBudget.EXPECT().Release(5),
		)
		requireStoreMetricDeltas(t, map[string]float64{
			"bonanza_object_local_store_writes_total cause=refresh_lease_expired operation=upload":        1,
			"bonanza_object_local_store_written_bytes_total cause=refresh_lease_expired operation=upload": 5,
		}, func() {
			result, err := store.UploadObject(ctx, ref, nil, nil, false, true)
			require.NoError(t, err)
			require.IsType(t, object.UploadObjectComplete[time.Time]{}, result)
		})
	})

	t.Run("OverwrittenWhileWaiting", func(t *testing.T) {
		leaseCutoffs = allDue
		gomock.InOrder(
			leaseRefreshBudget.EXPECT().Acquire(ctx, 5).
				Do(func(context.Context, int) {
					uploadFiller()
					uploadFiller()
				}),
			leaseRefreshBudget.EXPECT().Release(5),
		)
		result, err := store.UploadObject(ctx, ref, nil, nil, false, true)
		require.NoError(t, err)
		require.Equal(t, object.UploadObjectMissing[time.Time]{}, result)
	})
}
