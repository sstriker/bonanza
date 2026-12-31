package filesystem

import (
	"context"
	"io"
	"sync"

	"github.com/buildbarn/bb-storage/pkg/util"
)

// readAheadBlock is a block of data that is being read by
// ReadAheadReader in the background.
type readAheadBlock struct {
	data []byte
	err  error
}

// ReadAheadReader reads a file of a known size sequentially, reading
// multiple blocks ahead of the consumer in parallel.
//
// Files in storage are split into many small objects. Reading these
// one at a time causes the latency of the storage backend to
// accumulate. For large files that are processed from start to end,
// this may be far slower than what the storage backend can deliver.
type ReadAheadReader struct {
	context        context.Context
	cancel         context.CancelFunc
	wg             *sync.WaitGroup
	blocks         <-chan (<-chan readAheadBlock)
	remainingBytes uint64
	current        []byte
	err            error
}

var _ io.ReadCloser = (*ReadAheadReader)(nil)

// NewReadAheadReader creates a ReadAheadReader that reads sizeBytes
// bytes using the provided function, which behaves like
// io.ReaderAt.ReadAt(), in blocks of blockSizeBytes. At most
// concurrency+1 blocks are read or kept in memory at a time, in
// addition to the one that is being consumed. The context that is
// provided to the function is canceled when the ReadAheadReader is
// closed, has been read up to the end, or fails.
//
// Close() must be called to wait for reads that are still in
// progress, unless the file has been read up to the end.
func NewReadAheadReader(ctx context.Context, readAt func(ctx context.Context, p []byte, offsetBytes uint64) (int, error), sizeBytes uint64, blockSizeBytes, concurrency int) *ReadAheadReader {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	blocks := make(chan (<-chan readAheadBlock), concurrency)
	wg.Go(func() {
		defer close(blocks)
		for offsetBytes := uint64(0); offsetBytes < sizeBytes; offsetBytes += uint64(blockSizeBytes) {
			// As the channel is bounded, this blocks if
			// the consumer is not keeping up.
			block := make(chan readAheadBlock, 1)
			select {
			case blocks <- block:
			case <-ctx.Done():
				return
			}
			wg.Go(func() {
				data := make([]byte, min(uint64(blockSizeBytes), sizeBytes-offsetBytes))
				n, err := readAt(ctx, data, offsetBytes)
				if n == len(data) {
					err = nil
				} else if err == nil || err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				block <- readAheadBlock{data: data, err: err}
			})
		}
	})
	return &ReadAheadReader{
		context:        ctx,
		cancel:         cancel,
		wg:             &wg,
		blocks:         blocks,
		remainingBytes: sizeBytes,
	}
}

// Read data from the file.
func (r *ReadAheadReader) Read(p []byte) (int, error) {
	for len(r.current) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		blockChannel, ok := <-r.blocks
		if !ok {
			// No further blocks are read, meaning that no
			// reads are in progress. This either happens
			// at the end of the file, or because the
			// context was canceled.
			if r.remainingBytes > 0 {
				r.err = util.StatusFromContext(r.context)
				if r.err == nil {
					r.err = io.ErrUnexpectedEOF
				}
			} else {
				r.err = io.EOF
			}
			r.cancel()
			return 0, r.err
		}
		block := <-blockChannel
		if block.err != nil {
			r.err = block.err
			r.cancel()
			return 0, r.err
		}
		r.current = block.data
		r.remainingBytes -= uint64(len(block.data))
	}
	n := copy(p, r.current)
	r.current = r.current[n:]
	return n, nil
}

// Close the reader, causing no further blocks to be read. It waits for
// reads that are in progress to complete.
func (r *ReadAheadReader) Close() error {
	r.cancel()
	r.wg.Wait()
	return nil
}
