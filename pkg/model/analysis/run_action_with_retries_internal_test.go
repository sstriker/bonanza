package analysis

import (
	"context"
	"crypto/ecdh"
	"iter"
	"testing"

	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"
	"bonanza.build/pkg/remoteexecution"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeExecutionClient is an implementation of remoteexecution.Client
// that lets every call to RunAction() report that the action is
// executing, followed by the next outcome in a list.
type fakeExecutionClient struct {
	outcomes []error
	calls    int
}

func (c *fakeExecutionClient) RunAction(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action string, actionAdditionalData *encryptedaction_pb.Action_AdditionalData, result *string, errOut *error) iter.Seq[remoteexecution.ExecutionUpdate[string]] {
	outcome := c.outcomes[c.calls]
	c.calls++
	return func(yield func(remoteexecution.ExecutionUpdate[string]) bool) {
		if !yield(remoteexecution.ExecutionUpdate[string]{
			Stage:    remoteexecution.ExecutionStageExecuting,
			Event:    "event",
			HasEvent: true,
		}) {
			*errOut = status.Error(codes.Canceled, "Caller canceled iteration of execution updates")
			return
		}
		if outcome != nil {
			*errOut = outcome
			return
		}
		*result = action + " result"
	}
}

type attemptUpdate struct {
	attempt uint32
	stage   remoteexecution.ExecutionStage
}

func TestRunActionWithRetries(t *testing.T) {
	errWorkerDisappeared := util.Must(
		status.New(codes.Unavailable, "Worker disappeared").
			WithDetails(&remoteexecution_pb.WorkerDisappeared{}),
	).Err()

	// runAction runs an action through runActionWithRetries(),
	// returning the updates that were yielded.
	runAction := func(client *fakeExecutionClient, result *string, errOut *error) []attemptUpdate {
		var updates []attemptUpdate
		for attempt, update := range runActionWithRetries[string, string, string](t.Context(), client, nil, "action", nil, result, errOut) {
			updates = append(updates, attemptUpdate{attempt: attempt, stage: update.Stage})
		}
		return updates
	}

	t.Run("SuccessAfterRetries", func(t *testing.T) {
		client := &fakeExecutionClient{
			outcomes: []error{errWorkerDisappeared, errWorkerDisappeared, nil},
		}
		var result string
		var err error
		updates := runAction(client, &result, &err)
		require.NoError(t, err)
		require.Equal(t, "action result", result)
		require.Equal(t, 3, client.calls)
		require.Equal(t, []attemptUpdate{
			{1, remoteexecution.ExecutionStageExecuting},
			{2, remoteexecution.ExecutionStageQueued},
			{2, remoteexecution.ExecutionStageExecuting},
			{3, remoteexecution.ExecutionStageQueued},
			{3, remoteexecution.ExecutionStageExecuting},
		}, updates)
	})

	t.Run("GiveUp", func(t *testing.T) {
		// If workers keep disappearing, the action may be
		// what causes them to crash. The error that is
		// returned should not carry the detail, so that
		// callers don't execute the action again.
		client := &fakeExecutionClient{
			outcomes: []error{errWorkerDisappeared, errWorkerDisappeared, errWorkerDisappeared, errWorkerDisappeared},
		}
		result := "stale result"
		var err error
		updates := runAction(client, &result, &err)
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Gave up after 4 attempts: Worker disappeared"), err)
		require.False(t, remoteexecution.IsWorkerDisappeared(err))
		require.Empty(t, result)
		require.Equal(t, 4, client.calls)
		require.Len(t, updates, 7)
	})

	t.Run("OtherError", func(t *testing.T) {
		// Errors without the detail should be returned as is,
		// even if they have the same code.
		client := &fakeExecutionClient{
			outcomes: []error{status.Error(codes.Unavailable, "Worker rejected the action")},
		}
		var result string
		var err error
		runAction(client, &result, &err)
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Worker rejected the action"), err)
		require.Equal(t, 1, client.calls)
	})

	t.Run("CallerStops", func(t *testing.T) {
		// If the caller stops iterating, the action should not
		// be executed again.
		client := &fakeExecutionClient{
			outcomes: []error{errWorkerDisappeared},
		}
		var result string
		var err error
		for attempt := range runActionWithRetries[string, string, string](t.Context(), client, nil, "action", nil, &result, &err) {
			if attempt > 1 {
				break
			}
		}
		require.Equal(t, 1, client.calls)
	})
}

func TestNewExecutionProgress(t *testing.T) {
	for _, tc := range []struct {
		stage    remoteexecution.ExecutionStage
		expected model_analysis_pb.ExecutionProgress_Stage
	}{
		{remoteexecution.ExecutionStageQueued, model_analysis_pb.ExecutionProgress_QUEUED},
		{remoteexecution.ExecutionStageExecuting, model_analysis_pb.ExecutionProgress_EXECUTING},
		{remoteexecution.ExecutionStageSchedulerUnavailable, model_analysis_pb.ExecutionProgress_SCHEDULER_UNAVAILABLE},
	} {
		protorecordtest.RequireEqualBuilders(
			t,
			(&model_analysis_pb.ExecutionProgressBuilder{}).
				SetStage(tc.expected).
				SetAttempt(3),
			newExecutionProgress(3, remoteexecution.ExecutionUpdate[string]{Stage: tc.stage}),
		)
	}
}
