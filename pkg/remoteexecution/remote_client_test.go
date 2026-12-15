package remoteexecution_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"testing"

	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"
	"bonanza.build/pkg/remoteexecution"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// capturingExecutionClient is a fake ExecutionClient that captures
// the ExecuteRequest that is sent, and fails the call afterwards.
type capturingExecutionClient struct {
	requests []*remoteexecution_pb.ExecuteRequest
}

func (c *capturingExecutionClient) Execute(ctx context.Context, in *remoteexecution_pb.ExecuteRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[remoteexecution_pb.ExecuteResponse], error) {
	c.requests = append(c.requests, in)
	return nil, status.Error(codes.Unavailable, "Scheduler not available")
}

func (*capturingExecutionClient) WaitExecution(ctx context.Context, in *remoteexecution_pb.WaitExecutionRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[remoteexecution_pb.ExecuteResponse], error) {
	return nil, status.Error(codes.Unimplemented, "WaitExecution() is not supported")
}

func TestRemoteClientAffinityKey(t *testing.T) {
	clientPrivateKey, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	platformPrivateKey, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)

	runAction := func(ctx context.Context) *remoteexecution_pb.ExecuteRequest {
		executionClient := &capturingExecutionClient{}
		client := remoteexecution.NewRemoteClient(executionClient, clientPrivateKey, nil)
		var result []byte
		var errRun error
		for range client.RunAction(
			ctx,
			platformPrivateKey.PublicKey(),
			[]byte("Hello"),
			&encryptedaction_pb.Action_AdditionalData{},
			&result,
			&errRun,
		) {
			t.Fatal("No execution updates should be yielded")
		}
		require.Equal(t, codes.Unavailable, status.Code(errRun))
		require.Len(t, executionClient.requests, 1)
		return executionClient.requests[0]
	}

	t.Run("NoAffinityKey", func(t *testing.T) {
		request := runAction(context.Background())
		require.NotNil(t, request.GetAction())
		require.Empty(t, request.GetAffinityKey())
	})

	t.Run("AffinityKey", func(t *testing.T) {
		request := runAction(remoteexecution.ContextWithAffinityKey(context.Background(), []byte("repo-rule-key")))
		require.NotNil(t, request.GetAction())
		require.Equal(t, []byte("repo-rule-key"), request.GetAffinityKey())
	})

	t.Run("EmptyAffinityKey", func(t *testing.T) {
		ctx := remoteexecution.ContextWithAffinityKey(context.Background(), nil)
		require.Nil(t, remoteexecution.AffinityKeyFromContext(ctx))
		request := runAction(ctx)
		require.Empty(t, request.GetAffinityKey())
	})
}
