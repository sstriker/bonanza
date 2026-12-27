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
	buildqueuestate_pb "bonanza.build/pkg/proto/buildqueuestate"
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
	"google.golang.org/protobuf/proto"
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
func synchronizeIdleWorker(ctx context.Context, t *testing.T, buildQueue *scheduler.InMemoryBuildQueue, privateKey *ecdh.PrivateKey, pkixPublicKey []byte) *remoteworker_pb.SynchronizeRequest {
	request := remoteworker_pb.SynchronizeRequest_builder{
		WorkerId: map[string]string{
			"hostname": "worker123",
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
	synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey)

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
	synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey)
}

func TestInMemoryBuildQueueErrors(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	// Never let timers used to send periodic updates to the client
	// expire.
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().Return(time.Unix(1000, 0)).AnyTimes()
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
	invocationKey, err := invocation.NewKey(util.Must(anypb.New(&emptypb.Empty{})))
	require.NoError(t, err)

	// execute a unique action, returning the responses that the
	// client receives and the error with which the call
	// terminates. If no learner is provided, no workers are
	// expected to exist.
	execute := func(ctx context.Context, nonce string, learner *MockLearner) (<-chan *remoteexecution_pb.ExecuteResponse, <-chan error) {
		action := encryptedaction_pb.Action_builder{
			PlatformPkixPublicKey: pkixPublicKey,
			Nonce:                 []byte(nonce),
		}.Build()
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

	// Errors that prevent an operation from being created or that
	// terminate the stream are returned as errors of the RPC.
	t.Run("NoWorkersAfterStartup", func(t *testing.T) {
		// Clients may connect to a scheduler that just started
		// before workers do, which is a transient error.
		responses, errs := execute(ctx, "NoWorkersAfterStartup", nil)
		testutil.RequirePrefixedStatus(t, status.Error(codes.Unavailable, "No workers exist for PKIX public key "), <-errs)
		require.Empty(t, responses)
	})

	synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey)

	t.Run("UnknownOperation", func(t *testing.T) {
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.NotFound, "Operation with name \"nonexistent\" not found"),
			buildQueue.WaitExecution(
				remoteexecution_pb.WaitExecutionRequest_builder{
					Name: "nonexistent",
				}.Build(),
				fakeExecuteServer{ctx: ctx},
			),
		)
	})

	t.Run("ClientCanceled", func(t *testing.T) {
		ctxWithCancel, cancel := context.WithCancel(ctx)
		responses, errs := execute(ctxWithCancel, "ClientCanceled", NewMockLearner(ctrl))
		require.True(t, (<-responses).HasQueued())
		cancel()
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), <-errs)
	})

	// Failures of tasks are outcomes of execution, which are
	// reported as part of the ExecuteResponse. This also applies
	// to failures having code UNAVAILABLE, which clients would
	// otherwise not be able to distinguish from losing the
	// connection with the scheduler.
	t.Run("OperationKilled", func(t *testing.T) {
		learner := NewMockLearner(ctrl)
		responses, errs := execute(ctx, "OperationKilled", learner)
		queued := <-responses
		require.True(t, queued.HasQueued())

		killStatus := status.New(codes.Unavailable, "Operation was killed").Proto()
		learner.EXPECT().Abandoned()
		_, err := buildQueue.KillOperations(ctx, buildqueuestate_pb.KillOperationsRequest_builder{
			Filter: buildqueuestate_pb.KillOperationsRequest_Filter_builder{
				OperationName: proto.String(queued.GetName()),
			}.Build(),
			Status: killStatus,
		}.Build())
		require.NoError(t, err)
		failed := remoteexecution_pb.ExecuteResponse_builder{
			Name:   queued.GetName(),
			Failed: killStatus,
		}.Build()
		require.NoError(t, <-errs)
		testutil.RequireEqualProto(t, failed, <-responses)

		// Clients that reattach to the operation should
		// receive the same response.
		waitResponses := make(chan *remoteexecution_pb.ExecuteResponse, 1)
		require.NoError(t, buildQueue.WaitExecution(
			remoteexecution_pb.WaitExecutionRequest_builder{
				Name: queued.GetName(),
			}.Build(),
			channelExecuteServer{ctx: ctx, responses: waitResponses},
		))
		testutil.RequireEqualProto(t, failed, <-waitResponses)
	})
}

func TestInMemoryBuildQueueWorkerDisappeared(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	// Let time only progress when requested. Never let timers used
	// to send periodic updates to the client expire.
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
	invocationKey, err := invocation.NewKey(util.Must(anypb.New(&emptypb.Empty{})))
	require.NoError(t, err)

	// execute a unique action, returning the queued response that
	// the client receives, a channel for subsequent responses and
	// the error with which the call terminates.
	execute := func(nonce string, learner *MockLearner) (*remoteexecution_pb.ExecuteResponse, <-chan *remoteexecution_pb.ExecuteResponse, <-chan error) {
		action := encryptedaction_pb.Action_builder{
			PlatformPkixPublicKey: pkixPublicKey,
			Nonce:                 []byte(nonce),
		}.Build()
		initialSizeClassSelector := NewMockSelector(ctrl)
		actionRouter.EXPECT().RouteAction(gomock.Any(), testutil.EqProto(t, action)).
			Return([]invocation.Key{invocationKey}, initialSizeClassSelector, nil)
		initialSizeClassSelector.EXPECT().Select([]uint32{0}).
			Return(0, time.Minute, time.Hour, learner)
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
		queued := <-responses
		require.True(t, queued.HasQueued())
		return queued, responses, errs
	}

	workerRequest := synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey)

	// Clients should be able to tell that executing the action
	// again may succeed if the worker executing it disappeared.
	t.Run("WorkerDisappearedWhileExecuting", func(t *testing.T) {
		learner := NewMockLearner(ctrl)
		queued, responses, errs := execute("WorkerDisappearedWhileExecuting", learner)

		workerRequest.SetPreferBeingIdle(false)
		response, err := buildQueue.Synchronize(ctx, workerRequest)
		require.NoError(t, err)
		require.True(t, response.GetDesiredState().HasExecuting())
		require.True(t, (<-responses).HasExecuting())

		// Let the worker not synchronize for more than a
		// minute. Any call into the scheduler should cause the
		// worker to be removed.
		learner.EXPECT().Abandoned()
		now.Add(61)
		_, err = buildQueue.ListPlatformQueues(ctx, &emptypb.Empty{})
		require.NoError(t, err)
		require.NoError(t, <-errs)
		testutil.RequireEqualProto(t, remoteexecution_pb.ExecuteResponse_builder{
			Name: queued.GetName(),
			Failed: util.Must(
				status.New(codes.Unavailable, "Worker {\"hostname\":\"worker123\"} disappeared while task was executing").
					WithDetails(&remoteexecution_pb.WorkerDisappeared{}),
			).Proto(),
		}.Build(), <-responses)
	})

	// Other failures having code UNAVAILABLE should not have the
	// detail attached. As the only worker disappeared, the platform
	// queue gets removed as well.
	t.Run("WorkersDisappearedWhileQueued", func(t *testing.T) {
		learner := NewMockLearner(ctrl)
		queued, responses, errs := execute("WorkersDisappearedWhileQueued", learner)

		learner.EXPECT().Abandoned()
		now.Add(15*60 + 1)
		_, err := buildQueue.ListPlatformQueues(ctx, &emptypb.Empty{})
		require.NoError(t, err)
		require.NoError(t, <-errs)
		testutil.RequireEqualProto(t, remoteexecution_pb.ExecuteResponse_builder{
			Name:   queued.GetName(),
			Failed: status.New(codes.Unavailable, "Workers for this public key and size class disappeared while task was queued").Proto(),
		}.Build(), <-responses)
	})
}
