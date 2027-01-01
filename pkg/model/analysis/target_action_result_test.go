package analysis_test

import (
	"context"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestTargetActionResult(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	t.Run("ExecutionTimeout", func(t *testing.T) {
		// The action should be executed with the timeout that is
		// configured for actions of targets.
		e := NewMockTargetActionResultEnvironmentForTesting(ctrl)
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
				return model_core.CreatedObjectTree(createdObject), nil
			}).
			AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).
			AnyTimes()
		e.EXPECT().GetTargetActionValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.TargetAction_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetAction_ValueBuilder {
				return (&model_analysis_pb.TargetAction_ValueBuilder{}).
					SetDefinition((&model_analysis_pb.TargetActionDefinitionBuilder{}).
						SetPlatformPkixPublicKey([]byte("public key")).
						Build())
			}))
		e.EXPECT().GetTargetActionCommandValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.TargetActionCommand_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetActionCommand_ValueBuilder {
				return (&model_analysis_pb.TargetActionCommand_ValueBuilder{}).
					SetCommandReference(attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.CommandView] {
						return (&model_command_pb.CommandBuilder{}).SetWorkingDirectory("pkg").Build()
					})).Build())
			}))
		e.EXPECT().GetTargetActionInputRootValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.TargetActionInputRoot_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetActionInputRoot_ValueBuilder {
				return (&model_analysis_pb.TargetActionInputRoot_ValueBuilder{}).
					SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).Build())
			}))
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(bct.newActionEncoders(), true)
		e.EXPECT().GetDirectoryAccessParametersObject(eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{}, true)
		e.EXPECT().GetTargetActionExecutionTimeoutValue(eqKey(&model_analysis_pb.TargetActionExecutionTimeout_KeyBuilder{})).
			Return(newBuilderView[model_analysis_pb.TargetActionExecutionTimeout_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetActionExecutionTimeout_ValueBuilder {
				return (&model_analysis_pb.TargetActionExecutionTimeout_ValueBuilder{}).
					SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(7200).Build())
			}))
		e.EXPECT().GetSuccessfulActionResultValue(gomock.Any()).
			DoAndReturn(func(key model_core.PatchedMessage[*model_analysis_pb.SuccessfulActionResult_KeyBuilder, model_core.CreatedObjectTree]) model_core.Message[model_analysis_pb.SuccessfulActionResult_ValueView, model_core.CreatedObjectTree] {
				key.Patcher.SortAndSetReferences()
				executeRequest := testBuilderView[model_analysis_pb.SuccessfulActionResult_KeyView](key.Message).GetExecuteRequest()
				require.Equal(t, 2*time.Hour, executeRequest.GetExecutionTimeout().ToProto().AsDuration())
				return model_core.Message[model_analysis_pb.SuccessfulActionResult_ValueView, model_core.CreatedObjectTree]{}
			})

		_, err := bct.computer.ComputeTargetActionResultValue(
			ctx,
			newBuilderView[model_analysis_pb.TargetActionResult_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetActionResult_KeyBuilder {
				return (&model_analysis_pb.TargetActionResult_KeyBuilder{}).
					SetId((&model_analysis_pb.TargetActionIdBuilder{}).
						SetTarget((&model_analysis_pb.TargetIdBuilder{}).SetLabel("@@example+//:target").Build()).
						Build())
			}),
			e,
		)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}
