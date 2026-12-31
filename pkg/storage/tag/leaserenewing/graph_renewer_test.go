package leaserenewing_test

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag/leaserenewing"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"

	"go.uber.org/mock/gomock"
)

func TestGraphRenewerRenewLeases(t *testing.T) {
	// If renewing leases is requested, this should apply to all
	// objects in the graph. Otherwise leases of children that remain
	// valid for some time would be left alone, causing the lease of
	// the root to remain due for renewal.
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	objectUploader := NewMockObjectUploader(ctrl)
	graphRenewer := leaserenewing.NewGraphRenewer[object.GlobalReference, any](
		objectUploader,
		semaphore.NewWeighted(1),
		object.NewLimit(object_pb.Limit_builder{
			Count:     2,
			SizeBytes: 100000,
		}.Build()),
		/* renewLeases = */ true,
	)

	namespace := util.Must(object.NewNamespace(object_pb.Namespace_builder{
		InstanceName:    "hello/world",
		ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
	}.Build()))
	leafReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
	rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{leafReference}, []byte("Root"))
	rootReference := namespace.WithLocalReference(rootContents.GetLocalReference())
	gomock.InOrder(
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), rootReference, nil, nil /* wantContentsIfIncomplete = */, true /* renewLeases = */, true).
			Return(object.UploadObjectIncomplete[any]{
				Contents:                     rootContents,
				WantOutgoingReferencesLeases: []int{0},
			}, nil),
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), namespace.WithLocalReference(leafReference), nil, nil /* wantContentsIfIncomplete = */, false /* renewLeases = */, true).
			Return(object.UploadObjectComplete[any]{Lease: "Leaf lease"}, nil),
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), rootReference, nil, []any{"Leaf lease"} /* wantContentsIfIncomplete = */, false /* renewLeases = */, true).
			Return(object.UploadObjectComplete[any]{Lease: "Root lease"}, nil),
	)

	workerCtx, cancelWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		for graphRenewer.ProcessSingleObject(workerCtx) {
		}
	}()
	result, err := graphRenewer.RenewLease(ctx, rootReference)
	require.NoError(t, err)
	require.Equal(t, &object.UploadObjectComplete[any]{Lease: "Root lease"}, result)
	cancelWorker()
	<-workerDone
}

func TestGraphRenewerPendingObjectDoesNotFit(t *testing.T) {
	// Objects at the bottom of the graph are processed first. If
	// such an object is large, it may not fit within the limit,
	// because all capacity is used by objects whose children still
	// need to be processed. Those children should still be
	// processed, as the capacity would otherwise never be released.
	synctest.Test(t, func(t *testing.T) {
		ctrl, ctx := gomock.WithContext(t.Context(), t)

		objectUploader := NewMockObjectUploader(ctrl)
		graphRenewer := leaserenewing.NewGraphRenewer[object.GlobalReference, any](
			objectUploader,
			semaphore.NewWeighted(100),
			object.NewLimit(object_pb.Limit_builder{
				Count:     1000,
				SizeBytes: 16 << 20,
			}.Build()),
			/* renewLeases = */ false,
		)
		workerCtx, cancelWorker := context.WithCancel(ctx)
		defer cancelWorker()
		go func() {
			for graphRenewer.ProcessSingleObject(workerCtx) {
			}
		}()

		namespace := util.Must(object.NewNamespace(object_pb.Namespace_builder{
			InstanceName:    "hello/world",
			ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
		}.Build()))

		// The clock only advances if none of the goroutines are
		// able to make progress. This causes renewing to fail
		// immediately if processing of objects stalls.
		renewCtx, cancelRenew := context.WithTimeout(ctx, time.Minute)
		defer cancelRenew()
		var renewing sync.WaitGroup
		renewLease := func(reference object.LocalReference) {
			renewing.Go(func() {
				result, err := graphRenewer.RenewLease(renewCtx, namespace.WithLocalReference(reference))
				assert.NoError(t, err)
				assert.Equal(t, &object.UploadObjectComplete[any]{Lease: "Lease"}, result)
			})
		}

		// Let eight graphs of height three use up practically
		// all of the capacity.
		leafReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
		rootsChecked := make(chan struct{})
		for i := byte(0); i < 8; i++ {
			lowerContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{leafReference}, []byte{i})
			middleContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{lowerContents.GetLocalReference()}, make([]byte, 100000))
			rootContents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, []object.LocalReference{middleContents.GetLocalReference()}, make([]byte, 19<<20/10))

			objectUploader.EXPECT().
				UploadObject(gomock.Any(), namespace.WithLocalReference(rootContents.GetLocalReference()), nil, nil, true, false).
				DoAndReturn(func(context.Context, object.GlobalReference, *object.Contents, []any, bool, bool) (object.UploadObjectResult[any], error) {
					<-rootsChecked
					return object.UploadObjectIncomplete[any]{
						Contents:                     rootContents,
						WantOutgoingReferencesLeases: []int{0},
					}, nil
				})
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), namespace.WithLocalReference(middleContents.GetLocalReference()), nil, nil, true, false).
				Return(object.UploadObjectComplete[any]{Lease: "Middle lease"}, nil).
				MaxTimes(1)
			objectUploader.EXPECT().
				UploadObject(gomock.Any(), namespace.WithLocalReference(rootContents.GetLocalReference()), nil, []any{"Middle lease"}, false, false).
				Return(object.UploadObjectComplete[any]{Lease: "Lease"}, nil).
				MaxTimes(1)
			renewLease(rootContents.GetLocalReference())
		}
		synctest.Wait()

		// Add another graph that is lower, but whose root
		// object only fits after at least one of the other
		// graphs has been processed.
		largeReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000002", 1<<20, 1, 1, 0)
		objectUploader.EXPECT().
			UploadObject(gomock.Any(), namespace.WithLocalReference(largeReference), nil, nil, true, false).
			Return(object.UploadObjectComplete[any]{Lease: "Lease"}, nil).
			MaxTimes(1)
		renewLease(largeReference)
		synctest.Wait()

		close(rootsChecked)
		renewing.Wait()
	})
}
