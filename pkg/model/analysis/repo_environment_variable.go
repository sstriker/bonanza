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

func (baseComputer[TReference, TMetadata]) ComputeRepoEnvironmentVariableValue(ctx context.Context, key model_analysis_pb.RepoEnvironmentVariable_KeyView, e RepoEnvironmentVariableEnvironment[TReference, TMetadata]) (PatchedRepoEnvironmentVariableValue[TMetadata], error) {
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	repoPlatform := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(key.GetRepoPlatformName()))
	if !gotActionEncoders || !repoPlatform.IsSet() {
		return PatchedRepoEnvironmentVariableValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	name := key.GetEnvironmentVariableName()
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
		return PatchedRepoEnvironmentVariableValue[TMetadata]{}, err
	}
	if !environmentVariable.IsSet() {
		// The repo platform has no such environment variable.
		// Return an empty value, so that changes to other
		// environment variables don't cause this value to
		// change.
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{}), nil
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{}).SetValue(
			model_core.Patch(e, model_core.Nested(environmentVariable, environmentVariable.Message.GetValue())).Merge(patcher),
		),
		patcher,
	), nil
}

// RepoEnvironmentVariableEnvironmentForTesting is used to generate
// mocks for testing ComputeRepoEnvironmentVariableValue().
type RepoEnvironmentVariableEnvironmentForTesting RepoEnvironmentVariableEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
