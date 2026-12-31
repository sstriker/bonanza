package analysis

import (
	"context"
	"errors"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoPlatformImagePathTypeValue(ctx context.Context, key model_analysis_pb.RepoPlatformImagePathType_KeyView, e RepoPlatformImagePathTypeEnvironment[TReference, TMetadata]) (PatchedRepoPlatformImagePathTypeValue[TMetadata], error) {
	imagePath := e.GetRepoPlatformImagePathValue(
		(&model_analysis_pb.RepoPlatformImagePath_KeyBuilder{}).
			SetRepoPlatformName(key.GetRepoPlatformName()).
			SetPath(key.GetPath()),
	)
	if !imagePath.IsSet() {
		return PatchedRepoPlatformImagePathTypeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	var pathType model_analysis_pb.RepoPlatformImagePathType_Value_Type
	switch imagePath.Message.WhichNode() {
	case model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case:
		pathType = model_analysis_pb.RepoPlatformImagePathType_Value_NONEXISTENT
	case model_analysis_pb.RepoPlatformImagePath_Value_Directory_case,
		model_analysis_pb.RepoPlatformImagePath_Value_SandboxDirectory_case:
		pathType = model_analysis_pb.RepoPlatformImagePathType_Value_DIRECTORY
	case model_analysis_pb.RepoPlatformImagePath_Value_File_case:
		if imagePath.Message.GetFile().GetIsExecutable() {
			pathType = model_analysis_pb.RepoPlatformImagePathType_Value_EXECUTABLE_FILE
		} else {
			pathType = model_analysis_pb.RepoPlatformImagePathType_Value_FILE
		}
	case model_analysis_pb.RepoPlatformImagePath_Value_SandboxDevice_case:
		pathType = model_analysis_pb.RepoPlatformImagePathType_Value_FILE
	default:
		return PatchedRepoPlatformImagePathTypeValue[TMetadata]{}, errors.New("unknown node type")
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RepoPlatformImagePathType_ValueBuilder{}).SetType(pathType),
	), nil
}

// RepoPlatformImagePathTypeEnvironmentForTesting is used to generate
// mocks for testing ComputeRepoPlatformImagePathTypeValue().
type RepoPlatformImagePathTypeEnvironmentForTesting RepoPlatformImagePathTypeEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
