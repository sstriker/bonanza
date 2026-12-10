package analysis

import (
	"context"
	"strings"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
)

func (baseComputer[TReference, TMetadata]) ComputeRegisteredRepoPlatformEnvironmentVariableValue(ctx context.Context, key model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_KeyView, e RegisteredRepoPlatformEnvironmentVariableEnvironment[TReference, TMetadata]) (PatchedRegisteredRepoPlatformEnvironmentVariableValue[TMetadata], error) {
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	repoPlatform := e.GetRegisteredRepoPlatformValue(&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{})
	if !gotActionEncoders || !repoPlatform.IsSet() {
		return PatchedRegisteredRepoPlatformEnvironmentVariableValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	name := key.GetName()
	environmentVariable, err := btree.Find(
		ctx,
		actionEncoders.Readers.CommandEnvironmentVariableList,
		model_core.Nested(repoPlatform, repoPlatform.Message.GetRepoPlatform().GetEnvironmentVariables()),
		model_command.EnvironmentVariableListSummarizer,
		func(leaf model_command_pb.EnvironmentVariableView) int {
			return strings.Compare(name, leaf.GetName())
		},
		func(firstName string) int {
			return strings.Compare(name, firstName)
		},
	)
	if err != nil {
		return PatchedRegisteredRepoPlatformEnvironmentVariableValue[TMetadata]{}, err
	}
	if !environmentVariable.IsSet() {
		// The repo platform has no such environment variable.
		// Return an empty value, so that changes to other
		// environment variables don't cause this value to
		// change.
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder{}), nil
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder{}).SetEnvironmentVariable(
			model_core.Patch(e, environmentVariable).Merge(patcher),
		),
		patcher,
	), nil
}

// RegisteredRepoPlatformEnvironmentVariableEnvironmentForTesting is
// used to generate mocks for testing
// ComputeRegisteredRepoPlatformEnvironmentVariableValue().
type RegisteredRepoPlatformEnvironmentVariableEnvironmentForTesting RegisteredRepoPlatformEnvironmentVariableEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
