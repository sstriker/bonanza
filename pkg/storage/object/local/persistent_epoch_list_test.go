package local_test

import (
	"testing"
	"time"

	pb "bonanza.build/pkg/proto/storage/object/local"
	"bonanza.build/pkg/storage/object/local"

	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/types/known/timestamppb"

	"go.uber.org/mock/gomock"
)

func TestPersistentEpochListLeaseTracking(t *testing.T) {
	t0 := time.Unix(1700000000, 0).UTC()
	t1 := t0.Add(100 * time.Second)

	// Persistent state of a store containing 1000 bytes of data,
	// written by a previous incarnation that had lease tracking
	// enabled. Lease tracking state is only present if the previous
	// incarnation shut down cleanly.
	newPersistentState := func(cleanShutdown bool) *pb.PersistentState {
		persistentState := pb.PersistentState_builder{
			MinimumEpochId:  1,
			MinimumLocation: 0,
			Epochs: []*pb.EpochState{
				pb.EpochState_builder{HashSeed: 123, LocationIncrease: 1000}.Build(),
			},
		}.Build()
		if cleanShutdown {
			persistentState.SetLeaseTracking(pb.LeaseTrackingState_builder{
				LocationTimeline: []*pb.LocationTimelineEntry{
					pb.LocationTimelineEntry_builder{Location: 0, Time: timestamppb.New(t0)}.Build(),
					pb.LocationTimelineEntry_builder{Location: 500, Time: timestamppb.New(t0.Add(10 * time.Second))}.Build(),
				},
				Watermark:            timestamppb.New(t0.Add(5 * time.Second)),
				Incarnation:          []byte("incarnation"),
				LastIncarnationsHash: []byte("hash"),
			}.Build())
		}
		return persistentState
	}
	newLeaseTracking := func(ctrl *gomock.Controller, now time.Time) *local.LeaseTrackingConfiguration {
		clock := NewMockClock(ctrl)
		clock.EXPECT().Now().Return(now).AnyTimes()
		return &local.LeaseTrackingConfiguration{
			Clock: clock,
			GetLastIncarnationsHash: func() []byte {
				return []byte("newHash")
			},
		}
	}

	t.Run("Disabled", func(t *testing.T) {
		// If lease tracking is disabled (e.g., because the
		// store is used as a cache), no leases are handed out,
		// and no state for computing them is persisted. State
		// left behind by a previous incarnation is discarded.
		el := local.NewPersistentEpochList(10000, random.NewFastSingleThreadedGenerator(), nil, newPersistentState(true))
		require.NoError(t, el.FinalizeWriteUpToLocation(1100))
		el.DiscardLocation(600)

		require.Equal(t, time.Time{}, el.GetSafeSince(600))
		require.Equal(t, time.Time{}, el.GetWatermark())
		require.Nil(t, el.GetPersistentState().GetLeaseTracking())
		incarnation, lastIncarnationsHash := el.GetIncarnation()
		require.Nil(t, incarnation)
		require.Nil(t, lastIncarnationsHash)
	})

	t.Run("CleanShutdown", func(t *testing.T) {
		// After a clean shutdown, leases handed out by the
		// previous incarnation remain valid. The incarnation
		// and the last incarnations hash should be preserved.
		ctrl := gomock.NewController(t)
		el := local.NewPersistentEpochList(10000, random.NewFastSingleThreadedGenerator(), newLeaseTracking(ctrl, t1), newPersistentState(true))

		require.Equal(t, t0.Add(10*time.Second), el.GetSafeSince(600))
		require.Equal(t, t0.Add(5*time.Second), el.GetWatermark())
		incarnation, lastIncarnationsHash := el.GetIncarnation()
		require.Equal(t, []byte("incarnation"), incarnation)
		require.Equal(t, []byte("hash"), lastIncarnationsHash)
	})

	t.Run("UncleanShutdown", func(t *testing.T) {
		// After an unclean shutdown, or if lease tracking was
		// previously disabled, data written after the
		// persistent state was written may have been lost, even
		// though leases for it were handed out. The watermark
		// must be raised to the current time, and existing
		// objects should be reported as having no lease, so
		// that they get rewritten.
		ctrl := gomock.NewController(t)
		el := local.NewPersistentEpochList(10000, random.NewFastSingleThreadedGenerator(), newLeaseTracking(ctrl, t1), newPersistentState(false))

		require.Equal(t, time.Time{}, el.GetSafeSince(600))
		require.Equal(t, t1, el.GetWatermark())

		// A new incarnation should be generated, so that other
		// storage servers can detect that this storage server
		// may have lost data.
		incarnation, lastIncarnationsHash := el.GetIncarnation()
		require.Len(t, incarnation, 16)
		require.Nil(t, lastIncarnationsHash)

		// Data written from now on gets a lease.
		require.NoError(t, el.FinalizeWriteUpToLocation(1100))
		require.Equal(t, t1, el.GetSafeSince(1000))
	})

	t.Run("InvalidateLeases", func(t *testing.T) {
		// Invalidating leases should raise the watermark to the
		// current time. This should be retained as part of the
		// persistent state written upon clean shutdown.
		ctrl := gomock.NewController(t)
		el := local.NewPersistentEpochList(10000, random.NewFastSingleThreadedGenerator(), newLeaseTracking(ctrl, t1), newPersistentState(true))
		require.Equal(t, t0.Add(5*time.Second), el.GetWatermark())

		el.InvalidateLeases()
		require.Equal(t, t1, el.GetWatermark())

		el.NotifySyncStarting(true)
		el.NotifySyncCompleted()
		require.Equal(t, timestamppb.New(t1), el.GetPersistentState().GetLeaseTracking().GetWatermark())
	})

	t.Run("PersistLeaseTrackingState", func(t *testing.T) {
		// Lease tracking state should only be persisted as
		// part of a clean shutdown, as it becomes invalid as
		// soon as data is written after it.
		ctrl := gomock.NewController(t)
		el := local.NewPersistentEpochList(10000, random.NewFastSingleThreadedGenerator(), newLeaseTracking(ctrl, t1), newPersistentState(true))
		el.NotifySyncStarting(false)
		el.NotifySyncCompleted()
		require.Nil(t, el.GetPersistentState().GetLeaseTracking())

		el.NotifySyncStarting(true)
		el.NotifySyncCompleted()
		leaseTracking := el.GetPersistentState().GetLeaseTracking()
		require.NotNil(t, leaseTracking)
		require.Equal(t, timestamppb.New(t0.Add(5*time.Second)), leaseTracking.GetWatermark())
		require.Equal(t, []byte("incarnation"), leaseTracking.GetIncarnation())
		require.Equal(t, []byte("newHash"), leaseTracking.GetLastIncarnationsHash())
	})
}

func TestPersistentEpochListOutOfOrderWrites(t *testing.T) {
	// Writes to the location-blob map may complete out of order.
	// Object A is allocated at [0, 100) and object B at [100, 200),
	// but B completes first. A synchronization starts and completes
	// before A completes.
	el := local.NewPersistentEpochList(10000, random.NewFastSingleThreadedGenerator(), nil, &pb.PersistentState{})
	require.NoError(t, el.FinalizeWriteUpToLocation(200))
	_, epochIDB := el.GetCurrentEpochState()
	el.NotifySyncStarting(false)
	el.NotifySyncCompleted()

	// A's data is not guaranteed to be covered by the
	// synchronization. It should therefore be placed in a new
	// epoch, which is only persisted after the next
	// synchronization. This used to cause GetCurrentEpochState()
	// to panic.
	require.NoError(t, el.FinalizeWriteUpToLocation(100))
	epochStateA, epochIDA := el.GetCurrentEpochState()
	require.Equal(t, epochIDB+1, epochIDA)
	require.True(t, epochStateA.IsValidLocation(0, 100))
	require.Len(t, el.GetPersistentState().GetEpochs(), 1)

	el.NotifySyncStarting(false)
	el.NotifySyncCompleted()
	epochs := el.GetPersistentState().GetEpochs()
	require.Len(t, epochs, 2)
	require.Equal(t, uint64(200), epochs[0].GetLocationIncrease())
	require.Equal(t, uint64(0), epochs[1].GetLocationIncrease())

	// Reloading the persistent state should allow entries
	// belonging to either epoch to be interpreted.
	el = local.NewPersistentEpochList(10000, random.NewFastSingleThreadedGenerator(), nil, el.GetPersistentState())
	_, ok := el.GetEpochStateForEpochID(epochIDB)
	require.True(t, ok)
	epochStateA, ok = el.GetEpochStateForEpochID(epochIDA)
	require.True(t, ok)
	require.True(t, epochStateA.IsValidLocation(0, 100))
}

func TestPersistentEpochListDiscardAllEpochs(t *testing.T) {
	// Regression test: if DiscardUpToLocation() discards all
	// epochs (e.g., because a corrupted object was detected by a
	// concurrent read), pruneStaleEpochs() used to index past the
	// end of the list of epochs, causing a panic.
	el := local.NewPersistentEpochList(
		/* maximumLocationSpan = */ 1000,
		random.NewFastSingleThreadedGenerator(),
		/* leaseTracking = */ nil,
		pb.PersistentState_builder{
			MinimumEpochId:  1,
			MinimumLocation: 0,
		}.Build(),
	)

	// Write an object covering locations [0, 100).
	require.NoError(t, el.FinalizeWriteUpToLocation(100))
	_, epochID1 := el.GetCurrentEpochState()

	// Detect corruption of an object covering locations [100,
	// 500), discarding all epochs.
	el.DiscardUpToLocation(500)

	// Finalizing a write that ended before the discarded location
	// must leave the EpochList with a usable current epoch.
	require.NoError(t, el.FinalizeWriteUpToLocation(200))
	epochState, epochID2 := el.GetCurrentEpochState()
	require.NotEqual(t, epochID1, epochID2)
	require.Equal(t, uint64(500), epochState.MinimumLocation)
	require.Equal(t, uint64(500), epochState.MaximumLocation)
}

func TestPersistentEpochListLeasesAfterWatermarkRaise(t *testing.T) {
	// Storage shards invalidate their leases at slightly different
	// points in time when the incarnations hash changes. The
	// latest of these becomes the watermark of the cluster, which
	// storage frontends forward to all shards. Data written by a
	// shard after it learns of a watermark must get a lease at or
	// above it, even if the shard recorded a timeline entry right
	// before it learned of it. Otherwise, such data is considered
	// stale immediately, causing it (and every tag or parent
	// object referring to it) to be renewed on next use.
	ctrl := gomock.NewController(t)
	t0 := time.Unix(1700000000, 0).UTC()
	now := t0.Add(100 * time.Second)
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
	var clusterWatermark time.Time
	el := local.NewPersistentEpochList(
		10000,
		random.NewFastSingleThreadedGenerator(),
		&local.LeaseTrackingConfiguration{
			Clock: clock,
			GetClusterWatermark: func() time.Time {
				return clusterWatermark
			},
		},
		pb.PersistentState_builder{
			MinimumEpochId:  1,
			MinimumLocation: 0,
			Epochs: []*pb.EpochState{
				pb.EpochState_builder{HashSeed: 123, LocationIncrease: 1000}.Build(),
			},
			LeaseTracking: pb.LeaseTrackingState_builder{
				LocationTimeline: []*pb.LocationTimelineEntry{
					pb.LocationTimelineEntry_builder{Location: 0, Time: timestamppb.New(t0)}.Build(),
					pb.LocationTimelineEntry_builder{Location: 500, Time: timestamppb.New(t0.Add(10 * time.Second))}.Build(),
				},
				Incarnation: []byte("incarnation"),
			}.Build(),
		}.Build(),
	)
	getLeaseValidity := func(location uint64) time.Duration {
		watermark := el.GetWatermark()
		if watermark.Before(clusterWatermark) {
			watermark = clusterWatermark
		}
		return el.GetSafeSince(location).Sub(watermark)
	}

	// The shard observes a new incarnations hash some time after
	// starting up, causing it to invalidate all leases. The first
	// object written afterwards must get a valid lease, even though
	// the timeline entry recorded at startup has the same location.
	now = now.Add(10 * time.Second)
	tA := now
	el.InvalidateLeases()
	require.Equal(t, tA, el.GetWatermark())
	require.NoError(t, el.FinalizeWriteUpToLocation(1100))
	require.GreaterOrEqual(t, getLeaseValidity(1000), time.Duration(0))

	// The shard writes another object shortly after.
	now = tA.Add(3 * time.Millisecond)
	require.NoError(t, el.FinalizeWriteUpToLocation(1200))
	require.GreaterOrEqual(t, getLeaseValidity(1100), time.Duration(0))

	// Another shard invalidated its leases slightly later, which
	// is forwarded to this shard as the watermark of the cluster.
	// Objects written before this shard learned of it can't have
	// valid leases, as it would require predicting the future.
	clusterWatermark = tA.Add(5 * time.Millisecond)
	now = tA.Add(6 * time.Millisecond)
	require.Less(t, getLeaseValidity(1100), time.Duration(0))

	// Objects written from now on must have valid leases, even
	// though less than a second has passed since the last entry of
	// the timeline was recorded.
	require.NoError(t, el.FinalizeWriteUpToLocation(1300))
	require.GreaterOrEqual(t, getLeaseValidity(1200), time.Duration(0))
	now = tA.Add(7 * time.Millisecond)
	require.NoError(t, el.FinalizeWriteUpToLocation(1400))
	require.GreaterOrEqual(t, getLeaseValidity(1300), time.Duration(0))

	// The same should hold if the watermark of the cluster is
	// raised again, as different shards may be polled by storage
	// frontends at different points in time.
	clusterWatermark = tA.Add(8 * time.Millisecond)
	now = tA.Add(9 * time.Millisecond)
	require.NoError(t, el.FinalizeWriteUpToLocation(1500))
	require.GreaterOrEqual(t, getLeaseValidity(1400), time.Duration(0))
	now = tA.Add(10 * time.Millisecond)
	require.NoError(t, el.FinalizeWriteUpToLocation(1600))
	require.GreaterOrEqual(t, getLeaseValidity(1500), time.Duration(0))

	// This should not cause entries to be added to the timeline for
	// every write. The entry that was added in response to the
	// first raise of the watermark of the cluster should have been
	// replaced by the one added in response to the second raise.
	el.NotifySyncStarting(true)
	el.NotifySyncCompleted()
	require.Equal(t, []*pb.LocationTimelineEntry{
		pb.LocationTimelineEntry_builder{Location: 0, Time: timestamppb.New(t0)}.Build(),
		pb.LocationTimelineEntry_builder{Location: 500, Time: timestamppb.New(t0.Add(10 * time.Second))}.Build(),
		pb.LocationTimelineEntry_builder{Location: 1000, Time: timestamppb.New(tA)}.Build(),
		pb.LocationTimelineEntry_builder{Location: 1400, Time: timestamppb.New(tA.Add(9 * time.Millisecond))}.Build(),
	}, el.GetPersistentState().GetLeaseTracking().GetLocationTimeline())
}

func TestPersistentEpochListLeasesAfterDelayedClusterWatermark(t *testing.T) {
	// Shard A invalidates its leases, and continuously writes data
	// afterwards. Shard B invalidates its leases 5 ms later, which
	// raises the watermark of the cluster. Storage frontends only
	// forward this watermark to shard A two seconds later. Only the
	// data that shard A wrote before shard B invalidated its leases
	// (plus a small margin) may have a lease below the watermark of
	// the cluster.
	ctrl := gomock.NewController(t)
	now := time.Unix(1700000000, 0).UTC()
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
	var clusterWatermark time.Time
	el := local.NewPersistentEpochList(
		1<<30,
		random.NewFastSingleThreadedGenerator(),
		&local.LeaseTrackingConfiguration{
			Clock: clock,
			GetClusterWatermark: func() time.Time {
				return clusterWatermark
			},
		},
		nil,
	)

	now = now.Add(30 * time.Second)
	tA := now
	el.InvalidateLeases()

	type writtenObject struct {
		location  uint64
		writtenAt time.Time
	}
	var objects []writtenObject
	location := uint64(0)
	write := func() {
		objects = append(objects, writtenObject{location: location, writtenAt: now})
		location += 100
		require.NoError(t, el.FinalizeWriteUpToLocation(location))
	}
	for ; now.Before(tA.Add(2 * time.Second)); now = now.Add(time.Millisecond) {
		write()
	}
	w := tA.Add(5 * time.Millisecond)
	clusterWatermark = w
	for ; now.Before(tA.Add(3 * time.Second)); now = now.Add(time.Millisecond) {
		write()
	}

	stale := 0
	for _, object := range objects {
		// Leases may never exceed the time at which the data
		// was written.
		require.False(t, el.GetSafeSince(object.location).After(object.writtenAt), "Object written at %s has lease %s, which is later", object.writtenAt, el.GetSafeSince(object.location))
		if el.GetSafeSince(object.location).Before(w) {
			require.True(t, object.writtenAt.Before(w.Add(10*time.Millisecond)), "Object written at %s has lease %s, which is below watermark %s", object.writtenAt, el.GetSafeSince(object.location), w)
			stale++
		}
	}
	require.LessOrEqual(t, stale, 15)
}
