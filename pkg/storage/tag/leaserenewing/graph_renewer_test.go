package leaserenewing_test

import (
	"context"
	"testing"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag/leaserenewing"

	"github.com/buildbarn/bb-storage/pkg/util"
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
