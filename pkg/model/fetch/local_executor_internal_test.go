package fetch

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// attempt describes the outcome of downloading a file once.
type attempt struct {
	url  string
	body io.Reader
	err  error
}

// scriptedFetcher is an implementation of Fetcher that expects files to
// be downloaded in a given order.
type scriptedFetcher struct {
	t        *testing.T
	attempts []attempt
}

func (f *scriptedFetcher) Fetch(ctx context.Context, url string, headers protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]) (io.ReadCloser, int64, error) {
	require.NotEmpty(f.t, f.attempts, "Unexpected download of %#v", url)
	a := f.attempts[0]
	f.attempts = f.attempts[1:]
	require.Equal(f.t, a.url, url)
	if a.err != nil {
		return nil, 0, a.err
	}
	return io.NopCloser(a.body), -1, nil
}

type memoryFile struct {
	filesystem.FileReadWriter
	contents []byte
	openFile *int
	writeErr error
}

func (f *memoryFile) WriteAt(p []byte, off int64) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	f.contents = append(f.contents[:off], p...)
	return len(p), nil
}

func (f *memoryFile) Close() error {
	*f.openFile--
	return nil
}

// memoryFilePool keeps track of the number of files that are open, so
// that leaks can be detected.
type memoryFilePool struct {
	openFiles int
	writeErr  error
}

func (fp *memoryFilePool) NewFile(holeSource pool.HoleSource, size uint64) (filesystem.FileReadWriter, error) {
	fp.openFiles++
	return &memoryFile{openFile: &fp.openFiles, writeErr: fp.writeErr}, nil
}

func TestLocalExecutorDownload(t *testing.T) {
	const (
		mirror1 = "https://mirror1.example.com/file"
		mirror2 = "https://mirror2.example.com/file"
	)
	errTransient := status.Error(codes.Unavailable, "Server on fire")
	errPermanent := status.Error(codes.Internal, "Payment required")
	errNotFound := status.Error(codes.NotFound, "File not found")

	newTarget := func(urls ...string) model_fetch_pb.TargetView {
		return protorecord.ToView((&model_fetch_pb.TargetBuilder{}).
			SetUrls(protorecord.BuildRepeatedString(urls...)).
			Build())
	}

	// download a file, returning its contents and the amount of time
	// that was spent waiting.
	download := func(t *testing.T, maximumRetries uint32, attempts ...attempt) (contents string, elapsed time.Duration, err error) {
		synctest.Test(t, func(t *testing.T) {
			fetcher := &scriptedFetcher{t: t, attempts: attempts}
			filePool := &memoryFilePool{}
			e := &localExecutor{
				fetcher:               fetcher,
				filePool:              filePool,
				clock:                 clock.SystemClock,
				randomNumberGenerator: random.FastThreadSafeGenerator,
			}
			start := time.Now()
			var file filesystem.FileReadWriter
			file, err = e.download(
				t.Context(),
				newTarget(mirror1, mirror2),
				maximumRetries,
				object.Namespace{},
				model_core.DeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_fetch_pb.EventView]{},
				/* executionEvents = */ nil,
			)
			elapsed = time.Since(start)
			require.Empty(t, fetcher.attempts)
			if err == nil {
				contents = string(file.(*memoryFile).contents)
				file.Close()
			}
			require.Zero(t, filePool.openFiles)
		})
		return contents, elapsed, err
	}

	t.Run("Mirror", func(t *testing.T) {
		// Other mirrors should be attempted without waiting.
		contents, elapsed, err := download(
			t, 5,
			attempt{url: mirror1, err: errTransient},
			attempt{url: mirror2, body: strings.NewReader("Hello")},
		)
		require.NoError(t, err)
		require.Equal(t, "Hello", contents)
		require.Zero(t, elapsed)
	})

	t.Run("Retry", func(t *testing.T) {
		// Mirrors that fail permanently should only be
		// attempted once. Downloads that are interrupted should
		// be restarted.
		contents, elapsed, err := download(
			t, 5,
			attempt{url: mirror1, err: errPermanent},
			attempt{url: mirror2, err: errTransient},
			attempt{url: mirror2, body: io.MultiReader(strings.NewReader("Hel"), iotest.ErrReader(io.ErrUnexpectedEOF))},
			attempt{url: mirror2, body: strings.NewReader("Hello")},
		)
		require.NoError(t, err)
		require.Equal(t, "Hello", contents)
		require.GreaterOrEqual(t, elapsed, 225*time.Millisecond)
		require.Less(t, elapsed, 375*time.Millisecond)
	})

	t.Run("RetriesExhausted", func(t *testing.T) {
		_, _, err := download(
			t, 1,
			attempt{url: mirror1, err: errTransient},
			attempt{url: mirror2, err: errNotFound},
			attempt{url: mirror1, err: errTransient},
		)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Failed to download file \"https://mirror1.example.com/file\": Server on fire"), err)
	})

	t.Run("RetriesDisabled", func(t *testing.T) {
		_, elapsed, err := download(
			t, 0,
			attempt{url: mirror1, err: errTransient},
			attempt{url: mirror2, err: errTransient},
		)
		require.Equal(t, codes.Internal, status.Code(err))
		require.Zero(t, elapsed)
	})

	t.Run("NotFound", func(t *testing.T) {
		// Files that don't exist should be reported as such, as
		// module registries are searched for modules. There is
		// no need to retry.
		_, elapsed, err := download(
			t, 5,
			attempt{url: mirror1, err: errNotFound},
			attempt{url: mirror2, err: errNotFound},
		)
		testutil.RequireEqualStatus(t, status.Error(codes.NotFound, "File not found"), err)
		require.Zero(t, elapsed)
	})

	t.Run("ManyRetries", func(t *testing.T) {
		// The delay between retries should be bounded.
		var attempts []attempt
		for range 101 {
			attempts = append(
				attempts,
				attempt{url: mirror1, err: errTransient},
				attempt{url: mirror2, err: errTransient},
			)
		}
		_, elapsed, err := download(t, 100, attempts...)
		require.Equal(t, codes.Internal, status.Code(err))
		require.Less(t, elapsed, 100*maximumRetryDelay*5/4)
	})

	t.Run("WriteFailure", func(t *testing.T) {
		// There is no point in downloading the file again if
		// it cannot be stored.
		filePool := &memoryFilePool{writeErr: status.Error(codes.ResourceExhausted, "Disk full")}
		e := &localExecutor{
			fetcher:               &scriptedFetcher{t: t, attempts: []attempt{{url: mirror1, body: strings.NewReader("Hello")}}},
			filePool:              filePool,
			clock:                 clock.SystemClock,
			randomNumberGenerator: random.FastThreadSafeGenerator,
		}
		_, err := e.download(
			t.Context(),
			newTarget(mirror1),
			5,
			object.Namespace{},
			model_core.DeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_fetch_pb.EventView]{},
			/* executionEvents = */ nil,
		)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Failed to download file \"https://mirror1.example.com/file\": Failed to copy file contents: Disk full"), err)
		require.Zero(t, filePool.openFiles)
	})

	t.Run("Canceled", func(t *testing.T) {
		// Waiting should be interrupted upon cancelation.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		e := &localExecutor{
			fetcher:               &scriptedFetcher{t: t, attempts: []attempt{{url: mirror1, err: errTransient}}},
			clock:                 clock.SystemClock,
			randomNumberGenerator: random.FastThreadSafeGenerator,
		}
		_, err := e.download(
			ctx,
			newTarget(mirror1),
			5,
			object.Namespace{},
			model_core.DeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_fetch_pb.EventView]{},
			/* executionEvents = */ nil,
		)
		require.Equal(t, codes.Canceled, status.Code(err))
	})
}
