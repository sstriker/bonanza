package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestActionResult(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	actionEncoders := util.Must(bct.computer.ComputeActionEncodersObject(
		model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			testBuilderView[model_analysis_pb.ActionEncoders_ValueView](&model_analysis_pb.ActionEncoders_ValueBuilder{}),
		),
	))
	outputs := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.OutputsView] {
		return (&model_command_pb.OutputsBuilder{}).
			SetLogs(protorecord.BuildRepeatedMessage(
				(&model_command_pb.LogBuilder{}).SetName("stdout").Build(),
			)).
			Build()
	})

	// newEnvironmentForRawKey returns an environment in which
	// executing the action yields a result with a given status and
	// exit code, if the key of RawActionResult matches.
	newEnvironmentForRawKey := func(rawKey gomock.Matcher, s *status.Status, exitCode int64) *MockActionResultEnvironmentForTesting {
		e := NewMockActionResultEnvironmentForTesting(ctrl)
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).
			AnyTimes()
		e.EXPECT().GetActionEncodersObject(gomock.Any()).Return(actionEncoders, true)
		result := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ResultView] {
			return (&model_command_pb.ResultBuilder{}).
				SetStatus(wellknown.NewStatusBuilderFromProto(s.Proto()).Build()).
				SetExitCode(exitCode).
				SetOutputsReference(attachObject(patcher, outputs).Build()).
				Build()
		})
		e.EXPECT().GetRawActionResultValue(rawKey).Return(testMessageBuilderView[model_analysis_pb.RawActionResult_ValueView](
			newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RawActionResult_ValueBuilder {
				return (&model_analysis_pb.RawActionResult_ValueBuilder{}).
					SetResultReference(attachObject(patcher, result).Build())
			}),
		))
		return e
	}
	newEnvironment := func(s *status.Status, exitCode int64) *MockActionResultEnvironmentForTesting {
		return newEnvironmentForRawKey(gomock.Any(), s, exitCode)
	}
	compute := func(e *MockActionResultEnvironmentForTesting, failureDeclaration model_analysis_pb.FailureDeclaration) (model_analysis_pb.ActionResult_ValueView, error) {
		value, err := bct.computer.ComputeActionResultValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.ActionResult_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
				(&model_analysis_pb.ActionResult_KeyBuilder{}).
					SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
						SetPlatformPkixPublicKey([]byte("public key")).Build()).
					SetFailureDeclaration(failureDeclaration),
			)),
			e,
		)
		if err != nil {
			return model_analysis_pb.ActionResult_ValueView{}, err
		}
		return model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(value)).Decay().Message, nil
	}

	t.Run("UnspecifiedFailureDeclaration", func(t *testing.T) {
		// Requests that don't declare how failures are
		// treated should be rejected before anything is
		// executed. The mock has no expectations, meaning
		// that requesting any dependency fails the test.
		_, err := compute(NewMockActionResultEnvironmentForTesting(ctrl), model_analysis_pb.FailureDeclaration_FAILURE_DECLARATION_UNSPECIFIED)
		require.EqualError(t, err, "invalid failure declaration FAILURE_DECLARATION_UNSPECIFIED")
	})

	t.Run("Success", func(t *testing.T) {
		value, err := compute(newEnvironment(status.New(codes.OK, ""), 0), model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR)
		require.NoError(t, err)
		require.Equal(t, int64(0), value.GetExitCode())
		require.False(t, value.GetTimedOut())
		require.True(t, value.GetOutputsReference().IsSet())
	})

	t.Run("NonZeroExitCode", func(t *testing.T) {
		// Actions that complete with a non-zero exit code
		// should yield a value, so that requesters reading the
		// exit code as data can inspect it.
		value, err := compute(newEnvironment(status.New(codes.OK, ""), 1), model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA)
		require.NoError(t, err)
		require.Equal(t, int64(1), value.GetExitCode())
		require.False(t, value.GetTimedOut())
	})

	t.Run("TimeoutNotTest", func(t *testing.T) {
		// Unless the action is a test, actions that time out
		// should yield an error, so that requesters can't
		// mistake them for actions that completed.
		for _, failureDeclaration := range []model_analysis_pb.FailureDeclaration{
			model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR,
			model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA,
		} {
			_, err := compute(newEnvironment(status.New(codes.DeadlineExceeded, "Execution timeout reached"), 0), failureDeclaration)
			testutil.RequireEqualStatus(t, status.Error(codes.DeadlineExceeded, "Execution timeout reached"), err)
		}
	})

	t.Run("TimeoutTest", func(t *testing.T) {
		// Tests that time out should be reported as values,
		// giving access to the outputs captured up to that
		// point.
		value, err := compute(newEnvironment(status.New(codes.DeadlineExceeded, "Execution timeout reached"), 0), model_analysis_pb.FailureDeclaration_TEST)
		require.NoError(t, err)
		require.True(t, value.GetTimedOut())
		require.True(t, value.GetOutputsReference().IsSet())
	})

	t.Run("OtherFailureTest", func(t *testing.T) {
		// Other failures to execute tests should not be
		// suppressed.
		_, err := compute(newEnvironment(status.New(codes.Internal, "Worker crashed"), 0), model_analysis_pb.FailureDeclaration_TEST)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Worker crashed"), err)
	})

	t.Run("FailureDeclarationForwarded", func(t *testing.T) {
		// The failure declaration determines whether
		// RawActionResult may write results of failed commands
		// to the evaluation cache. It should be forwarded.
		for _, failureDeclaration := range []model_analysis_pb.FailureDeclaration{
			model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR,
			model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA,
			model_analysis_pb.FailureDeclaration_TEST,
		} {
			t.Run(failureDeclaration.String(), func(t *testing.T) {
				e := newEnvironmentForRawKey(
					eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RawActionResult_KeyBuilder {
						return (&model_analysis_pb.RawActionResult_KeyBuilder{}).
							SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
								SetPlatformPkixPublicKey([]byte("public key")).Build()).
							SetFailureDeclaration(failureDeclaration)
					}),
					status.New(codes.OK, ""),
					0,
				)
				_, err := compute(e, failureDeclaration)
				require.NoError(t, err)
			})
		}
	})
}
