package pushed_test

import (
	"context"
	"testing"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/object/pushed"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// countingDownloader returns NOT_FOUND for every object, counting the
// number of calls.
type countingDownloader struct {
	calls int
}

func (d *countingDownloader) DownloadObject(ctx context.Context, reference object.GlobalReference) (*object.Contents, error) {
	d.calls++
	return nil, status.Error(codes.NotFound, "Object not found")
}

func newTestContents(t *testing.T, payload string) (object.GlobalReference, *object.Contents) {
	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	contents, err := referenceFormat.NewContents(nil, []byte(payload))
	require.NoError(t, err)
	return object.GlobalReference{LocalReference: contents.LocalReference}, contents
}

func TestCache(t *testing.T) {
	ctx := context.Background()

	t.Run("ReadOnce", func(t *testing.T) {
		// Pushed objects are returned once, after which the
		// base downloader is used.
		base := &countingDownloader{}
		cache := pushed.NewCache(10)
		downloader := pushed.NewDownloader(base, cache)
		reference, contents := newTestContents(t, "Hello")
		cache.Put(reference, contents)

		got, err := downloader.DownloadObject(ctx, reference)
		require.NoError(t, err)
		require.Equal(t, contents, got)
		require.Equal(t, 0, base.calls)

		_, err = downloader.DownloadObject(ctx, reference)
		require.Equal(t, codes.NotFound, status.Code(err))
		require.Equal(t, 1, base.calls)
	})

	t.Run("Eviction", func(t *testing.T) {
		// If the cache is full, the oldest entry is discarded.
		base := &countingDownloader{}
		cache := pushed.NewCache(2)
		downloader := pushed.NewDownloader(base, cache)
		r1, c1 := newTestContents(t, "One")
		r2, c2 := newTestContents(t, "Two")
		r3, c3 := newTestContents(t, "Three")
		cache.Put(r1, c1)
		cache.Put(r2, c2)
		cache.Put(r3, c3)

		_, err := downloader.DownloadObject(ctx, r1)
		require.Equal(t, codes.NotFound, status.Code(err))
		got, err := downloader.DownloadObject(ctx, r2)
		require.NoError(t, err)
		require.Equal(t, c2, got)
		got, err = downloader.DownloadObject(ctx, r3)
		require.NoError(t, err)
		require.Equal(t, c3, got)
		require.Equal(t, 1, base.calls)
	})
}
