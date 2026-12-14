package scheduler_test

import (
	"context"
	"crypto/aes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"testing"
	"time"

	"bonanza.build/pkg/crypto"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	"bonanza.build/pkg/scheduler"

	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

// synchronizeIdleWorker lets a worker announce itself to the scheduler,
// including the round trip that is needed to compute the verification
// zeros for its public key.
func synchronizeIdleWorker(ctx context.Context, t *testing.T, buildQueue *scheduler.InMemoryBuildQueue, privateKey *ecdh.PrivateKey, pkixPublicKey []byte) {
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

// disconnectingExecuteServer is an implementation of
// Execution_ExecuteServer that captures the first response that is
// sent, and subsequently lets Execute() return by failing the call.
type disconnectingExecuteServer struct {
	grpc.ServerStream
	ctx       context.Context
	responses []*remoteexecution_pb.ExecuteResponse
}

func (s *disconnectingExecuteServer) Context() context.Context {
	return s.ctx
}

func (s *disconnectingExecuteServer) Send(response *remoteexecution_pb.ExecuteResponse) error {
	s.responses = append(s.responses, response)
	return status.Error(codes.Canceled, "Client disconnected")
}

func TestInMemoryBuildQueueExecuteAffinityKey(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().Return(time.Unix(1000, 0)).AnyTimes()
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
	synchronizeIdleWorker(ctx, t, buildQueue, privateKey, pkixPublicKey)

	execute := func(action *encryptedaction_pb.Action, affinityKey []byte) string {
		server := &disconnectingExecuteServer{ctx: ctx}
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Canceled, "Client disconnected"),
			buildQueue.Execute(
				remoteexecution_pb.ExecuteRequest_builder{
					Action:      action,
					AffinityKey: affinityKey,
				}.Build(),
				server,
			),
		)
		require.Len(t, server.responses, 1)
		return server.responses[0].GetName()
	}

	t.Run("WithAffinityKey", func(t *testing.T) {
		// An affinity key provided by the client should be
		// stored in the task.
		action := encryptedaction_pb.Action_builder{
			PlatformPkixPublicKey: pkixPublicKey,
			Ciphertext:            []byte("Action 1"),
		}.Build()
		initialSizeClassSelector := NewMockSelector(ctrl)
		actionRouter.EXPECT().RouteAction(gomock.Any(), testutil.EqProto(t, action)).Return(nil, initialSizeClassSelector, nil)
		initialSizeClassLearner := NewMockLearner(ctrl)
		initialSizeClassSelector.EXPECT().Select([]uint32{0}).Return(0, 30*time.Second, time.Minute, initialSizeClassLearner)

		operationName := execute(action, []byte("affinity key 1"))
		require.Equal(t, []byte("affinity key 1"), buildQueue.GetOperationAffinityKeyForTesting(operationName))

		// A subsequent request for the same action carrying a
		// different affinity key should be deduplicated against
		// the existing task. The affinity key has no effect on
		// deduplication, and the original key is retained.
		initialSizeClassSelector = NewMockSelector(ctrl)
		actionRouter.EXPECT().RouteAction(gomock.Any(), testutil.EqProto(t, action)).Return(nil, initialSizeClassSelector, nil)
		initialSizeClassSelector.EXPECT().Abandoned()

		require.Equal(t, operationName, execute(action, []byte("affinity key 2")))
		require.Equal(t, []byte("affinity key 1"), buildQueue.GetOperationAffinityKeyForTesting(operationName))
	})

	t.Run("WithoutAffinityKey", func(t *testing.T) {
		action := encryptedaction_pb.Action_builder{
			PlatformPkixPublicKey: pkixPublicKey,
			Ciphertext:            []byte("Action 2"),
		}.Build()
		initialSizeClassSelector := NewMockSelector(ctrl)
		actionRouter.EXPECT().RouteAction(gomock.Any(), testutil.EqProto(t, action)).Return(nil, initialSizeClassSelector, nil)
		initialSizeClassLearner := NewMockLearner(ctrl)
		initialSizeClassSelector.EXPECT().Select([]uint32{0}).Return(0, 30*time.Second, time.Minute, initialSizeClassLearner)

		operationName := execute(action, nil)
		require.Empty(t, buildQueue.GetOperationAffinityKeyForTesting(operationName))
	})
}
