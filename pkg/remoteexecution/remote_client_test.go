package remoteexecution_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/encryptedaction"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"
	"bonanza.build/pkg/remoteexecution"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"go.uber.org/mock/gomock"
)

// fakeCall describes how the fake scheduler responds to a call: the
// responses that are sent, followed by the error with which the stream
// terminates.
type fakeCall func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error)

// fakeScheduler is an implementation of the Execution service whose
// behaviour is provided by the test. If a method is called more often
// than the number of calls provided, the last one is repeated.
type fakeScheduler struct {
	remoteexecution_pb.UnimplementedExecutionServer

	sharedSecret  []byte
	execute       []fakeCall
	waitExecution []fakeCall

	eventEncoder          atomic.Pointer[encryptedaction.EventEncoder]
	executeCalls          atomic.Int32
	waitExecutionCalls    atomic.Int32
	waitExecutionLastName atomic.Value
}

func getCall(calls []fakeCall, callsCount *atomic.Int32) fakeCall {
	return calls[min(int(callsCount.Add(1)), len(calls))-1]
}

func sendResponses(call fakeCall, eventEncoder *encryptedaction.EventEncoder, out remoteexecution_pb.Execution_ExecuteServer) error {
	responses, err := call(eventEncoder)
	for _, response := range responses {
		if err := out.Send(response); err != nil {
			return err
		}
	}
	return err
}

func (s *fakeScheduler) Execute(in *remoteexecution_pb.ExecuteRequest, out remoteexecution_pb.Execution_ExecuteServer) error {
	eventEncoder := encryptedaction.NewEventEncoder(in.GetAction(), s.sharedSecret)
	s.eventEncoder.Store(eventEncoder)
	return sendResponses(getCall(s.execute, &s.executeCalls), eventEncoder, out)
}

func (s *fakeScheduler) WaitExecution(in *remoteexecution_pb.WaitExecutionRequest, out remoteexecution_pb.Execution_WaitExecutionServer) error {
	s.waitExecutionLastName.Store(in.GetName())
	return sendResponses(getCall(s.waitExecution, &s.waitExecutionCalls), s.eventEncoder.Load(), out)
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
	// Errors contained in updates are returned as the message of
	// the error.
	runAction := func(ctx context.Context, t *testing.T, scheduler *fakeScheduler, clock clock.Clock, retryDuration time.Duration) ([]string, []byte, error) {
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
			clock,
			retryDuration,
		).RunAction(
			ctx,
			platformPrivateKey.PublicKey(),
			[]byte("Action"),
			&encryptedaction_pb.Action_AdditionalData{},
			&result,
			&errResult,
		) {
			if update.HasEvent {
				events = append(events, string(update.Event))
			}
			if update.SchedulerErr != nil {
				require.Equal(t, remoteexecution.ExecutionStageQueued, update.Stage)
				events = append(events, status.Convert(update.SchedulerErr).Message())
			}
		}
		return events, result, errResult
	}

	// newClock creates a clock whose time only advances by waiting
	// for one second before every retry, which should happen a
	// given number of times.
	newClock := func(t *testing.T, retries int) *MockClock {
		ctrl := gomock.NewController(t)
		mockClock := NewMockClock(ctrl)
		now := time.Unix(1000, 0)
		mockClock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
		mockClock.EXPECT().NewTimer(time.Second).DoAndReturn(func(d time.Duration) (clock.Timer, <-chan time.Time) {
			now = now.Add(d)
			timerChannel := make(chan time.Time, 1)
			timerChannel <- now
			return NewMockTimer(ctrl), timerChannel
		}).Times(retries)
		return mockClock
	}

	succeed := func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
		return []*remoteexecution_pb.ExecuteResponse{
			executing(eventEncoder, "Event"),
			completed(eventEncoder, "Result"),
		}, nil
	}

	// Calls for which the scheduler reports that the action failed
	// after it started executing.
	failWith := func(s *status.Status) fakeCall {
		return func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
			return []*remoteexecution_pb.ExecuteResponse{
				executing(eventEncoder, "Event"),
				failed(s),
			}, nil
		}
	}

	// Calls that are interrupted by losing the connection with the
	// scheduler.
	connectionLost := func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
		return []*remoteexecution_pb.ExecuteResponse{
			executing(eventEncoder, "Event"),
		}, status.Error(codes.Unavailable, "Connection lost")
	}

	// Calls that fail, because the scheduler cannot be reached.
	connectionRefused := func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
		return nil, status.Error(codes.Unavailable, "Connection refused")
	}

	// Calls for which the scheduler does not know the operation.
	operationNotFound := func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
		return nil, status.Error(codes.NotFound, "Operation not found")
	}

	// Calls that fail, because no workers have connected to the
	// scheduler yet.
	noWorkers := func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
		return nil, status.Error(codes.Unavailable, "No workers exist")
	}

	t.Run("Completed", func(t *testing.T) {
		events, result, err := runAction(t.Context(), t, &fakeScheduler{
			execute: []fakeCall{succeed},
		}, newClock(t, 0), time.Minute)
		require.NoError(t, err)
		require.Equal(t, []string{"Event"}, events)
		require.Equal(t, []byte("Result"), result)
	})

	t.Run("StreamClosedWithoutResult", func(t *testing.T) {
		// A stream that ends without the action having
		// completed indicates a bug in the scheduler. It should
		// not be reported as io.EOF, which has code UNKNOWN. It
		// should not be retried either.
		events, _, err := runAction(t.Context(), t, &fakeScheduler{
			execute: []fakeCall{
				func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
					return []*remoteexecution_pb.ExecuteResponse{
						executing(eventEncoder, "Event"),
					}, nil
				},
			},
		}, newClock(t, 0), time.Minute)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Scheduler closed the stream before the action completed"), err)
		require.Equal(t, []string{"Event"}, events)
	})

	t.Run("FailedWithoutError", func(t *testing.T) {
		_, _, err := runAction(t.Context(), t, &fakeScheduler{
			execute: []fakeCall{failWith(status.New(codes.OK, ""))},
		}, newClock(t, 0), time.Minute)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Action failed, but no error was returned"), err)
	})

	t.Run("FailedWithoutRetrying", func(t *testing.T) {
		// Retrying is disabled if the duration is zero.
		failure := status.New(codes.Unavailable, "Worker disappeared")
		scheduler := &fakeScheduler{
			execute: []fakeCall{failWith(failure)},
		}
		events, _, err := runAction(t.Context(), t, scheduler, newClock(t, 0), 0)
		testutil.RequireEqualStatus(t, failure.Err(), err)
		require.Equal(t, []string{"Event"}, events)
		require.Equal(t, int32(1), scheduler.executeCalls.Load())
	})

	t.Run("FailedWithOtherError", func(t *testing.T) {
		// Running an action again is not useful if the request
		// itself is at fault.
		failure := status.New(codes.InvalidArgument, "Malformed action")
		scheduler := &fakeScheduler{
			execute: []fakeCall{failWith(failure)},
		}
		events, _, err := runAction(t.Context(), t, scheduler, newClock(t, 0), time.Minute)
		testutil.RequireEqualStatus(t, failure.Err(), err)
		require.Equal(t, []string{"Event"}, events)
		require.Equal(t, int32(1), scheduler.executeCalls.Load())
	})

	t.Run("SuccessAfterRetries", func(t *testing.T) {
		events, result, err := runAction(t.Context(), t, &fakeScheduler{
			execute: []fakeCall{
				failWith(status.New(codes.Unavailable, "Worker disappeared")),
				failWith(status.New(codes.Internal, "Worker ran out of disk space")),
				succeed,
			},
		}, newClock(t, 2), time.Minute)
		require.NoError(t, err)
		require.Equal(t, []string{"Event", "Worker disappeared", "Event", "Worker ran out of disk space", "Event"}, events)
		require.Equal(t, []byte("Result"), result)
	})

	t.Run("KeepsFailing", func(t *testing.T) {
		// The amount of time is relative to the first failure,
		// even if the action starts executing every time.
		failure := status.New(codes.Unavailable, "Worker disappeared")
		scheduler := &fakeScheduler{
			execute: []fakeCall{failWith(failure)},
		}
		_, _, err := runAction(t.Context(), t, scheduler, newClock(t, 60), time.Minute)
		testutil.RequireEqualStatus(t, failure.Err(), err)
		require.Equal(t, int32(61), scheduler.executeCalls.Load())
	})

	t.Run("SchedulerUnavailable", func(t *testing.T) {
		scheduler := &fakeScheduler{
			execute: []fakeCall{connectionRefused},
		}
		_, _, err := runAction(t.Context(), t, scheduler, newClock(t, 60), time.Minute)
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Connection refused"), err)
		require.Equal(t, int32(61), scheduler.executeCalls.Load())
	})

	t.Run("SchedulerUnavailableRepeatedly", func(t *testing.T) {
		// If the connection is lost, the client should reattach
		// to the existing operation, as opposed to executing
		// the action once more. The scheduler sends the last
		// event again, which is yielded again.
		//
		// The scheduler responding should end the outage, so
		// that the full amount of time is available for the
		// next one.
		scheduler := &fakeScheduler{
			execute: []fakeCall{connectionLost},
			waitExecution: []fakeCall{
				connectionRefused,
				connectionLost,
				connectionRefused,
				succeed,
			},
		}
		events, result, err := runAction(t.Context(), t, scheduler, newClock(t, 4), 2*time.Second)
		require.NoError(t, err)
		require.Equal(t, []string{
			"Event", "Connection lost", "Connection refused",
			"Event", "Connection lost", "Connection refused",
			"Event",
		}, events)
		require.Equal(t, []byte("Result"), result)
		require.Equal(t, int32(1), scheduler.executeCalls.Load())
		require.Equal(t, int32(4), scheduler.waitExecutionCalls.Load())
		require.Equal(t, "my-operation", scheduler.waitExecutionLastName.Load())
	})

	t.Run("OperationGone", func(t *testing.T) {
		// If the scheduler no longer knows about the operation
		// (e.g., because it restarted), the action should be
		// submitted again. As the scheduler responded, this
		// should end the outage. It may still be unavailable
		// for some time, because no workers have connected yet.
		scheduler := &fakeScheduler{
			execute:       []fakeCall{connectionLost, noWorkers, noWorkers, succeed},
			waitExecution: []fakeCall{connectionRefused, operationNotFound},
		}
		events, result, err := runAction(t.Context(), t, scheduler, newClock(t, 5), 2*time.Second)
		require.NoError(t, err)
		require.Equal(t, []string{
			"Event", "Connection lost", "Connection refused",
			"No workers exist", "No workers exist",
			"Event",
		}, events)
		require.Equal(t, []byte("Result"), result)
		require.Equal(t, int32(4), scheduler.executeCalls.Load())
		require.Equal(t, int32(2), scheduler.waitExecutionCalls.Load())
	})

	t.Run("SubmissionNotFound", func(t *testing.T) {
		// NOT_FOUND returned by Execute() is not about an
		// operation that the client tried to reattach to. It
		// should not cause the action to be submitted again.
		scheduler := &fakeScheduler{
			execute: []fakeCall{operationNotFound},
		}
		_, _, err := runAction(t.Context(), t, scheduler, newClock(t, 0), time.Minute)
		testutil.RequireEqualStatus(t, status.Error(codes.NotFound, "Operation not found"), err)
		require.Equal(t, int32(1), scheduler.executeCalls.Load())
	})

	t.Run("FailedAfterReattaching", func(t *testing.T) {
		// Once the action has failed, its operation is of no
		// use. Retrying should submit the action again.
		scheduler := &fakeScheduler{
			execute:       []fakeCall{connectionLost, succeed},
			waitExecution: []fakeCall{failWith(status.New(codes.Unavailable, "Worker disappeared"))},
		}
		events, result, err := runAction(t.Context(), t, scheduler, newClock(t, 2), time.Minute)
		require.NoError(t, err)
		require.Equal(t, []string{"Event", "Connection lost", "Event", "Worker disappeared", "Event"}, events)
		require.Equal(t, []byte("Result"), result)
		require.Equal(t, int32(2), scheduler.executeCalls.Load())
		require.Equal(t, int32(1), scheduler.waitExecutionCalls.Load())
	})

	t.Run("CanceledWhileWaiting", func(t *testing.T) {
		// If the caller cancels the action while the client
		// waits before retrying, the cancellation should be
		// reported instead of the connection being lost.
		scheduler := &fakeScheduler{
			execute: []fakeCall{connectionLost},
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctrl := gomock.NewController(t)
		mockClock := NewMockClock(ctrl)
		mockClock.EXPECT().Now().Return(time.Unix(1000, 0))
		timer := NewMockTimer(ctrl)
		mockClock.EXPECT().NewTimer(time.Second).DoAndReturn(func(d time.Duration) (clock.Timer, <-chan time.Time) {
			cancel()
			return timer, nil
		})
		timer.EXPECT().Stop().Return(true)

		_, _, err := runAction(ctx, t, scheduler, mockClock, time.Minute)
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), err)
		require.Equal(t, int32(1), scheduler.executeCalls.Load())
	})
}
