package filesystem_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"sync/atomic"
	"testing"

	model_filesystem "bonanza.build/pkg/model/filesystem"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// readAtBytes returns a function for reading data from a byte slice,
// which fails at offsets of failFromOffset and beyond.
func readAtBytes(data []byte, failFromOffset uint64) func(ctx context.Context, p []byte, offsetBytes uint64) (int, error) {
	r := bytes.NewReader(data)
	return func(ctx context.Context, p []byte, offsetBytes uint64) (int, error) {
		if offsetBytes >= failFromOffset {
			return 0, errors.New("storage failure")
		}
		return r.ReadAt(p, int64(offsetBytes))
	}
}

func TestReadAheadReader(t *testing.T) {
	ctx := context.Background()

	data := make([]byte, 100003)
	for i := range data {
		data[i] = byte(i * 31 >> 3)
	}

	t.Run("Success", func(t *testing.T) {
		// Data should be returned in order, regardless of the
		// block size and concurrency.
		for _, blockSizeBytes := range []int{1, 7, 4096, 100003, 1 << 20} {
			if blockSizeBytes == 1 {
				// Keep the test fast.
				r := model_filesystem.NewReadAheadReader(ctx, readAtBytes(data[:100], math.MaxUint64), 100, 1, 3)
				got, err := io.ReadAll(r)
				require.NoError(t, err)
				require.Equal(t, data[:100], got)
				continue
			}
			r := model_filesystem.NewReadAheadReader(ctx, readAtBytes(data, math.MaxUint64), uint64(len(data)), blockSizeBytes, 4)
			got, err := io.ReadAll(r)
			require.NoError(t, err)
			require.Equal(t, data, got)
			require.NoError(t, r.Close())
		}
	})

	t.Run("Empty", func(t *testing.T) {
		r := model_filesystem.NewReadAheadReader(ctx, readAtBytes(nil, math.MaxUint64), 0, 4096, 4)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("TooShort", func(t *testing.T) {
		// The file being shorter than announced should not go
		// by unnoticed.
		r := model_filesystem.NewReadAheadReader(ctx, readAtBytes(data[:5000], math.MaxUint64), 6000, 4096, 4)
		_, err := io.ReadAll(r)
		require.Equal(t, io.ErrUnexpectedEOF, err)
	})

	t.Run("ReadFailure", func(t *testing.T) {
		// Data preceding the failure should still be returned.
		r := model_filesystem.NewReadAheadReader(ctx, readAtBytes(data, 8192), uint64(len(data)), 4096, 4)
		got := make([]byte, 8192)
		_, err := io.ReadFull(r, got)
		require.NoError(t, err)
		require.Equal(t, data[:8192], got)
		_, err = r.Read(got)
		require.EqualError(t, err, "storage failure")
		_, err = r.Read(got)
		require.EqualError(t, err, "storage failure")
	})

	t.Run("Close", func(t *testing.T) {
		// Closing early should not cause reads to hang, and
		// should cancel reads that are in progress. Close()
		// should wait for these reads to complete.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var readsInProgress atomic.Int32
		started := make(chan struct{})
		readAt := readAtBytes(data, math.MaxUint64)
		r := model_filesystem.NewReadAheadReader(ctx, func(ctx context.Context, p []byte, offsetBytes uint64) (int, error) {
			if offsetBytes == 0 {
				return readAt(ctx, p, offsetBytes)
			}
			readsInProgress.Add(1)
			defer readsInProgress.Add(-1)
			if offsetBytes == 16 {
				close(started)
			}
			<-ctx.Done()
			return 0, ctx.Err()
		}, uint64(len(data)), 16, 2)
		var b [10]byte
		_, err := io.ReadFull(r, b[:])
		require.NoError(t, err)
		<-started
		require.NoError(t, r.Close())
		require.Equal(t, int32(0), readsInProgress.Load())
	})

	t.Run("ParentCanceled", func(t *testing.T) {
		// If the parent context is canceled, the file must
		// not appear to be shorter than it is, even if all
		// blocks that were read succeeded. As the file
		// consists of thousands of blocks, the reader stops
		// before reaching the end of the file.
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		r := model_filesystem.NewReadAheadReader(ctx, readAtBytes(data, math.MaxUint64), uint64(len(data)), 16, 2)
		_, err := io.ReadAll(r)
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), err)
		require.NoError(t, r.Close())
	})

	t.Run("ReadToEnd", func(t *testing.T) {
		// Reading the file up to the end should release the
		// context that is provided to the function, even if
		// Close() is not called.
		var readContext context.Context
		readAt := readAtBytes(data, math.MaxUint64)
		r := model_filesystem.NewReadAheadReader(ctx, func(ctx context.Context, p []byte, offsetBytes uint64) (int, error) {
			readContext = ctx
			return readAt(ctx, p, offsetBytes)
		}, 16, 16, 2)
		_, err := io.ReadAll(r)
		require.NoError(t, err)
		require.Error(t, readContext.Err())
	})
}
