package remoteexecution_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"net"
	"sync/atomic"
	"testing"

	"bonanza.build/pkg/encryptedaction"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"
	"bonanza.build/pkg/remoteexecution"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// flakyScheduler is a scheduler that fails calls to Execute() after
// having reported a single execution event. Calls to WaitExecution()
// only succeed after the specified number of failures.
type flakyScheduler struct {
	remoteexecution_pb.UnimplementedExecutionServer

	sharedSecret          func(action *encryptedaction_pb.Action) []byte
	executeError          error
	waitExecutionErrors   []error
	executeCalls          atomic.Int32
	waitExecutionCalls    atomic.Int32
	waitExecutionLastName atomic.Value
	eventEncoder          *encryptedaction.EventEncoder
}

func (s *flakyScheduler) Execute(in *remoteexecution_pb.ExecuteRequest, out remoteexecution_pb.Execution_ExecuteServer) error {
	s.executeCalls.Add(1)
	s.eventEncoder = encryptedaction.NewEventEncoder(in.GetAction(), s.sharedSecret(in.GetAction()))
	event, err := s.eventEncoder.EncodeEvent([]byte("Event 1"), false, rand.Reader)
	if err != nil {
		return err
	}
	if err := out.Send(remoteexecution_pb.ExecuteResponse_builder{
		Name:      "my-operation",
		Executing: remoteexecution_pb.ExecuteResponse_Executing_builder{LastEvent: event}.Build(),
	}.Build()); err != nil {
		return err
	}
	return s.executeError
}

func (s *flakyScheduler) WaitExecution(in *remoteexecution_pb.WaitExecutionRequest, out remoteexecution_pb.Execution_WaitExecutionServer) error {
	s.waitExecutionLastName.Store(in.GetName())
	if i := int(s.waitExecutionCalls.Add(1)) - 1; i < len(s.waitExecutionErrors) {
		return s.waitExecutionErrors[i]
	}
	event, err := s.eventEncoder.EncodeEvent([]byte("Event 2"), false, rand.Reader)
	if err != nil {
		return err
	}
	if err := out.Send(remoteexecution_pb.ExecuteResponse_builder{
		Name:      "my-operation",
		Executing: remoteexecution_pb.ExecuteResponse_Executing_builder{LastEvent: event}.Build(),
	}.Build()); err != nil {
		return err
	}
	completionEvent, err := s.eventEncoder.EncodeEvent([]byte("Result"), true, rand.Reader)
	if err != nil {
		return err
	}
	return out.Send(remoteexecution_pb.ExecuteResponse_builder{
		Name:      "my-operation",
		Completed: remoteexecution_pb.ExecuteResponse_Completed_builder{CompletionEvent: completionEvent}.Build(),
	}.Build())
}

func TestRemoteClientReattach(t *testing.T) {
	clientPrivateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	platformPrivateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)

	run := func(t *testing.T, scheduler *flakyScheduler) ([]string, []byte, error) {
		scheduler.sharedSecret = func(action *encryptedaction_pb.Action) []byte {
			sharedSecret, err := platformPrivateKey.ECDH(clientPrivateKey.PublicKey())
			require.NoError(t, err)
			return sharedSecret
		}
		listener, err := net.Listen("tcp", "localhost:0")
		require.NoError(t, err)
		server := grpc.NewServer()
		remoteexecution_pb.RegisterExecutionServer(server, scheduler)
		go server.Serve(listener)
		t.Cleanup(server.Stop)
		conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })

		var result []byte
		var errResult error
		var events []string
		for update := range remoteexecution.NewRemoteClient(
			remoteexecution_pb.NewExecutionClient(conn),
			clientPrivateKey,
			/* clientCertificateChain = */ nil,
		).RunAction(
			t.Context(),
			platformPrivateKey.PublicKey(),
			[]byte("Action"),
			&encryptedaction_pb.Action_AdditionalData{},
			&result,
			&errResult,
		) {
			if update.HasEvent {
				events = append(events, string(update.Event))
			}
		}
		return events, result, errResult
	}

	t.Run("Success", func(t *testing.T) {
		// If the connection is lost, the client should keep on
		// trying to reattach to the existing operation, as
		// opposed to executing the action once more.
		scheduler := &flakyScheduler{
			executeError:        status.Error(codes.Unavailable, "Connection lost"),
			waitExecutionErrors: []error{status.Error(codes.Unavailable, "Connection refused")},
		}
		events, result, err := run(t, scheduler)
		require.NoError(t, err)
		require.Equal(t, []string{"Event 1", "Event 2"}, events)
		require.Equal(t, []byte("Result"), result)
		require.Equal(t, int32(1), scheduler.executeCalls.Load())
		require.Equal(t, int32(2), scheduler.waitExecutionCalls.Load())
		require.Equal(t, "my-operation", scheduler.waitExecutionLastName.Load())
	})

	t.Run("OperationGone", func(t *testing.T) {
		// If the scheduler no longer knows about the operation,
		// the reason the connection was lost should be returned.
		scheduler := &flakyScheduler{
			executeError:        status.Error(codes.Unavailable, "Connection lost"),
			waitExecutionErrors: []error{status.Error(codes.NotFound, "Operation not found")},
		}
		_, _, err := run(t, scheduler)
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Connection lost"), err)
		require.Equal(t, int32(1), scheduler.waitExecutionCalls.Load())
	})

	t.Run("OtherError", func(t *testing.T) {
		// Errors other than losing the connection should not
		// cause the client to reattach.
		scheduler := &flakyScheduler{
			executeError: status.Error(codes.Internal, "Scheduler failure"),
		}
		_, _, err := run(t, scheduler)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Scheduler failure"), err)
		require.Equal(t, int32(0), scheduler.waitExecutionCalls.Load())
	})
}
