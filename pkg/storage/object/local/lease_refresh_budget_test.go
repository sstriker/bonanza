package local_test

import (
	"context"
	"testing"
	"time"

	"bonanza.build/pkg/storage/object/local"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTokenBucketLeaseRefreshBudget(t *testing.T) {
	ctrl := gomock.NewController(t)
	ctx := context.Background()

	// Hold a single unit of the semaphore throughout these tests.
	// Operations that are waiting should release it, meaning that
	// they can be started concurrently.
	objectStoreSemaphore := semaphore.NewWeighted(1)
	require.True(t, objectStoreSemaphore.TryAcquire(1))
	now := time.Unix(1000, 0)
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().DoAndReturn(func() time.Time { return now }).AnyTimes()
	budget := local.NewTokenBucketLeaseRefreshBudget(clock, 1000, objectStoreSemaphore)

	// acquire budget that isn't available yet, expecting it to become
	// available after a given amount of time. This returns once the
	// operation is waiting.
	acquire := func(ctx context.Context, sizeBytes int, d time.Duration, timer *MockTimer) (chan<- time.Time, <-chan error) {
		timerChannel := make(chan time.Time, 1)
		created := make(chan struct{})
		clock.EXPECT().NewTimer(d).
			Do(func(time.Duration) { close(created) }).
			Return(timer, timerChannel)
		result := make(chan error, 1)
		go func() {
			err := budget.Acquire(ctx, sizeBytes)
			objectStoreSemaphore.Release(1)
			result <- err
		}()
		<-created
		require.NoError(t, objectStoreSemaphore.Acquire(context.Background(), 1))
		return timerChannel, result
	}
	// getResult waits for an operation to complete. As it only does
	// so after acquiring the semaphore once again, it must be
	// released in the meantime.
	getResult := func(result <-chan error) error {
		objectStoreSemaphore.Release(1)
		err := <-result
		require.NoError(t, objectStoreSemaphore.Acquire(context.Background(), 1))
		return err
	}

	// Initially a second worth of data may be written. All data past
	// that should wait. Operations should wait for the ones that
	// were already waiting.
	require.NoError(t, budget.Acquire(ctx, 900))
	timer1, result1 := acquire(ctx, 300, 200*time.Millisecond, NewMockTimer(ctrl))
	timer2, result2 := acquire(ctx, 100, 300*time.Millisecond, NewMockTimer(ctrl))
	now = now.Add(200 * time.Millisecond)
	timer1 <- now
	require.NoError(t, getResult(result1))
	now = now.Add(100 * time.Millisecond)
	timer2 <- now
	require.NoError(t, getResult(result2))

	// Budget should not accumulate past a second's worth, regardless
	// of whether it is obtained by waiting or releasing it. Objects
	// that are larger than that should still be written.
	now = now.Add(time.Hour)
	budget.Release(500)
	timer3, result3 := acquire(ctx, 3000, 2*time.Second, NewMockTimer(ctrl))
	now = now.Add(2 * time.Second)
	timer3 <- now
	require.NoError(t, getResult(result3))

	// If an operation is canceled, its budget should become
	// available to others.
	canceledCtx, cancel := context.WithCancel(ctx)
	canceledTimer := NewMockTimer(ctrl)
	canceledTimer.EXPECT().Stop().Return(true)
	_, result4 := acquire(canceledCtx, 700, 700*time.Millisecond, canceledTimer)
	cancel()
	testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), getResult(result4))
	timer5, result5 := acquire(ctx, 200, 200*time.Millisecond, NewMockTimer(ctrl))

	// Budget that is released should be used by operations that are
	// started afterwards.
	budget.Release(150)
	timer6, result6 := acquire(ctx, 50, 100*time.Millisecond, NewMockTimer(ctrl))
	now = now.Add(200 * time.Millisecond)
	timer6 <- now
	require.NoError(t, getResult(result6))
	timer5 <- now
	require.NoError(t, getResult(result5))
}
