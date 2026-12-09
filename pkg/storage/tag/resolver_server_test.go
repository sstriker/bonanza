package tag_test

import (
	"context"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestResolverServerWithoutClusterWatermark(t *testing.T) {
	// Storage frontends don't provide a cluster watermark. If they
	// receive a request containing a lease validation context, they
	// are likely misconfigured to forward requests to another
	// storage frontend, instead of storage shards. Such requests
	// should be rejected.
	server := tag.NewResolverServer(nil, nil, nil)
	_, err := server.ResolveTag(context.Background(), tag_pb.ResolveTagRequest_builder{
		LeaseValidationContext: &object_pb.LeaseValidationContext{},
	}.Build())
	testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "This server is not a storage shard, and does not accept lease validation contexts"), err)
}

// completeTagResolver resolves every tag to a fixed reference, and
// reports whether the graph is complete.
type completeTagResolver struct {
	reference object.LocalReference
	complete  bool
}

func (r completeTagResolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	return tag.SignedValue{Value: tag.Value{Reference: r.reference}}, r.complete, nil
}

// fixedDownloader returns the same contents for every object.
type fixedDownloader struct {
	contents *object.Contents
}

func (d fixedDownloader) DownloadObject(ctx context.Context, reference object.GlobalReference) (*object.Contents, error) {
	return d.contents, nil
}

func TestResolverServerIncludeObjectContents(t *testing.T) {
	ctx := context.Background()
	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	contents, err := referenceFormat.NewContents(nil, []byte("Hello"))
	require.NoError(t, err)
	var key tag.Key
	keyMessage, err := key.ToProto()
	require.NoError(t, err)
	newRequest := func(includeObjectContents bool) *tag_pb.ResolveTagRequest {
		return tag_pb.ResolveTagRequest_builder{
			Namespace: object_pb.Namespace_builder{
				InstanceName:    "hello",
				ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
			}.Build(),
			Key:                   keyMessage,
			IncludeObjectContents: includeObjectContents,
		}.Build()
	}

	t.Run("Requested", func(t *testing.T) {
		server := tag.NewResolverServer(completeTagResolver{reference: contents.LocalReference, complete: true}, nil, fixedDownloader{contents: contents})
		response, err := server.ResolveTag(ctx, newRequest(true))
		require.NoError(t, err)
		require.Equal(t, []byte("Hello"), response.GetObjectContents())
	})

	t.Run("NotRequested", func(t *testing.T) {
		server := tag.NewResolverServer(completeTagResolver{reference: contents.LocalReference, complete: true}, nil, fixedDownloader{contents: contents})
		response, err := server.ResolveTag(ctx, newRequest(false))
		require.NoError(t, err)
		require.Empty(t, response.GetObjectContents())
	})

	t.Run("Incomplete", func(t *testing.T) {
		// Contents are only attached for tags that refer to
		// complete graphs, as the client will ignore others.
		server := tag.NewResolverServer(completeTagResolver{reference: contents.LocalReference, complete: false}, nil, fixedDownloader{contents: contents})
		response, err := server.ResolveTag(ctx, newRequest(true))
		require.NoError(t, err)
		require.False(t, response.GetComplete())
		require.Empty(t, response.GetObjectContents())
	})
}
