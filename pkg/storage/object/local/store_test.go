package local_test

import (
	"cmp"
	"context"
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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newTestStore creates a store with real in-memory implementations for testing.
func newTestStore(t *testing.T, bufferSize, currentRegionSizeBytes, newRegionSizeBytes uint64, minimumSafeSince func() time.Time) (object_local.Store, object_local.EpochList) {
	var lock sync.RWMutex
	randomNumberGenerator := random.NewFastSingleThreadedGenerator()
	epochList := object_local.NewVolatileEpochList(bufferSize, randomNumberGenerator, &object_local.LeaseTrackingConfiguration{
		Clock: clock.SystemClock,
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
		minimumSafeSince,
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
		/* minimumSafeSince = */ nil,
	)
	ctx := context.Background()

	// SHA256("Hello") = 185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969
	exampleData := []byte("Hello")
	ref := object.MustNewSHA256V1FlatReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(len(exampleData)))
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, exampleData)

	// Upload the object. It starts at location 0.
	_, err := store.UploadObject(ctx, ref, contents, nil, false)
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

	_, err = store.UploadObject(ctx, fillerRef, fillerContents, nil, false)
	require.NoError(t, err)

	// Download triggers refresh for objects in the "old" region.
	downloadedContents, err := store.DownloadObject(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, exampleData, downloadedContents.GetFullData())

	// After more writes, the object should still be accessible because
	// it was refreshed to a new location.
	_, err = store.UploadObject(ctx, fillerRef, fillerContents, nil, false)
	require.NoError(t, err)

	downloadedContents, err = store.DownloadObject(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, exampleData, downloadedContents.GetFullData())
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
		/* minimumSafeSince = */ nil,
	)

	exampleData := []byte("Hello")
	ref := object.MustNewSHA256V1FlatReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(len(exampleData)))
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, exampleData)

	before := time.Now()
	_, err := store.UploadObject(context.Background(), ref, contents, nil, false)
	testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Disk on fire"), err)
	require.False(t, epochList.GetWatermark().Before(before))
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
	// Successive calls to minimumSafeSince return the values in
	// this list. The last value is returned repeatedly.
	var minimumSafeSinceValues []time.Time
	store, _ := newTestStore(
		t,
		/* bufferSizeBytes = */ 1000,
		/* currentRegionSize = */ 300,
		/* newRegionSizeBytes = */ 200,
		/* minimumSafeSince = */ func() time.Time {
			v := minimumSafeSinceValues[0]
			if len(minimumSafeSinceValues) > 1 {
				minimumSafeSinceValues = minimumSafeSinceValues[1:]
			}
			return v
		},
	)
	ctx := context.Background()
	future := time.Now().Add(time.Hour)

	exampleData := []byte("Hello")
	ref := object.MustNewSHA256V1FlatReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(len(exampleData)))
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, exampleData)

	t.Run("New", func(t *testing.T) {
		minimumSafeSinceValues = []time.Time{{}}
		requireStoreMetricDeltas(t, map[string]float64{
			"bonanza_object_local_store_writes_total cause=new operation=upload":        1,
			"bonanza_object_local_store_written_bytes_total cause=new operation=upload": 5,
		}, func() {
			_, err := store.UploadObject(ctx, ref, contents, nil, false)
			require.NoError(t, err)
		})
	})

	t.Run("Present", func(t *testing.T) {
		// Objects that are present and don't need to be
		// refreshed are not written.
		requireStoreMetricDeltas(t, map[string]float64{}, func() {
			_, err := store.UploadObject(ctx, ref, contents, nil, false)
			require.NoError(t, err)
			_, err = store.DownloadObject(ctx, ref)
			require.NoError(t, err)
		})
	})

	t.Run("RefreshLease", func(t *testing.T) {
		minimumSafeSinceValues = []time.Time{future}
		requireStoreMetricDeltas(t, map[string]float64{
			"bonanza_object_local_store_writes_total cause=refresh_lease operation=upload":        1,
			"bonanza_object_local_store_written_bytes_total cause=refresh_lease operation=upload": 5,
		}, func() {
			_, err := store.UploadObject(ctx, ref, nil, nil, false)
			require.NoError(t, err)
		})
	})

	t.Run("RedundantWriteSkipped", func(t *testing.T) {
		// If the object no longer needs to be refreshed after
		// acquiring the write lock, it is not written.
		minimumSafeSinceValues = []time.Time{future, {}}
		requireStoreMetricDeltas(t, map[string]float64{
			"bonanza_object_local_store_redundant_writes_skipped_total operation=upload": 1,
		}, func() {
			_, err := store.UploadObject(ctx, ref, contents, nil, false)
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
		minimumSafeSinceValues = []time.Time{{}}
		_, err := store.UploadObject(ctx, fillerRef, fillerContents, nil, false)
		require.NoError(t, err)

		// The lease of the object is too low as well, but its
		// position takes precedence.
		minimumSafeSinceValues = []time.Time{future}
		requireStoreMetricDeltas(t, map[string]float64{
			"bonanza_object_local_store_writes_total cause=refresh_position operation=download":        1,
			"bonanza_object_local_store_written_bytes_total cause=refresh_position operation=download": 5,
		}, func() {
			downloadedContents, err := store.DownloadObject(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, exampleData, downloadedContents.GetFullData())
		})
	})
}
