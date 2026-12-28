package analysis

import (
	"context"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoEnvironmentVariableValue(ctx context.Context, key model_analysis_pb.RepoEnvironmentVariable_KeyView, e RepoEnvironmentVariableEnvironment[TReference, TMetadata]) (PatchedRepoEnvironmentVariableValue[TMetadata], error) {
	repoPlatformName := key.GetRepoPlatformName()
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	repoPlatformValue := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(repoPlatformName))
	if !gotActionEncoders || !repoPlatformValue.IsSet() {
		return PatchedRepoEnvironmentVariableValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	name := key.GetEnvironmentVariableName()
	findEnvironmentVariable := func(environmentVariables model_core.Message[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView], TReference]) (model_core.Message[model_command_pb.EnvironmentVariableView, TReference], error) {
		return btree.Find(
			ctx,
			actionEncoders.Readers.CommandEnvironmentVariableList,
			environmentVariables,
			model_command.EnvironmentVariableListSummarizer,
			func(leaf model_command_pb.EnvironmentVariableView) int {
				return strings.Compare(name, leaf.GetName())
			},
			func(firstName string) int {
				return strings.Compare(name, firstName)
			},
		)
	}
	repoPlatform := repoPlatformValue.Message.GetRepoPlatform()
	environmentVariable, err := findEnvironmentVariable(model_core.Nested(repoPlatformValue, repoPlatform.GetEnvironmentVariables()))
	if err != nil {
		return PatchedRepoEnvironmentVariableValue[TMetadata]{}, err
	}
	if !environmentVariable.IsSet() && repoPlatform.GetContainerImage().IsSet() {
		// The environment variable is not provided through
		// --repo_platform_env. Fall back to the one stored in
		// the configuration of the container image, and then to
		// the one provided through --repo_env. Only request the
		// configuration in this case, so that variables
		// provided through --repo_platform_env don't depend on
		// the image.
		imageConfig, err := getRepoPlatformImageConfig(e, repoPlatformName, repoPlatform)
		if err != nil {
			return PatchedRepoEnvironmentVariableValue[TMetadata]{}, err
		}
		environmentVariable, err = findEnvironmentVariable(model_core.Nested(imageConfig, imageConfig.Message.GetEnvironmentVariables()))
		if err != nil {
			return PatchedRepoEnvironmentVariableValue[TMetadata]{}, err
		}
		if !environmentVariable.IsSet() {
			environmentVariable, err = findEnvironmentVariable(model_core.Nested(repoPlatformValue, repoPlatform.GetDefaultEnvironmentVariables()))
			if err != nil {
				return PatchedRepoEnvironmentVariableValue[TMetadata]{}, err
			}
		}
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
