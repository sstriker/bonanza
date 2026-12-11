package grpc_test

import (
	"context"
	"crypto/ed25519"
	"io"
	"sync"
	"testing"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	tag_grpc "bonanza.build/pkg/storage/tag/grpc"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.uber.org/mock/gomock"
)

// The types below connect the client side of a bidirectional stream
// to the server side through channels, so that the streaming tag
// resolver and updater can be tested against the actual servers.
type pipeClientStream[TRequest, TResponse any] struct {
	grpc.ClientStream
	ctx       context.Context
	requests  chan *TRequest
	responses chan *TResponse
}

func (s *pipeClientStream[TRequest, TResponse]) Send(request *TRequest) error {
	select {
	case s.requests <- request:
		return nil
	case <-s.ctx.Done():
		return io.EOF
	}
}

func (s *pipeClientStream[TRequest, TResponse]) Recv() (*TResponse, error) {
	select {
	case response := <-s.responses:
		return response, nil
	case <-s.ctx.Done():
		return nil, status.Error(codes.Canceled, "Stream canceled")
	}
}

type pipeServerStream[TRequest, TResponse any] struct {
	grpc.ServerStream
	ctx       context.Context
	requests  chan *TRequest
	responses chan *TResponse
}

func (s *pipeServerStream[TRequest, TResponse]) Context() context.Context {
	return s.ctx
}

func (s *pipeServerStream[TRequest, TResponse]) Recv() (*TRequest, error) {
	select {
	case request := <-s.requests:
		return request, nil
	case <-s.ctx.Done():
		return nil, status.Error(codes.Canceled, "Stream canceled")
	}
}

func (s *pipeServerStream[TRequest, TResponse]) Send(response *TResponse) error {
	select {
	case s.responses <- response:
		return nil
	case <-s.ctx.Done():
		return status.Error(codes.Canceled, "Stream canceled")
	}
}

func newPipe[TRequest, TResponse any](ctx context.Context) (*pipeClientStream[TRequest, TResponse], *pipeServerStream[TRequest, TResponse]) {
	requests := make(chan *TRequest)
	responses := make(chan *TResponse)
	return &pipeClientStream[TRequest, TResponse]{ctx: ctx, requests: requests, responses: responses},
		&pipeServerStream[TRequest, TResponse]{ctx: ctx, requests: requests, responses: responses}
}

// blockingResolver is a tag resolver whose calls block until they are
// released by the test.
type blockingResolver struct {
	lock    sync.Mutex
	values  map[tag.Key]tag.SignedValue
	release map[tag.Key]chan struct{}
}

func (r *blockingResolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	r.lock.Lock()
	release := r.release[key]
	value, ok := r.values[key]
	r.lock.Unlock()
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return tag.SignedValue{}, false, status.Error(codes.Canceled, "Canceled")
		}
	}
	if !ok {
		return tag.SignedValue{}, false, status.Error(codes.NotFound, "Tag not found")
	}
	return value, true, nil
}

func TestStreamingResolver(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	namespace := object.Namespace{ReferenceFormat: object.SHA256V1ReferenceFormat}
	newKey := func(i int) tag.Key {
		return tag.Key{
			SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(publicKey),
			Hash:               [...]byte{byte(i), byte(i >> 8), 31: 0},
		}
	}
	base := &blockingResolver{
		values:  map[tag.Key]tag.SignedValue{},
		release: map[tag.Key]chan struct{}{},
	}
	const keysCount = 500
	for i := 0; i < keysCount; i++ {
		key := newKey(i)
		value := tag.Value{
			Reference: object.MustNewSHA256V1LocalReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(100+i), 0, 0, 0),
			Timestamp: time.Unix(1000, 0),
		}
		base.values[key], err = value.Sign(privateKey, key.Hash)
		require.NoError(t, err)
	}
	slowKey := newKey(0)
	releaseSlowKey := make(chan struct{})
	base.release[slowKey] = releaseSlowKey
	missingKey := newKey(keysCount)

	// Let the client talk to an actual server through a pipe. Only
	// a single stream should be created.
	server := tag.NewResolverServer(base, nil)
	client := NewMockResolverClient(ctrl)
	client.EXPECT().ResolveTags(gomock.Any()).DoAndReturn(
		func(streamCtx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse], error) {
			clientStream, serverStream := newPipe[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse](ctx)
			go server.ResolveTags(serverStream)
			return clientStream, nil
		},
	).Times(1)
	resolver := tag_grpc.NewStreamingResolver(client, nil /* verifySignatures = */, true)

	// Issue an operation that blocks on the server.
	slowDone := make(chan error, 1)
	go func() {
		_, _, err := resolver.ResolveTag(ctx, namespace, slowKey, nil)
		slowDone <- err
	}()

	// Operations that are issued afterwards must complete, even
	// though the first one is still in progress. Failures of
	// individual operations must not affect the stream.
	var wg sync.WaitGroup
	for i := 1; i < keysCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := newKey(i)
			signedValue, complete, err := resolver.ResolveTag(ctx, namespace, key, nil)
			require.NoError(t, err)
			require.True(t, complete)
			expectedValue := base.values[key]
			require.True(t, expectedValue.Equal(signedValue))
		}()
	}
	wg.Wait()
	_, _, err = resolver.ResolveTag(ctx, namespace, missingKey, nil)
	require.Equal(t, codes.NotFound, status.Code(err))
	select {
	case <-slowDone:
		t.Fatal("Slow operation completed before it was released")
	default:
	}

	close(releaseSlowKey)
	require.NoError(t, <-slowDone)
}
