package scheduler_test

import (
	"context"
	"crypto/aes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/crypto"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	"bonanza.build/pkg/scheduler"
	"bonanza.build/pkg/scheduler/invocation"

	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"

	"go.uber.org/mock/gomock"
)

var buildQueueConfigurationForTesting = scheduler.InMemoryBuildQueueConfiguration{
	ExecutionUpdateInterval:           time.Minute,
	OperationWithNoWaitersTimeout:     time.Minute,
	PlatformQueueWithNoWorkersTimeout: 15 * time.Minute,
	BusyWorkerSynchronizationInterval: 10 * time.Second,
	GetIdleWorkerSynchronizationInterval: func() time.Duration {
		return time.Minute
	},
	WorkerTaskRetryCount:                  9,
	WorkerDisappearedRetryCount:           2,
	WorkerWithNoSynchronizationsTimeout:   time.Minute,
	VerificationPrivateKeyRefreshInterval: time.Hour,
}

// fakeExecuteServer is a minimal implementation of
// Execution_ExecuteServer that only provides a context. Sending
// responses is not expected to occur.
type fakeExecuteServer struct {
	grpc.ServerStream
	ctx context.Context
}

func (s fakeExecuteServer) Context() context.Context {
	return s.ctx
}

func (fakeExecuteServer) Send(*remoteexecution_pb.ExecuteResponse) error {
	panic("Send() should not be called")
}

// channelExecuteServer is an implementation of Execution_ExecuteServer
// that forwards any responses to a channel, so that tests can observe
// how execution progresses.
type channelExecuteServer struct {
	grpc.ServerStream
	ctx       context.Context
	responses chan<- *remoteexecution_pb.ExecuteResponse
}

func (s channelExecuteServer) Context() context.Context {
	return s.ctx
}

func (s channelExecuteServer) Send(response *remoteexecution_pb.ExecuteResponse) error {
	s.responses <- response
	return nil
}

// synchronizeIdleWorker lets a worker announce itself to the scheduler,
// including the round trip that is needed to compute the verification
// zeros for its public key. The resulting request is returned, so that
// it can be altered to perform subsequent synchronizations.
func synchronizeIdleWorker(ctx context.Context, t *testing.T, buildQueue *scheduler.InMemoryBuildQueue, privateKey *ecdh.PrivateKey, pkixPublicKey []byte, hostname string) *remoteworker_pb.SynchronizeRequest {
	request := remoteworker_pb.SynchronizeRequest_builder{
		WorkerId: map[string]string{
			"hostname": hostname,
		},
		PublicKeys: []*remoteworker_pb.SynchronizeRequest_PublicKey{
			remoteworker_pb.SynchronizeRequest_PublicKey_builder{
				PkixPublicKey: pkixPublicKey,
			}.Build(),
		},
		CurrentState: remoteworker_pb.CurrentState_builder{
			Idle: &emptypb.Empty{},
		}.Build(),
		PreferBeingIdle: true,
	}.Build()

	// The first call lacks verification zeros, meaning the
	// scheduler should provide a public key to compute them.
	response, err := buildQueue.Synchronize(ctx, request)
	require.NoError(t, err)
	verificationPKIXPublicKeys := response.GetDesiredState().GetVerifyingPublicKeys().GetVerificationPkixPublicKeys()
	require.Len(t, verificationPKIXPublicKeys, 1)
	verificationPublicKey, err := crypto.ParsePKIXECDHPublicKey(verificationPKIXPublicKeys[0])
	require.NoError(t, err)
	sharedSecret, err := privateKey.ECDH(verificationPublicKey)
	require.NoError(t, err)
	blockCipher, err := aes.NewCipher(sharedSecret)
	require.NoError(t, err)
	verificationZeros := make([]byte, aes.BlockSize)
	blockCipher.Encrypt(verificationZeros, verificationZeros)
	request.GetPublicKeys()[0].SetVerificationZeros(verificationZeros)

	// The second call should register the worker.
	response, err = buildQueue.Synchronize(ctx, request)
	require.NoError(t, err)
	require.True(t, response.GetDesiredState().HasIdle())
	return request
}

func TestInMemoryBuildQueueExecuteAfterWorkersDisappeared(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().Return(time.Unix(1000, 0))
	actionRouter := NewMockActionRouter(ctrl)
	buildQueue := scheduler.NewInMemoryBuildQueue(
		clock,
		uuid.NewRandom,
		random.CryptoThreadSafeGenerator,
		&buildQueueConfigurationForTesting,
		actionRouter,
	)

	privateKey, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	pkixPublicKey, err := x509.MarshalPKIXPublicKey(privateKey.PublicKey())
	require.NoError(t, err)

	// Let a worker for a platform that is not predeclared connect
	// to the scheduler. This causes a platform queue to be created
	// containing a single size class queue.
	clock.EXPECT().Now().Return(time.Unix(1001, 0)).Times(2)
	synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey, "worker123")

	// Let the worker disappear for long enough that both the worker
	// and its size class queue get removed. Execution requests for
	// the platform should be rejected as if the platform queue
	// never existed. This used to cause an out of bounds access, as
	// the platform queue was left behind without any size classes.
	action := encryptedaction_pb.Action_builder{
		PlatformPkixPublicKey: pkixPublicKey,
	}.Build()
	initialSizeClassSelector := NewMockSelector(ctrl)
	actionRouter.EXPECT().RouteAction(gomock.Any(), testutil.EqProto(t, action)).Return(nil, initialSizeClassSelector, nil)
	clock.EXPECT().Now().Return(time.Unix(3000, 0))
	initialSizeClassSelector.EXPECT().Abandoned()

	testutil.RequirePrefixedStatus(
		t,
		status.Error(codes.FailedPrecondition, "No workers exist for PKIX public key "),
		buildQueue.Execute(
			remoteexecution_pb.ExecuteRequest_builder{
				Action: action,
			}.Build(),
			fakeExecuteServer{ctx: ctx},
		),
	)

	// The worker should be able to reconnect, causing the platform
	// queue to be recreated.
	clock.EXPECT().Now().Return(time.Unix(3001, 0)).Times(2)
	synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey, "worker123")
}

func TestInMemoryBuildQueueWorkerDisappearedWhileExecuting(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	// The scheduler only needs to observe time progressing between
	// steps. Never let timers used to send periodic updates to the
	// client expire.
	var now atomic.Int64
	now.Store(1000)
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().DoAndReturn(func() time.Time {
		return time.Unix(now.Load(), 0)
	}).AnyTimes()
	timer := NewMockTimer(ctrl)
	timer.EXPECT().Stop().Return(true).AnyTimes()
	clock.EXPECT().NewTimer(gomock.Any()).Return(timer, nil).AnyTimes()

	actionRouter := NewMockActionRouter(ctrl)
	buildQueue := scheduler.NewInMemoryBuildQueue(
		clock,
		uuid.NewRandom,
		random.CryptoThreadSafeGenerator,
		&buildQueueConfigurationForTesting,
		actionRouter,
	)

	privateKey, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	pkixPublicKey, err := x509.MarshalPKIXPublicKey(privateKey.PublicKey())
	require.NoError(t, err)
	action := encryptedaction_pb.Action_builder{
		PlatformPkixPublicKey: pkixPublicKey,
	}.Build()
	invocationKey, err := invocation.NewKey(util.Must(anypb.New(&emptypb.Empty{})))
	require.NoError(t, err)

	// execute an action, returning the responses that the client
	// receives and the error with which the call terminates. If no
	// learner is provided, the action is expected to be
	// deduplicated against a task that is already in flight.
	execute := func(learner *MockLearner) (<-chan *remoteexecution_pb.ExecuteResponse, <-chan error) {
		initialSizeClassSelector := NewMockSelector(ctrl)
		actionRouter.EXPECT().RouteAction(gomock.Any(), testutil.EqProto(t, action)).
			Return([]invocation.Key{invocationKey}, initialSizeClassSelector, nil)
		if learner == nil {
			initialSizeClassSelector.EXPECT().Abandoned()
		} else {
			initialSizeClassSelector.EXPECT().Select([]uint32{0}).
				Return(0, time.Minute, time.Hour, learner)
		}
		responses := make(chan *remoteexecution_pb.ExecuteResponse, 10)
		errs := make(chan error, 1)
		go func() {
			errs <- buildQueue.Execute(
				remoteexecution_pb.ExecuteRequest_builder{
					Action: action,
				}.Build(),
				channelExecuteServer{ctx: ctx, responses: responses},
			)
		}()
		return responses, errs
	}

	// startTask lets a new worker connect to the scheduler and
	// requires that it is instructed to execute a task.
	startTask := func(hostname string) (*remoteworker_pb.SynchronizeRequest, *remoteworker_pb.DesiredState_Executing) {
		request := synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey, hostname)
		request.SetPreferBeingIdle(false)
		response, err := buildQueue.Synchronize(ctx, request)
		require.NoError(t, err)
		require.True(t, response.GetDesiredState().HasExecuting())
		return request, response.GetDesiredState().GetExecuting()
	}

	synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey, "initial")

	t.Run("Success", func(t *testing.T) {
		// Start executing an action on a worker.
		learner := NewMockLearner(ctrl)
		responses, errs := execute(learner)
		queued := <-responses
		require.True(t, queued.HasQueued())
		request1, task1 := startTask("worker1")
		testutil.RequireEqualProto(t, action, task1.GetAction())
		require.True(t, (<-responses).HasExecuting())

		// Progress reported by the worker should be forwarded
		// to the client.
		progressEvent := encryptedaction_pb.Event_builder{Ciphertext: []byte("Progress")}.Build()
		request1.SetCurrentState(remoteworker_pb.CurrentState_builder{
			Executing: remoteworker_pb.CurrentState_Executing_builder{
				TaskUuid: task1.GetTaskUuid(),
				Event:    progressEvent,
			}.Build(),
		}.Build())
		_, err := buildQueue.Synchronize(ctx, request1)
		require.NoError(t, err)
		testutil.RequireEqualProto(t, progressEvent, (<-responses).GetExecuting().GetLastEvent())

		// If the worker disappears, the client should merely
		// observe that the same operation is queued once again.
		// Another worker should be able to pick it up.
		now.Add(61)
		request2 := synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey, "worker2")
		requeued := <-responses
		require.True(t, requeued.HasQueued())
		require.Equal(t, queued.GetName(), requeued.GetName())
		request2.SetPreferBeingIdle(false)
		response2, err := buildQueue.Synchronize(ctx, request2)
		require.NoError(t, err)
		testutil.RequireEqualProto(t, task1, response2.GetDesiredState().GetExecuting())
		require.True(t, (<-responses).HasExecuting())

		// Clients that start waiting for the task now should
		// not receive progress reported by the first worker.
		dedupResponses, dedupErrs := execute(nil)
		executing := <-dedupResponses
		require.Equal(t, queued.GetName(), executing.GetName())
		require.True(t, executing.HasExecuting())
		require.Nil(t, executing.GetExecuting().GetLastEvent())

		// If the original worker returns, it should be
		// instructed to stop. Its results should be ignored.
		request1.SetCurrentState(remoteworker_pb.CurrentState_builder{
			Executing: remoteworker_pb.CurrentState_Executing_builder{
				TaskUuid: task1.GetTaskUuid(),
			}.Build(),
		}.Build())
		response1, err := buildQueue.Synchronize(ctx, request1)
		require.NoError(t, err)
		require.True(t, response1.GetDesiredState().HasIdle())
		request1.SetPreferBeingIdle(true)
		request1.SetCurrentState(remoteworker_pb.CurrentState_builder{
			Completed: remoteworker_pb.CurrentState_Completed_builder{
				TaskUuid: task1.GetTaskUuid(),
				Event:    encryptedaction_pb.Event_builder{Ciphertext: []byte("Stale")}.Build(),
				Result:   remoteworker_pb.CurrentState_Completed_SUCCEEDED,
			}.Build(),
		}.Build())
		response1, err = buildQueue.Synchronize(ctx, request1)
		require.NoError(t, err)
		require.True(t, response1.GetDesiredState().HasIdle())

		// Completion on the second worker should be reported to
		// the client.
		completionEvent := encryptedaction_pb.Event_builder{Ciphertext: []byte("Completed")}.Build()
		learner.EXPECT().Succeeded(gomock.Any(), []uint32{0})
		request2.SetPreferBeingIdle(true)
		request2.SetCurrentState(remoteworker_pb.CurrentState_builder{
			Completed: remoteworker_pb.CurrentState_Completed_builder{
				TaskUuid: task1.GetTaskUuid(),
				Event:    completionEvent,
				Result:   remoteworker_pb.CurrentState_Completed_SUCCEEDED,
			}.Build(),
		}.Build())
		_, err = buildQueue.Synchronize(ctx, request2)
		require.NoError(t, err)
		for _, clientResponses := range []<-chan *remoteexecution_pb.ExecuteResponse{responses, dedupResponses} {
			completed := <-clientResponses
			require.True(t, completed.HasCompleted())
			testutil.RequireEqualProto(t, completionEvent, completed.GetCompleted().GetCompletionEvent())
		}
		require.NoError(t, <-errs)
		require.NoError(t, <-dedupErrs)
	})

	t.Run("RetryLimit", func(t *testing.T) {
		// Actions that keep on taking down workers should not
		// be retried indefinitely.
		learner := NewMockLearner(ctrl)
		responses, errs := execute(learner)
		for _, hostname := range []string{"crash1", "crash2", "crash3"} {
			require.True(t, (<-responses).HasQueued())
			startTask(hostname)
			require.True(t, (<-responses).HasExecuting())

			if hostname == "crash3" {
				learner.EXPECT().Abandoned()
			}
			now.Add(61)
			synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey, "observer")
		}
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Internal, "Attempted to execute task 3 times, but workers disappeared while it was executing. This task may cause worker {\"hostname\":\"crash3\"} to crash."),
			<-errs,
		)
		require.Empty(t, responses)
	})
}
