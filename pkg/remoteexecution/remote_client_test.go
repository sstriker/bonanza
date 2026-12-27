package remoteexecution_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"net"
	"testing"

	"bonanza.build/pkg/encryptedaction"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"
	"bonanza.build/pkg/remoteexecution"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// fakeCall describes how the fake scheduler responds to a call: the
// responses that are sent, followed by the error with which the stream
// terminates.
type fakeCall func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error)

// fakeScheduler is an implementation of the Execution service whose
// behaviour is provided by the test.
type fakeScheduler struct {
	remoteexecution_pb.UnimplementedExecutionServer

	sharedSecret []byte
	execute      fakeCall
}

func (s *fakeScheduler) Execute(in *remoteexecution_pb.ExecuteRequest, out remoteexecution_pb.Execution_ExecuteServer) error {
	responses, err := s.execute(encryptedaction.NewEventEncoder(in.GetAction(), s.sharedSecret))
	for _, response := range responses {
		if err := out.Send(response); err != nil {
			return err
		}
	}
	return err
}

func executing(eventEncoder *encryptedaction.EventEncoder, event string) *remoteexecution_pb.ExecuteResponse {
	return remoteexecution_pb.ExecuteResponse_builder{
		Name: "my-operation",
		Executing: remoteexecution_pb.ExecuteResponse_Executing_builder{
			LastEvent: util.Must(eventEncoder.EncodeEvent([]byte(event), false, rand.Reader)),
		}.Build(),
	}.Build()
}

func completed(eventEncoder *encryptedaction.EventEncoder, result string) *remoteexecution_pb.ExecuteResponse {
	return remoteexecution_pb.ExecuteResponse_builder{
		Name: "my-operation",
		Completed: remoteexecution_pb.ExecuteResponse_Completed_builder{
			CompletionEvent: util.Must(eventEncoder.EncodeEvent([]byte(result), true, rand.Reader)),
		}.Build(),
	}.Build()
}

func failed(s *status.Status) *remoteexecution_pb.ExecuteResponse {
	return remoteexecution_pb.ExecuteResponse_builder{
		Name:   "my-operation",
		Failed: s.Proto(),
	}.Build()
}

func TestRemoteClient(t *testing.T) {
	clientPrivateKey := util.Must(ecdh.X25519().GenerateKey(rand.Reader))
	platformPrivateKey := util.Must(ecdh.X25519().GenerateKey(rand.Reader))

	// runAction runs an action against a scheduler that is reached
	// through a gRPC server on localhost. It returns the execution
	// events, the result and the error that the client yields.
	runAction := func(t *testing.T, scheduler *fakeScheduler) ([]string, []byte, error) {
		scheduler.sharedSecret = util.Must(platformPrivateKey.ECDH(clientPrivateKey.PublicKey()))
		listener, err := net.Listen("tcp", "localhost:0")
		require.NoError(t, err)
		server := grpc.NewServer()
		remoteexecution_pb.RegisterExecutionServer(server, scheduler)
		go server.Serve(listener)
		t.Cleanup(server.Stop)
		conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })

		var events []string
		var result []byte
		var errResult error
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

	t.Run("Completed", func(t *testing.T) {
		events, result, err := runAction(t, &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
					completed(eventEncoder, "Result"),
				}, nil
			},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"Event"}, events)
		require.Equal(t, []byte("Result"), result)
	})

	t.Run("StreamClosedWithoutResult", func(t *testing.T) {
		// A stream that ends without the action having
		// completed indicates a bug in the scheduler. It should
		// not be reported as io.EOF, which has code UNKNOWN.
		events, _, err := runAction(t, &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
				}, nil
			},
		})
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Scheduler closed the stream before the action completed"), err)
		require.Equal(t, []string{"Event"}, events)
	})

	t.Run("UnknownStage", func(t *testing.T) {
		// Responses having a stage that the client does not
		// know should not be skipped, as the client cannot
		// tell whether the action has finished.
		events, _, err := runAction(t, &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
					remoteexecution_pb.ExecuteResponse_builder{
						Name: "my-operation",
					}.Build(),
					completed(eventEncoder, "Result"),
				}, nil
			},
		})
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Scheduler sent a response with an unknown stage"), err)
		require.Equal(t, []string{"Event"}, events)
	})

	t.Run("Failed", func(t *testing.T) {
		// If the scheduler reports that the action failed, the
		// status should be returned as is, including its
		// details. These allow callers to determine whether
		// the action may be executed again.
		failure := util.Must(status.New(codes.Unavailable, "Worker disappeared while task was executing").WithDetails(&remoteexecution_pb.WorkerDisappeared{}))
		events, _, err := runAction(t, &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
					failed(failure),
				}, nil
			},
		})
		testutil.RequireEqualStatus(t, failure.Err(), err)
		require.True(t, remoteexecution.IsWorkerDisappeared(err))
		require.Equal(t, []string{"Event"}, events)
	})

	t.Run("FailedWithoutError", func(t *testing.T) {
		_, _, err := runAction(t, &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					failed(status.New(codes.OK, "")),
				}, nil
			},
		})
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Action failed, but no error was returned"), err)
	})
}
