package leaserenewing_test

import (
	"context"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	"bonanza.build/pkg/storage/tag/leaserenewing"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.uber.org/mock/gomock"
)

// getBackgroundRenewerQueueMetrics returns the number of tags that are
// queued, the time at which the oldest one was enqueued, and the number
// of tags that were dropped.
func getBackgroundRenewerQueueMetrics(t *testing.T) (queued, oldestQueuedTimestamp, dropped float64) {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, metricFamily := range metricFamilies {
		switch metricFamily.GetName() {
		case "bonanza_tag_background_lease_renewer_queued_tags":
			queued = metricFamily.GetMetric()[0].GetGauge().GetValue()
		case "bonanza_tag_background_lease_renewer_oldest_queued_timestamp_seconds":
			oldestQueuedTimestamp = metricFamily.GetMetric()[0].GetGauge().GetValue()
		case "bonanza_tag_background_lease_renewer_dropped_tags_total":
			dropped = metricFamily.GetMetric()[0].GetCounter().GetValue()
		}
	}
	return queued, oldestQueuedTimestamp, dropped
}

func TestBackgroundRenewer(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	tagStore := NewMockTagStore(ctrl)
	objectUploader := NewMockObjectUploader(ctrl)
	now := time.Unix(1000, 0)
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
	errorLogger := NewMockErrorLogger(ctrl)
	renewer := leaserenewing.NewBackgroundRenewer[object.Namespace, object.GlobalReference, any](
		tagStore,
		leaserenewing.NewGraphRenewer[object.GlobalReference, any](
			objectUploader,
			semaphore.NewWeighted(1),
			object.NewLimit(&object_pb.Limit{}),
			/* renewLeases = */ true,
		),
		clock,
		errorLogger,
		/* maximumTagsCount = */ 2,
		/* retryInterval = */ time.Minute,
	)

	namespace := util.Must(object.NewNamespace(object_pb.Namespace_builder{
		InstanceName:    "hello/world",
		ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
	}.Build()))
	key1 := tag.Key{Hash: [...]byte{1, 31: 0}}
	key2 := tag.Key{Hash: [...]byte{2, 31: 0}}
	key3 := tag.Key{Hash: [...]byte{3, 31: 0}}
	reference1 := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
	reference2 := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000002", 100, 0, 0, 0)
	signedValue1 := tag.SignedValue{Value: tag.Value{Reference: reference1, Timestamp: time.Unix(900, 0)}}
	signedValue2 := tag.SignedValue{Value: tag.Value{Reference: reference2, Timestamp: time.Unix(901, 0)}}

	expectRenewal := func(reference object.LocalReference, result object.UploadObjectResult[any], err error) *gomock.Call {
		// Leases that are due for renewal should be renewed,
		// even if they are still valid.
		return objectUploader.EXPECT().
			UploadObject(gomock.Any(), namespace.WithLocalReference(reference), nil, nil, false /* renewLeases = */, true).
			Return(result, err)
	}
	complete := object.UploadObjectComplete[any]{Lease: "Lease"}

	_, _, droppedBefore := getBackgroundRenewerQueueMetrics(t)

	// Enqueueing the same tag repeatedly should only cause its
	// lease to be renewed once, using the most recent value.
	renewer.EnqueueLeaseRenewal(namespace, key1, signedValue1)
	now = time.Unix(1001, 0)
	renewer.EnqueueLeaseRenewal(namespace, key2, signedValue1)
	renewer.EnqueueLeaseRenewal(namespace, key1, signedValue2)
	renewer.EnqueueLeaseRenewal(namespace, key1, signedValue1)

	// Additional tags should be dropped if the queue is full.
	renewer.EnqueueLeaseRenewal(namespace, key3, signedValue1)
	queued, oldestQueuedTimestamp, dropped := getBackgroundRenewerQueueMetrics(t)
	require.Equal(t, 2.0, queued)
	require.Equal(t, 1000.0, oldestQueuedTimestamp)
	require.Equal(t, droppedBefore+1, dropped)

	// Tags should be processed in the order in which they were
	// enqueued. Failures should not prevent processing of others.
	gomock.InOrder(
		expectRenewal(reference2, complete, nil),
		tagStore.EXPECT().UpdateTag(ctx, namespace, key1, signedValue2, "Lease").Return(signedValue2, nil),
	)
	require.True(t, renewer.ProcessSingleTag(ctx))
	queued, oldestQueuedTimestamp, _ = getBackgroundRenewerQueueMetrics(t)
	require.Equal(t, 1.0, queued)
	require.Equal(t, 1001.0, oldestQueuedTimestamp)

	gomock.InOrder(
		expectRenewal(reference1, nil, status.Error(codes.Unavailable, "Server offline")),
		errorLogger.EXPECT().Log(testutil.EqPrefixedStatus(status.Error(codes.Unavailable, "Failed to renew lease of tag in the background: Failed to obtain lease for object with reference "))),
	)
	require.True(t, renewer.ProcessSingleTag(ctx))
	queued, oldestQueuedTimestamp, _ = getBackgroundRenewerQueueMetrics(t)
	require.Equal(t, 0.0, queued)
	require.Equal(t, 0.0, oldestQueuedTimestamp)

	// Tags that were processed recently should not be enqueued
	// again.
	now = now.Add(time.Minute - 1)
	renewer.EnqueueLeaseRenewal(namespace, key2, signedValue1)
	queued, _, _ = getBackgroundRenewerQueueMetrics(t)
	require.Equal(t, 0.0, queued)

	// They should not prevent other tags from being enqueued
	// either. If needed, the tag that was processed the longest
	// time ago is forgotten.
	renewer.EnqueueLeaseRenewal(namespace, key3, signedValue1)
	renewer.EnqueueLeaseRenewal(namespace, key2, signedValue1)
	queued, _, dropped = getBackgroundRenewerQueueMetrics(t)
	require.Equal(t, 1.0, queued)
	require.Equal(t, droppedBefore+1, dropped)

	// Once the interval has passed, they can be enqueued again.
	now = now.Add(1)
	renewer.EnqueueLeaseRenewal(namespace, key2, signedValue2)
	queued, _, _ = getBackgroundRenewerQueueMetrics(t)
	require.Equal(t, 2.0, queued)

	// If objects are absent, the tag must not be updated.
	expectRenewal(reference1, object.UploadObjectMissing[any]{}, nil)
	require.True(t, renewer.ProcessSingleTag(ctx))
	gomock.InOrder(
		expectRenewal(reference2, complete, nil),
		tagStore.EXPECT().UpdateTag(ctx, namespace, key2, signedValue2, "Lease").Return(signedValue2, nil),
	)
	require.True(t, renewer.ProcessSingleTag(ctx))

	// If a tag is updated, its new value should be processed without
	// waiting for the interval to pass. This also applies if the
	// update takes place while the previous value is being processed.
	signedValue3 := tag.SignedValue{Value: tag.Value{Reference: reference1, Timestamp: time.Unix(902, 0)}}
	signedValue4 := tag.SignedValue{Value: tag.Value{Reference: reference2, Timestamp: time.Unix(903, 0)}}
	renewer.EnqueueLeaseRenewal(namespace, key2, signedValue3)
	gomock.InOrder(
		expectRenewal(reference1, complete, nil),
		tagStore.EXPECT().UpdateTag(ctx, namespace, key2, signedValue3, "Lease").
			Do(func(context.Context, object.Namespace, tag.Key, tag.SignedValue, any) {
				renewer.EnqueueLeaseRenewal(namespace, key2, signedValue4)
			}).
			Return(signedValue3, nil),
		expectRenewal(reference2, complete, nil),
		tagStore.EXPECT().UpdateTag(ctx, namespace, key2, signedValue4, "Lease").Return(signedValue4, nil),
	)
	require.True(t, renewer.ProcessSingleTag(ctx))
	require.True(t, renewer.ProcessSingleTag(ctx))
	queued, _, _ = getBackgroundRenewerQueueMetrics(t)
	require.Equal(t, 0.0, queued)

	// Storage may keep a claim that was signed earlier. If that one
	// is observed while the one that was enqueued previously is
	// being processed, it should be processed afterwards.
	claim1, claim2 := signedValue1, signedValue2
	claim1.Value.KeepFirst = true
	claim2.Value.KeepFirst = true
	renewer.EnqueueLeaseRenewal(namespace, key3, claim2)
	gomock.InOrder(
		expectRenewal(reference2, complete, nil),
		tagStore.EXPECT().UpdateTag(ctx, namespace, key3, claim2, "Lease").
			Do(func(context.Context, object.Namespace, tag.Key, tag.SignedValue, any) {
				renewer.EnqueueLeaseRenewal(namespace, key3, claim1)
			}).
			Return(claim1, nil),
		expectRenewal(reference1, complete, nil),
		tagStore.EXPECT().UpdateTag(ctx, namespace, key3, claim1, "Lease").Return(claim1, nil),
	)
	require.True(t, renewer.ProcessSingleTag(ctx))
	require.True(t, renewer.ProcessSingleTag(ctx))
	queued, _, _ = getBackgroundRenewerQueueMetrics(t)
	require.Equal(t, 0.0, queued)

	// Processing should stop if the context is canceled.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	require.False(t, renewer.ProcessSingleTag(canceledCtx))
}
