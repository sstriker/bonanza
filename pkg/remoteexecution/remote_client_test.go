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
// behaviour is provided by the test. If WaitExecution() is called more
// often than the number of calls provided, the last one is repeated.
type fakeScheduler struct {
	remoteexecution_pb.UnimplementedExecutionServer

	sharedSecret  []byte
	execute       fakeCall
	waitExecution []fakeCall

	eventEncoder          atomic.Pointer[encryptedaction.EventEncoder]
	executeCalls          atomic.Int32
	waitExecutionCalls    atomic.Int32
	waitExecutionLastName atomic.Value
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
	s.executeCalls.Add(1)
	eventEncoder := encryptedaction.NewEventEncoder(in.GetAction(), s.sharedSecret)
	s.eventEncoder.Store(eventEncoder)
	return sendResponses(s.execute, eventEncoder, out)
}

func (s *fakeScheduler) WaitExecution(in *remoteexecution_pb.WaitExecutionRequest, out remoteexecution_pb.Execution_WaitExecutionServer) error {
	s.waitExecutionLastName.Store(in.GetName())
	i := min(int(s.waitExecutionCalls.Add(1)), len(s.waitExecution)) - 1
	return sendResponses(s.waitExecution[i], s.eventEncoder.Load(), out)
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
	// Reports of the scheduler being unavailable are returned as
	// "Unavailable".
	runAction := func(ctx context.Context, t *testing.T, scheduler *fakeScheduler, clock clock.Clock) ([]string, []byte, error) {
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
			if update.Stage == remoteexecution.ExecutionStageSchedulerUnavailable {
				events = append(events, "Unavailable")
			}
		}
		return events, result, errResult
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

	t.Run("Completed", func(t *testing.T) {
		events, result, err := runAction(t.Context(), t, &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
					completed(eventEncoder, "Result"),
				}, nil
			},
		}, NewMockClock(gomock.NewController(t)))
		require.NoError(t, err)
		require.Equal(t, []string{"Event"}, events)
		require.Equal(t, []byte("Result"), result)
	})

	t.Run("StreamClosedWithoutResult", func(t *testing.T) {
		// A stream that ends without the action having
		// completed indicates a bug in the scheduler. It should
		// not be reported as io.EOF, which has code UNKNOWN.
		events, _, err := runAction(t.Context(), t, &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
				}, nil
			},
		}, NewMockClock(gomock.NewController(t)))
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Scheduler closed the stream before the action completed"), err)
		require.Equal(t, []string{"Event"}, events)
	})

	t.Run("UnknownStage", func(t *testing.T) {
		// Responses having a stage that the client does not
		// know should not be skipped, as the client cannot
		// tell whether the action has finished.
		events, _, err := runAction(t.Context(), t, &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
					remoteexecution_pb.ExecuteResponse_builder{
						Name: "my-operation",
					}.Build(),
					completed(eventEncoder, "Result"),
				}, nil
			},
		}, NewMockClock(gomock.NewController(t)))
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Scheduler sent a response with an unknown stage"), err)
		require.Equal(t, []string{"Event"}, events)
	})

	t.Run("Failed", func(t *testing.T) {
		// If the scheduler reports that the action failed, the
		// status should be returned as is, including its
		// details. These allow callers to determine whether
		// the action may be executed again. Even though the
		// status has code UNAVAILABLE, the client should not
		// attempt to reattach.
		failure := util.Must(status.New(codes.Unavailable, "Worker disappeared while task was executing").WithDetails(&remoteexecution_pb.WorkerDisappeared{}))
		scheduler := &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
					failed(failure),
				}, nil
			},
		}
		events, _, err := runAction(t.Context(), t, scheduler, NewMockClock(gomock.NewController(t)))
		testutil.RequireEqualStatus(t, failure.Err(), err)
		require.True(t, remoteexecution.IsWorkerDisappeared(err))
		require.Equal(t, []string{"Event"}, events)
		require.Equal(t, int32(0), scheduler.waitExecutionCalls.Load())
	})

	t.Run("FailedWithoutError", func(t *testing.T) {
		_, _, err := runAction(t.Context(), t, &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					failed(status.New(codes.OK, "")),
				}, nil
			},
		}, NewMockClock(gomock.NewController(t)))
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Action failed, but no error was returned"), err)
	})

	t.Run("Reattach", func(t *testing.T) {
		// If the connection is lost, the client should keep on
		// trying to reattach to the existing operation, as
		// opposed to executing the action once more. This
		// should be reported to the caller. The scheduler
		// sends the last event again, which is yielded again.
		// The connection may be lost more than once.
		scheduler := &fakeScheduler{
			execute: connectionLost,
			waitExecution: []fakeCall{
				connectionRefused,
				connectionLost,
				func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
					return []*remoteexecution_pb.ExecuteResponse{
						executing(eventEncoder, "Event"),
						completed(eventEncoder, "Result"),
					}, nil
				},
			},
		}
		ctrl := gomock.NewController(t)
		mockClock := NewMockClock(ctrl)
		mockClock.EXPECT().Now().Return(time.Unix(1000, 0)).Times(3)
		timerChannel := make(chan time.Time, 1)
		timerChannel <- time.Unix(1001, 0)
		mockClock.EXPECT().NewTimer(time.Second).Return(NewMockTimer(ctrl), timerChannel)

		events, result, err := runAction(t.Context(), t, scheduler, mockClock)
		require.NoError(t, err)
		require.Equal(t, []string{"Event", "Unavailable", "Event", "Unavailable", "Event"}, events)
		require.Equal(t, []byte("Result"), result)
		require.Equal(t, int32(1), scheduler.executeCalls.Load())
		require.Equal(t, int32(3), scheduler.waitExecutionCalls.Load())
		require.Equal(t, "my-operation", scheduler.waitExecutionLastName.Load())
	})

	t.Run("ConnectionLostBeforeQueued", func(t *testing.T) {
		// If the connection is lost before the scheduler has
		// named the operation, the client should submit the
		// action again. The scheduler deduplicates it against
		// any task that was created by the first attempt.
		var executeCalls atomic.Int32
		scheduler := &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				if executeCalls.Add(1) == 1 {
					return connectionRefused(eventEncoder)
				}
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
					completed(eventEncoder, "Result"),
				}, nil
			},
		}
		mockClock := NewMockClock(gomock.NewController(t))
		mockClock.EXPECT().Now().Return(time.Unix(1000, 0))

		events, result, err := runAction(t.Context(), t, scheduler, mockClock)
		require.NoError(t, err)
		require.Equal(t, []string{"Unavailable", "Event"}, events)
		require.Equal(t, []byte("Result"), result)
		require.Equal(t, int32(2), scheduler.executeCalls.Load())
		require.Equal(t, int32(0), scheduler.waitExecutionCalls.Load())
	})

	t.Run("OperationGone", func(t *testing.T) {
		// If the scheduler no longer knows about the operation
		// (e.g., because it restarted), the action should be
		// submitted again.
		var executeCalls atomic.Int32
		scheduler := &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				if executeCalls.Add(1) == 1 {
					return connectionLost(eventEncoder)
				}
				return []*remoteexecution_pb.ExecuteResponse{
					completed(eventEncoder, "Result"),
				}, nil
			},
			waitExecution: []fakeCall{
				func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
					return nil, status.Error(codes.NotFound, "Operation not found")
				},
			},
		}
		mockClock := NewMockClock(gomock.NewController(t))
		mockClock.EXPECT().Now().Return(time.Unix(1000, 0))

		events, result, err := runAction(t.Context(), t, scheduler, mockClock)
		require.NoError(t, err)
		require.Equal(t, []string{"Event", "Unavailable"}, events)
		require.Equal(t, []byte("Result"), result)
		require.Equal(t, int32(2), scheduler.executeCalls.Load())
		require.Equal(t, int32(1), scheduler.waitExecutionCalls.Load())
	})

	t.Run("SubmissionNotFound", func(t *testing.T) {
		// NOT_FOUND returned by Execute() should not cause the
		// action to be submitted again.
		var executeCalls atomic.Int32
		scheduler := &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				if executeCalls.Add(1) == 1 {
					return connectionRefused(eventEncoder)
				}
				return nil, status.Error(codes.NotFound, "Platform not found")
			},
		}
		mockClock := NewMockClock(gomock.NewController(t))
		mockClock.EXPECT().Now().Return(time.Unix(1000, 0))

		_, _, err := runAction(t.Context(), t, scheduler, mockClock)
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Connection refused"), err)
		require.Equal(t, int32(2), scheduler.executeCalls.Load())
	})

	t.Run("SchedulerUnavailable", func(t *testing.T) {
		// Attempts to reattach should be made once per second,
		// and stop after 90 seconds.
		scheduler := &fakeScheduler{
			execute:       connectionLost,
			waitExecution: []fakeCall{connectionRefused},
		}
		ctrl := gomock.NewController(t)
		mockClock := NewMockClock(ctrl)
		now := time.Unix(1000, 0)
		mockClock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
		mockClock.EXPECT().NewTimer(time.Second).DoAndReturn(func(d time.Duration) (clock.Timer, <-chan time.Time) {
			now = now.Add(d)
			timerChannel := make(chan time.Time, 1)
			timerChannel <- now
			return NewMockTimer(ctrl), timerChannel
		}).Times(90)

		_, _, err := runAction(t.Context(), t, scheduler, mockClock)
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Connection lost"), err)
		require.Equal(t, int32(91), scheduler.waitExecutionCalls.Load())
	})

	t.Run("CanceledWhileReattaching", func(t *testing.T) {
		// If the caller cancels the action while the client
		// attempts to reattach, the cancellation should be
		// reported instead of the connection being lost.
		scheduler := &fakeScheduler{
			execute:       connectionLost,
			waitExecution: []fakeCall{connectionRefused},
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctrl := gomock.NewController(t)
		mockClock := NewMockClock(ctrl)
		mockClock.EXPECT().Now().Return(time.Unix(1000, 0)).Times(2)
		timer := NewMockTimer(ctrl)
		mockClock.EXPECT().NewTimer(time.Second).DoAndReturn(func(d time.Duration) (clock.Timer, <-chan time.Time) {
			cancel()
			return timer, nil
		})
		timer.EXPECT().Stop().Return(true)

		_, _, err := runAction(ctx, t, scheduler, mockClock)
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), err)
		require.Equal(t, int32(1), scheduler.waitExecutionCalls.Load())
	})

	t.Run("OtherError", func(t *testing.T) {
		// Errors other than losing the connection should not
		// cause the client to reattach.
		scheduler := &fakeScheduler{
			execute: func(eventEncoder *encryptedaction.EventEncoder) ([]*remoteexecution_pb.ExecuteResponse, error) {
				return []*remoteexecution_pb.ExecuteResponse{
					executing(eventEncoder, "Event"),
				}, status.Error(codes.Internal, "Scheduler failure")
			},
		}
		_, _, err := runAction(t.Context(), t, scheduler, NewMockClock(gomock.NewController(t)))
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Scheduler failure"), err)
		require.Equal(t, int32(0), scheduler.waitExecutionCalls.Load())
	})
}
