package analysis

import (
	"context"
	"fmt"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/storage/object"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (baseComputer[TReference, TMetadata]) ComputeActionResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.ActionResult_KeyView, TReference], e ActionResultEnvironment[TReference, TMetadata]) (PatchedActionResultValue[TMetadata], error) {
	// Reject requests that don't declare how failures are treated
	// before executing anything. The declaration is part of the key
	// of RawActionResult, which uses it to determine whether its
	// value may be cached.
	failureDeclaration := key.Message.GetFailureDeclaration()
	switch failureDeclaration {
	case model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR,
		model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA,
		model_analysis_pb.FailureDeclaration_TEST:
	default:
		return PatchedActionResultValue[TMetadata]{}, fmt.Errorf("invalid failure declaration %s", failureDeclaration)
	}

	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	rawActionResultValue := e.GetRawActionResultValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.RawActionResult_KeyBuilder {
			return (&model_analysis_pb.RawActionResult_KeyBuilder{}).
				SetExecuteRequest(model_core.Patch(e, model_core.Nested(key, key.Message.GetExecuteRequest())).Merge(patcher)).
				SetFailureDeclaration(failureDeclaration)
		}),
	)
	if !gotActionEncoders || !rawActionResultValue.IsSet() {
		return PatchedActionResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	actionResultValue, failure, err := getActionResultValue(ctx, actionEncoders, rawActionResultValue, failureDeclaration, e)
	if err != nil {
		return PatchedActionResultValue[TMetadata]{}, err
	}
	if failure != nil {
		return PatchedActionResultValue[TMetadata]{}, failure.Err()
	}
	return actionResultValue, nil
}

// getActionResultValue computes the value of ActionResult from a value
// of RawActionResult: the exit code and the outputs of the action. As
// ActionResult is the only function that depends on RawActionResult,
// this is the identity of the value of RawActionResult. If the action
// did not complete successfully, its status is returned instead, unless
// it is a test that timed out. The value then has timed_out set.
func getActionResultValue[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	actionEncoders *ActionEncoders[TReference, TMetadata],
	rawActionResultValue model_core.Message[model_analysis_pb.RawActionResult_ValueView, TReference],
	failureDeclaration model_analysis_pb.FailureDeclaration,
	capturer model_core.ExistingObjectCapturer[TReference, TMetadata],
) (PatchedActionResultValue[TMetadata], *status.Status, error) {
	result, err := model_parser.Dereference(
		ctx,
		actionEncoders.Readers.CommandResult,
		model_core.Nested(rawActionResultValue, rawActionResultValue.Message.GetResultReference()),
	)
	if err != nil {
		return PatchedActionResultValue[TMetadata]{}, nil, fmt.Errorf("failed to read completion event: %w", err)
	}
	// Only report timeouts of tests as values. Other requesters
	// cannot mistake a timed out action for one that completed.
	timedOut := false
	if failure := status.FromProto(result.Message.GetStatus().ToProto()); failure.Err() != nil {
		if failureDeclaration != model_analysis_pb.FailureDeclaration_TEST || failure.Code() != codes.DeadlineExceeded {
			return PatchedActionResultValue[TMetadata]{}, failure, nil
		}
		timedOut = true
	}
	outputsReference := model_core.Patch(capturer, model_core.Nested(result, result.Message.GetOutputsReference()))
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.ActionResult_ValueBuilder{}).
			SetExitCode(result.Message.GetExitCode()).
			SetOutputsReference(outputsReference.Message).
			SetTimedOut(timedOut),
		outputsReference.Patcher,
	), nil, nil
}

// ActionResultEnvironmentForTesting is used to generate mocks for unit
// testing ComputeActionResultValue().
type ActionResultEnvironmentForTesting ActionResultEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
