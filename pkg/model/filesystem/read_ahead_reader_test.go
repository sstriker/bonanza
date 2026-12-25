package filesystem_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	model_filesystem "bonanza.build/pkg/model/filesystem"

	"github.com/stretchr/testify/require"
)

type failingReaderAt struct {
	base           io.ReaderAt
	failFromOffset int64
}

func (r failingReaderAt) ReadAt(p []byte, offsetBytes int64) (int, error) {
	if offsetBytes >= r.failFromOffset {
		return 0, errors.New("storage failure")
	}
	return r.base.ReadAt(p, offsetBytes)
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
				r := model_filesystem.NewReadAheadReader(ctx, bytes.NewReader(data[:100]), 100, 1, 3)
				got, err := io.ReadAll(r)
				require.NoError(t, err)
				require.Equal(t, data[:100], got)
				continue
			}
			r := model_filesystem.NewReadAheadReader(ctx, bytes.NewReader(data), uint64(len(data)), blockSizeBytes, 4)
			got, err := io.ReadAll(r)
			require.NoError(t, err)
			require.Equal(t, data, got)
			require.NoError(t, r.Close())
		}
	})

	t.Run("Empty", func(t *testing.T) {
		r := model_filesystem.NewReadAheadReader(ctx, bytes.NewReader(nil), 0, 4096, 4)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("TooShort", func(t *testing.T) {
		// The file being shorter than announced should not go
		// by unnoticed.
		r := model_filesystem.NewReadAheadReader(ctx, bytes.NewReader(data[:5000]), 6000, 4096, 4)
		_, err := io.ReadAll(r)
		require.Equal(t, io.ErrUnexpectedEOF, err)
	})

	t.Run("ReadFailure", func(t *testing.T) {
		// Data preceding the failure should still be returned.
		r := model_filesystem.NewReadAheadReader(ctx, failingReaderAt{base: bytes.NewReader(data), failFromOffset: 8192}, uint64(len(data)), 4096, 4)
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
		// Closing early should not cause reads to hang.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		r := model_filesystem.NewReadAheadReader(ctx, bytes.NewReader(data), uint64(len(data)), 16, 2)
		var b [10]byte
		_, err := io.ReadFull(r, b[:])
		require.NoError(t, err)
		require.NoError(t, r.Close())
	})
}
