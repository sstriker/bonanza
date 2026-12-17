package analysis_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"iter"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/remoteexecution"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newTestWorkerResult creates a Result message, as returned by a
// worker, that has the provided exit code and outputs.
func newTestWorkerResult(
	exitCode int64,
	outputs model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]],
) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
	return newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ResultView] {
		return (&model_command_pb.ResultBuilder{}).
			SetExitCode(exitCode).
			SetOutputsReference(attachObject(patcher, outputs).Build()).
			Build()
	})
}

func TestComputeRawActionResultValue(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	bct := newBaseComputerTester(ctrl)

	platformPrivateKey, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	platformPKIXPublicKey, err := x509.MarshalPKIXPublicKey(platformPrivateKey.PublicKey())
	require.NoError(t, err)

	actionEncodersValue := newBuilderView[model_analysis_pb.ActionEncoders_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionEncoders_ValueBuilder {
		return (&model_analysis_pb.ActionEncoders_ValueBuilder{}).
			SetActionEncoders(protorecord.BuildRepeatedMessage[model_encoding_pb.BinaryEncoderView]())
	})
	actionEncoders, err := bct.computer.ComputeActionEncodersObject(actionEncodersValue)
	require.NoError(t, err)

	command := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.CommandView] {
		return (&model_command_pb.CommandBuilder{}).SetWorkingDirectory("work").Build()
	})
	action := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ActionView] {
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(attachObject(patcher, command).Build()).
			SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).Build()).
			Build()
	})
	newKey := func(failureDeclaration model_analysis_pb.FailureDeclaration) model_core.Message[model_analysis_pb.RawActionResult_KeyView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.RawActionResult_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RawActionResult_KeyBuilder {
			return (&model_analysis_pb.RawActionResult_KeyBuilder{}).
				SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
					SetPlatformPkixPublicKey(platformPKIXPublicKey).
					SetActionReference(attachObject(patcher, action).Build()).
					Build()).
				SetFailureDeclaration(failureDeclaration)
		})
	}

	outputs := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.OutputsView] {
		return (&model_command_pb.OutputsBuilder{}).
			SetLogs(protorecord.BuildRepeatedMessage(
				(&model_command_pb.LogBuilder{}).SetName("stdout").Build(),
			)).
			Build()
	})

	// computeWithFailureDeclaration runs
	// ComputeRawActionResultValue(), letting the action complete
	// with the provided Result, and returns whether the value was
	// tainted. The result is returned, even if it is tainted, so
	// that callers can report it.
	computeWithFailureDeclaration := func(t *testing.T, failureDeclaration model_analysis_pb.FailureDeclaration, workerResult model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]) bool {
		e := NewMockRawActionResultEnvironmentForTesting(ctrl)
		tainted := false
		e.EXPECT().TaintValue().Do(func() { tainted = true }).AnyTimes()
		e.EXPECT().GetActionEncodersValue(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(actionEncodersValue).AnyTimes()
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(actionEncoders, true).AnyTimes()
		capturer := createdObjectTreeCapturer{}
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).
			DoAndReturn(capturer.ReferenceObject).AnyTimes()
		e.EXPECT().ReportRawActionResultProgress(gomock.Any()).AnyTimes()

		bct.executionClient.EXPECT().RunAction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(
				ctx context.Context,
				platformECDHPublicKey *ecdh.PublicKey,
				action *model_executewithstorage.Action[model_core.CreatedObjectTree],
				actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
				result **model_core.Decodable[model_core.CreatedObjectTree],
				errOut *error,
			) iter.Seq[remoteexecution.ExecutionUpdate[*model_core.Decodable[model_core.CreatedObjectTree]]] {
				return func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[model_core.CreatedObjectTree]]) bool) {
					resultReference := model_core.CopyDecodable(workerResult, model_core.CreatedObjectTree(workerResult.Value))
					*result = &resultReference
				}
			})

		value, err := bct.computer.ComputeRawActionResultValue(ctx, newKey(failureDeclaration), e)
		require.NoError(t, err)
		require.True(t, model_core.Unpatch(capturer, model_core.BuildPatched(value)).Decay().Message.GetResultReference().IsSet())
		return tainted
	}
	t.Run("Tainting", func(t *testing.T) {
		// Results of commands that did not run to completion
		// are never written to the evaluation cache. Results
		// having a non-zero exit code are only written if the
		// requester reads the exit code as data.
		timedOut := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ResultView] {
			return (&model_command_pb.ResultBuilder{}).
				SetStatus(wellknown.NewStatusBuilderFromProto(status.New(codes.DeadlineExceeded, "Execution timeout reached").Proto()).Build()).
				SetOutputsReference(attachObject(patcher, outputs).Build()).
				Build()
		})
		for _, testCase := range []struct {
			failureDeclaration model_analysis_pb.FailureDeclaration
			exitCode0Tainted   bool
			exitCode1Tainted   bool
			timedOutTainted    bool
		}{
			{model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR, false, true, true},
			{model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA, false, false, true},
			{model_analysis_pb.FailureDeclaration_TEST, false, true, true},
		} {
			t.Run(testCase.failureDeclaration.String(), func(t *testing.T) {
				tainted := computeWithFailureDeclaration(t, testCase.failureDeclaration, newTestWorkerResult(0, outputs))
				require.Equal(t, testCase.exitCode0Tainted, tainted, "exit code 0")
				tainted = computeWithFailureDeclaration(t, testCase.failureDeclaration, newTestWorkerResult(1, outputs))
				require.Equal(t, testCase.exitCode1Tainted, tainted, "exit code 1")
				tainted = computeWithFailureDeclaration(t, testCase.failureDeclaration, timedOut)
				require.Equal(t, testCase.timedOutTainted, tainted, "timed out")
			})
		}
	})
}
