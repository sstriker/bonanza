package evaluation_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newImpureTestHarness creates a harness for testing builds that
// evaluate keys of a function that is not pure. Keys starting at
// cacheTestSourceKeyBase are not pure, and are part of the bottom tier
// of the frontier. Keys starting at cacheTestNeverCachedKeyBase are
// never cached.
func newImpureTestHarness(storage *cacheTestStorage, now time.Time) *cacheTestHarness {
	h := newCacheTestHarnessWithStorage(storage)
	h.clock.now = now
	h.frontier = util.Must(model_evaluation.NewFrontier([]model_evaluation.FrontierTier{{
		Name:     "source",
		KeyTypes: []string{"google.protobuf.DoubleValue"},
	}}))
	h.neverCached = util.Must(model_evaluation.NewNeverCachedKeyTypes([]string{"google.protobuf.BytesValue"}, h.frontier))
	h.impureKeyTypes = []string{"google.protobuf.DoubleValue"}
	h.concurrentUploaders = 2
	// Harnesses share storage. Give each of them its own probe key,
	// so that it is evaluated in every build.
	h.probeName = fmt.Sprintf("probe-%d", impureTestHarnessCount.Add(1))
	return h
}

var impureTestHarnessCount atomic.Uint32

// Keys used by tests of keys of functions that are not pure.
const (
	// Key for which an override is provided.
	impureTestKeyX = 1
	// Key of a function that is not pure: it may return a
	// different value in every build that evaluates it.
	impureTestKeyK = cacheTestSourceKeyBase + 1
	// Pure key depending on K, which is cached.
	impureTestKeyJ = 10
	// Pure key depending on K, which is never cached. Builds that
	// look up the root key evaluate it, and thus obtain the value
	// of K.
	impureTestKeyL = cacheTestNeverCachedKeyBase + 1
	// Root key, depending on J and L. Its value encodes the values
	// of K that it observed through both of them.
	impureTestKeyRoot = 100
)

var impureTestOverrides = map[uint32]uint32{impureTestKeyX: 7}

// newImpureTestFunctions returns the functions of the keys used by
// tests of keys of functions that are not pure, where K evaluates to
// a given value.
func newImpureTestFunctions(valueOfK uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		impureTestKeyK: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			_, ok := get(impureTestKeyX)
			return valueOfK, ok
		},
		impureTestKeyJ: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			k, ok := get(impureTestKeyK)
			return 10 * k, ok
		},
		impureTestKeyL: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(impureTestKeyK)
		},
		impureTestKeyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			j, okJ := get(impureTestKeyJ)
			l, okL := get(impureTestKeyL)
			return 1000*j + l, okJ && okL
		},
	}
}

// impureTestRootValue returns the value of the root key if both J and
// L observed the same value of K.
func impureTestRootValue(k uint32) uint32 {
	return 1000*10*k + k
}

func TestRecursiveComputerImpureKeys(t *testing.T) {
	ctx := context.Background()
	storage := newCacheTestStorage()
	t0 := time.Unix(1700000000, 0)

	// Build 0 evaluates K to 1. Its writes of the values of K
	// arrive at storage late, e.g. due to latency of replication
	// between data centers. All other cache entries it writes
	// arrive immediately.
	h0 := newImpureTestHarness(storage, t0)
	h0.holdResultTags = true
	value, evaluations := h0.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)
	require.Equal(t, impureTestRootValue(1), value)
	require.Equal(t, 1, evaluations[impureTestKeyK])

	// Build 1 starts later. As the value of K written by build 0
	// has not arrived yet, it evaluates K again, yielding 2. Even
	// though cache entries derived from K = 1 are present, every
	// key in the build observes K = 2: J is not obtained from the
	// cache, as its cache entries are keyed by the value of K.
	h1 := newImpureTestHarness(storage, t0.Add(time.Minute))
	value, evaluations = h1.build(ctx, t, newImpureTestFunctions(2), impureTestOverrides, impureTestKeyRoot)
	require.Equal(t, impureTestRootValue(2), value)
	require.Equal(t, 1, evaluations[impureTestKeyK])
	require.Equal(t, 1, evaluations[impureTestKeyJ])

	// The value of K written by build 0 arrives. As it is older,
	// storage keeps it instead of the one written by build 1.
	h0.releaseResultTags()

	// Build 2 obtains K = 1 from the cache, and only obtains cache
	// entries derived from it. Nothing besides L, which is never
	// cached, needs to be evaluated.
	h2 := newImpureTestHarness(storage, t0.Add(2*time.Minute))
	value, evaluations = h2.build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyRoot)
	require.Equal(t, impureTestRootValue(1), value)
	require.Zero(t, evaluations[impureTestKeyK])
	require.Zero(t, evaluations[impureTestKeyJ])
	require.Zero(t, evaluations[impureTestKeyRoot])
	require.NotZero(t, evaluations[impureTestKeyL])
}

func TestRecursiveComputerSupersededRestarts(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1700000000, 0)

	t.Run("RestartOnLoss", func(t *testing.T) {
		// Build A evaluates K to 1, but its value of K arrives
		// late. Build B evaluates K to 2 in the meantime. When
		// it writes its value of K, storage reports that it
		// kept the older value written by build A. Build B is
		// restarted, and completes using K = 1. Only K needed to
		// be evaluated during the first attempt.
		storage := newCacheTestStorage()
		hA := newImpureTestHarness(storage, t0)
		hA.holdResultTags = true
		value, _ := hA.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(1), value)

		hB := newImpureTestHarness(storage, t0.Add(time.Minute))
		hB.concurrentUploaders = 0
		hB.inspect = func(*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			hA.releaseResultTags()
		}
		lostBefore := model_evaluation.ImpureResultVerificationsForTesting("lost")
		value, evaluations := hB.build(ctx, t, newImpureTestFunctions(2), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(1), value)
		require.Equal(t, uint32(1), hB.restarts)
		require.Equal(t, 1, evaluations[impureTestKeyK])
		// Before restarting, the values of K that build B wrote
		// were verified and found to be superseded.
		require.Greater(t, model_evaluation.ImpureResultVerificationsForTesting("lost"), lostBefore)
	})

	t.Run("NoRestartForSameValue", func(t *testing.T) {
		// If build B obtains the same value as build A, storage
		// keeps a value having the same reference. Build B is
		// not superseded.
		storage := newCacheTestStorage()
		hA := newImpureTestHarness(storage, t0)
		hA.holdResultTags = true
		hA.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)

		hB := newImpureTestHarness(storage, t0.Add(time.Minute))
		hB.concurrentUploaders = 0
		hB.inspect = func(*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			hA.releaseResultTags()
		}
		value, evaluations := hB.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(1), value)
		require.Zero(t, hB.restarts)
		require.Equal(t, 1, evaluations[impureTestKeyK])
	})

	t.Run("RepeatedLosses", func(t *testing.T) {
		// Build B is superseded by build A. After the value of
		// build A is evicted, its restarted evaluation evaluates
		// K once more, and is superseded by build C, whose value
		// is even older. After restarting once more, it completes
		// using K = 3. No value is older, so restarting ends.
		storage := newCacheTestStorage()
		hA := newImpureTestHarness(storage, t0)
		hA.holdResultTags = true
		hA.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)
		hC := newImpureTestHarness(storage, t0.Add(-time.Minute))
		hC.holdResultTags = true
		hC.build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyRoot)

		hB := newImpureTestHarness(storage, t0.Add(time.Minute))
		hB.concurrentUploaders = 0
		hB.beforeAttempt = func(attempt int) {
			if attempt == 2 {
				storage.evictResultTags()
			}
		}
		attempts := 0
		hB.inspect = func(*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			attempts++
			switch attempts {
			case 1:
				hA.releaseResultTags()
			case 2:
				hC.releaseResultTags()
			}
		}
		value, evaluations := hB.build(ctx, t, newImpureTestFunctions(2), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(3), value)
		require.Equal(t, uint32(2), hB.restarts)
		require.Equal(t, 3, attempts)
		require.Equal(t, 2, evaluations[impureTestKeyK])
	})

	t.Run("DisplacedAfterCompletion", func(t *testing.T) {
		// A value that is displaced after the evaluation wrote
		// it, but before the evaluation completes, does not
		// cause a restart, as no work remains to be saved. The
		// evaluation used K = 2 throughout. The next build
		// obtains K = 1.
		storage := newCacheTestStorage()
		hA := newImpureTestHarness(storage, t0)
		hA.holdResultTags = true
		hA.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)

		hB := newImpureTestHarness(storage, t0.Add(time.Minute))
		hB.concurrentUploaders = 0
		hB.afterUpload = func(*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			hA.releaseResultTags()
		}
		value, _ := hB.build(ctx, t, newImpureTestFunctions(2), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(2), value)
		require.Zero(t, hB.restarts)

		h := newImpureTestHarness(storage, t0.Add(2*time.Minute))
		value, evaluations := h.build(ctx, t, newImpureTestFunctions(3), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(1), value)
		require.Zero(t, evaluations[impureTestKeyK])
	})

	t.Run("EntryOfAnotherKind", func(t *testing.T) {
		// If storage keeps an entry of another kind that was
		// written without an epoch, results can't replace it.
		// As it doesn't provide another value of the key, the
		// evaluation is not superseded.
		storage := newCacheTestStorage()
		hA := newImpureTestHarness(storage, t0)
		hA.build(ctx, t, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)
		for keyHash := range storage.resultTimestamps {
			require.NoError(t, storage.UpdateTag(ctx, keyHash, cacheTestKeyReference(0)))
		}

		hB := newImpureTestHarness(storage, t0.Add(time.Minute))
		value, evaluations := hB.build(ctx, t, newImpureTestFunctions(2), impureTestOverrides, impureTestKeyRoot)
		require.Equal(t, impureTestRootValue(2), value)
		require.Zero(t, hB.restarts)
		require.Equal(t, 1, evaluations[impureTestKeyK])
	})

	t.Run("MaximumRestartsExceeded", func(t *testing.T) {
		// Restarting terminates, as evaluations are only
		// superseded by older values. If storage nevertheless
		// keeps reporting that values were superseded, the
		// evaluation fails.
		previous := model_evaluation.SetMaximumSupersededRestartsForTesting(3)
		defer model_evaluation.SetMaximumSupersededRestartsForTesting(previous)

		storage := newCacheTestStorage()
		h := newImpureTestHarness(storage, t0)
		h.reportResultTagsSuperseded = true
		h.beforeAttempt = func(int) {
			// Let every attempt evaluate and write K.
			storage.evictResultTags()
		}
		_, _, err := h.tryBuild(ctx, newImpureTestFunctions(1), impureTestOverrides, impureTestKeyRoot)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Evaluation was superseded by values written by other builds 4 times, which should not happen, as values only supersede ones that are newer"), err)
	})
}
