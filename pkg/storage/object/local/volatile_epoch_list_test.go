package local_test

import (
	"testing"
	"time"

	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/object/local"

	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestVolatileEpochListWatermarkLookahead(t *testing.T) {
	t0 := time.Unix(1700000000, 0).UTC()

	// Write 10 bytes per second for the given number of seconds.
	newEpochList := func(ctrl *gomock.Controller, maximumLocationSpan uint64, seconds int) local.EpochList {
		now := t0
		clock := NewMockClock(ctrl)
		clock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
		el := local.NewVolatileEpochList(maximumLocationSpan, random.NewFastSingleThreadedGenerator(), &local.LeaseTrackingConfiguration{
			Clock:                   clock,
			WatermarkLookahead:      time.Minute,
			LeaseRenewalFraction:    0.5,
			LeaseReadMarginFraction: 0.1,
		})
		for i := 1; i <= seconds; i++ {
			now = t0.Add(time.Duration(i) * time.Second)
			require.NoError(t, el.FinalizeWriteUpToLocation(uint64(10*i), time.Time{}))
		}
		return el
	}

	t.Run("FreeSpace", func(t *testing.T) {
		// 1200 of 10000 bytes used. The lookahead fits in the
		// free space, so nothing is about to be overwritten.
		ctrl := gomock.NewController(t)
		el := newEpochList(ctrl, 10000, 120)
		require.Equal(t, t0, el.GetLeaseCutoffs().Watermark)
		require.Equal(t, t0, el.GetSafeSince(0))

		// Even if another 5000 bytes are written on top of the
		// lookahead, nothing is overwritten. Leases don't need
		// to be renewed, regardless of how old they are.
		require.Equal(t, t0, el.GetLeaseCutoffs().Renewal)
	})

	t.Run("PartiallyFull", func(t *testing.T) {
		// 6000 of 10000 bytes used. Buckets are 19 bytes, so
		// the timeline has an entry for every 20 bytes. The
		// lookahead of 1240 bytes still fits, but writing
		// another 5000 bytes would overwrite data up to location
		// 2240, which was written at 225s. Leases of that data
		// need to be renewed.
		ctrl := gomock.NewController(t)
		el := newEpochList(ctrl, 10000, 600)
		require.Equal(t, object.LeaseCutoffs{
			Watermark:    t0,
			Completeness: t0,
			Renewal:      t0.Add(225 * time.Second),
		}, el.GetLeaseCutoffs())
		require.Equal(t, local.LeaseTrackingStatistics{
			MaximumLocation:            6000,
			ExpiredBytes:               0,
			RenewalDueBytes:            2240,
			TimelineEntries:            300,
			TimelineLargestBucketBytes: 20,
		}, el.GetLeaseTrackingStatistics(el.GetLeaseCutoffs()))
	})

	t.Run("Full", func(t *testing.T) {
		// 6000 bytes written into 5000 bytes of space, with a
		// lookahead of 1220 bytes. Data up to location 2220 is
		// about to be overwritten, which was written at 223s.
		//
		// Writing another 500 bytes overwrites data up to
		// location 2720, which was written at 273s. Writing
		// another 2500 bytes overwrites data up to location
		// 4720, which was written at 473s.
		ctrl := gomock.NewController(t)
		el := newEpochList(ctrl, 5000, 600)
		require.Equal(t, object.LeaseCutoffs{
			Watermark:    t0.Add(223 * time.Second),
			Completeness: t0.Add(273 * time.Second),
			Renewal:      t0.Add(473 * time.Second),
		}, el.GetLeaseCutoffs())

		// Data up to location 1000 has already been
		// overwritten.
		require.Equal(t, local.LeaseTrackingStatistics{
			MaximumLocation:            6000,
			ExpiredBytes:               1220,
			RenewalDueBytes:            3720,
			TimelineEntries:            500,
			TimelineLargestBucketBytes: 10,
		}, el.GetLeaseTrackingStatistics(el.GetLeaseCutoffs()))
	})
}
