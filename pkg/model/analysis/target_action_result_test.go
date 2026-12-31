package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestTargetActionResultExecutionTimeout(t *testing.T) {
	// The timeout and platform of the action should be part of the
	// request that is sent to the scheduler.
	//
	// The objects containing the command and input root don't matter,
	// so let these refer to an arbitrary object.
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	id := (&model_analysis_pb.TargetActionIdBuilder{}).
		SetLabel("@@main+//:target").
		SetActionId([]byte("out")).
		Build()
	e := NewMockTargetActionResultEnvironmentForTesting(ctrl)
	e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
		DoAndReturn(createdObjectTreeCapturer{}.CaptureCreatedObject)
	e.EXPECT().CaptureExistingObject(gomock.Any()).
		DoAndReturn(createdObjectTreeCapturer{}.CaptureExistingObject).
		AnyTimes()
	e.EXPECT().GetTargetActionValue(gomock.Any()).
		Return(testMessageBuilderView[model_analysis_pb.TargetAction_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetAction_ValueBuilder{}).
			SetDefinition((&model_analysis_pb.TargetActionDefinitionBuilder{}).
				SetPlatformPkixPublicKey([]byte("key")).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(7200).Build()).Build()))))
	e.EXPECT().GetTargetActionCommandValue(gomock.Any()).
		Return(newBuilderView[model_analysis_pb.TargetActionCommand_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetActionCommand_ValueBuilder {
			return (&model_analysis_pb.TargetActionCommand_ValueBuilder{}).
				SetCommandReference(newTestConfigurationReference(patcher))
		}))
	e.EXPECT().GetTargetActionInputRootValue(gomock.Any()).
		Return(newBuilderView[model_analysis_pb.TargetActionInputRoot_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetActionInputRoot_ValueBuilder {
			return (&model_analysis_pb.TargetActionInputRoot_ValueBuilder{}).
				SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).
					SetReference(newTestConfigurationReference(patcher)).Build())
		}))
	e.EXPECT().GetActionEncodersObject(gomock.Any()).Return(bct.newActionEncoders(), true)
	e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
		Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{}, true)
	e.EXPECT().GetActionCredentialHostsValue(gomock.Any()).
		Return(testMessageBuilderView[model_analysis_pb.ActionCredentialHosts_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.ActionCredentialHosts_ValueBuilder{})))
	e.EXPECT().GetSuccessfulActionResultValue(gomock.Any()).
		DoAndReturn(func(key model_core.PatchedMessage[*model_analysis_pb.SuccessfulActionResult_KeyBuilder, model_core.CreatedObjectTree]) model_core.Message[model_analysis_pb.SuccessfulActionResult_ValueView, model_core.CreatedObjectTree] {
			key.Patcher.SortAndSetReferences()
			executeRequest := testBuilderView[model_analysis_pb.SuccessfulActionResult_KeyView](key.Message).GetExecuteRequest()
			require.Equal(t, int64(7200), executeRequest.GetExecutionTimeout().GetSeconds())
			require.Equal(t, []byte("key"), executeRequest.GetPlatformPkixPublicKey())
			return model_core.Message[model_analysis_pb.SuccessfulActionResult_ValueView, model_core.CreatedObjectTree]{}
		})

	_, err := bct.computer.ComputeTargetActionResultValue(
		ctx,
		testMessageBuilderView[model_analysis_pb.TargetActionResult_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			(&model_analysis_pb.TargetActionResult_KeyBuilder{}).SetId(id),
		)),
		e,
	)
	require.Equal(t, evaluation.ErrMissingDependency, err)
}
