package analysis

import (
	"context"
	"crypto/ecdh"
	"iter"

	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/remoteexecution"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maximumActionAttempts is the number of times an action is executed
// if the workers executing it keep disappearing. Workers may disappear
// for reasons unrelated to the action, such as being scaled down.
// However, the action may also be what causes them to crash, in which
// case executing it again does not help.
const maximumActionAttempts = 4

// runActionWithRetries is like Client.RunAction(), except that the
// action is executed again if the worker executing it disappeared.
// Updates are yielded together with the number of the attempt to which
// they belong, starting at one. The first update of every subsequent
// attempt indicates that the action is queued, so that the caller can
// report that the action is being retried.
func runActionWithRetries[TAction, TEvent, TResult any](
	ctx context.Context,
	client remoteexecution.Client[TAction, TEvent, TResult],
	platformECDHPublicKey *ecdh.PublicKey,
	action TAction,
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	result *TResult,
	errOut *error,
) iter.Seq2[uint32, remoteexecution.ExecutionUpdate[TEvent]] {
	return func(yield func(uint32, remoteexecution.ExecutionUpdate[TEvent]) bool) {
		for attempt := uint32(1); ; attempt++ {
			var noResult TResult
			*result = noResult
			*errOut = nil
			for update := range client.RunAction(ctx, platformECDHPublicKey, action, actionAdditionalData, result, errOut) {
				if !yield(attempt, update) {
					return
				}
			}
			if !remoteexecution.IsWorkerDisappeared(*errOut) {
				return
			}
			if attempt >= maximumActionAttempts {
				// Don't propagate the details of the
				// original error, so that callers don't
				// retry the action once more.
				*errOut = status.Errorf(codes.Unavailable, "Gave up after %d attempts: %s", attempt, status.Convert(*errOut).Message())
				return
			}
			if !yield(attempt+1, remoteexecution.ExecutionUpdate[TEvent]{Stage: remoteexecution.ExecutionStageQueued}) {
				return
			}
		}
	}
}

// newExecutionProgress converts an update yielded by
// runActionWithRetries() to the progress that functions executing
// actions report.
func newExecutionProgress[TEvent any](attempt uint32, update remoteexecution.ExecutionUpdate[TEvent]) *model_analysis_pb.ExecutionProgressBuilder {
	stage := model_analysis_pb.ExecutionProgress_QUEUED
	switch update.Stage {
	case remoteexecution.ExecutionStageExecuting:
		stage = model_analysis_pb.ExecutionProgress_EXECUTING
	case remoteexecution.ExecutionStageSchedulerUnavailable:
		stage = model_analysis_pb.ExecutionProgress_SCHEDULER_UNAVAILABLE
	}
	return (&model_analysis_pb.ExecutionProgressBuilder{}).
		SetStage(stage).
		SetAttempt(attempt)
}
