package tag

import (
	"context"
	"io"
	"runtime"
	"sync"

	"github.com/buildbarn/bb-storage/pkg/util"
)

// MaximumConcurrentOperationsPerStream is the maximum number of
// operations of a single ResolveTags() or UpdateTags() stream that are
// processed concurrently. Operations that are received while this
// number of operations is in progress are not read from the stream,
// causing gRPC's flow control to make the client wait.
//
// TODO: This is a variable in the prototype. It would have to become
// part of the configuration of storage frontends and shards, like
// maximum_concurrent_uploads_per_stream.
var MaximumConcurrentOperationsPerStream = 256

// maximumOperationStreamResultsPerMessage is the maximum number of
// results that are combined into a single message. Results are small,
// so this keeps messages well below gRPC's maximum message size.
const maximumOperationStreamResultsPerMessage = 1024

// serveOperationStream implements the server side of a stream of
// operations, each of which carries an identifier chosen by the
// client. It is identical in structure to the implementation of
// bonanza.storage.object.Uploader.UploadObjects():
//
//   - Operations are handed to a pool of workers, which are started on
//     demand and kept until the stream ends. At most
//     MaximumConcurrentOperationsPerStream operations are processed
//     concurrently. If all workers are busy, no further messages are
//     read from the stream.
//
//   - The result of each operation is sent as soon as the operation has
//     completed. Results that complete while previous ones are being
//     sent are combined into a single message. A slow operation thus
//     only occupies a single worker, and does not delay the results of
//     others.
//
// getOperations extracts the operations from a request. If the request
// as a whole is invalid (e.g., its lease validation context), it
// returns the results with which all of its operations fail.
func serveOperationStream[TRequest, TOperation, TResult any](
	streamCtx context.Context,
	recv func() (TRequest, error),
	send func([]TResult) error,
	getOperations func(TRequest) ([]TOperation, []TResult),
	perform func(context.Context, TOperation) TResult,
) error {
	ctx, cancel := context.WithCancel(streamCtx)
	defer cancel()

	results := operationStreamResults[TResult]{
		wakeup: make(chan struct{}, 1),
	}
	sendErr := make(chan error, 1)
	go func() {
		err := results.sendAll(ctx, send)
		if err != nil {
			cancel()
		}
		sendErr <- err
	}()

	var workersWait sync.WaitGroup
	receiveErr := func() error {
		operations := make(chan TOperation)
		defer close(operations)
		workersCount := 0
		for {
			request, err := recv()
			if err != nil {
				if err == io.EOF {
					return nil
				}
				return err
			}

			requestOperations, failedResults := getOperations(request)
			for _, result := range failedResults {
				results.add(result)
			}
			for _, operation := range requestOperations {
				// Hand the operation to an idle worker, or
				// start a new one if the limit has not been
				// reached yet.
				select {
				case operations <- operation:
					continue
				default:
				}
				if workersCount < MaximumConcurrentOperationsPerStream {
					workersCount++
					workersWait.Add(1)
					go func() {
						results.add(perform(ctx, operation))
						for operation := range operations {
							results.add(perform(ctx, operation))
						}
						workersWait.Done()
					}()
					continue
				}
				select {
				case operations <- operation:
				case <-ctx.Done():
					return util.StatusFromContext(ctx)
				}
			}
		}
	}()
	if receiveErr != nil {
		cancel()
	}
	workersWait.Wait()
	results.close()
	if err := <-sendErr; receiveErr == nil {
		return err
	}
	return receiveErr
}

// operationStreamResults holds the results of operations that have
// completed, but have not been sent to the client yet.
type operationStreamResults[TResult any] struct {
	lock    sync.Mutex
	results []TResult
	closed  bool
	wakeup  chan struct{}
}

func (r *operationStreamResults[TResult]) add(result TResult) {
	r.lock.Lock()
	r.results = append(r.results, result)
	r.lock.Unlock()
	r.wake()
}

// close indicates that no further results will be added.
func (r *operationStreamResults[TResult]) close() {
	r.lock.Lock()
	r.closed = true
	r.lock.Unlock()
	r.wake()
}

func (r *operationStreamResults[TResult]) wake() {
	select {
	case r.wakeup <- struct{}{}:
	default:
	}
}

// sendAll sends results to the client as they are added, until close()
// is called. Results that are added while previous ones are being sent
// are combined into a single message.
func (r *operationStreamResults[TResult]) sendAll(ctx context.Context, send func([]TResult) error) error {
	for {
		select {
		case <-r.wakeup:
		case <-ctx.Done():
			return util.StatusFromContext(ctx)
		}

		// Let workers that are about to complete operations add
		// their results first, so that they are sent in the same
		// message.
		runtime.Gosched()

		r.lock.Lock()
		results, closed := r.results, r.closed
		r.results = nil
		r.lock.Unlock()

		for len(results) > 0 {
			count := min(len(results), maximumOperationStreamResultsPerMessage)
			if err := send(results[:count]); err != nil {
				return err
			}
			results = results[count:]
		}
		if closed {
			return nil
		}
	}
}
