package analysis

import (
	"context"
	"fmt"
	"sort"
	"strings"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
)

func (baseComputer[TReference, TMetadata]) ComputeRegisteredRepoPlatformValue(ctx context.Context, key model_analysis_pb.RegisteredRepoPlatform_KeyView, e RegisteredRepoPlatformEnvironment[TReference, TMetadata]) (PatchedRegisteredRepoPlatformValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedRegisteredRepoPlatformValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Repo platforms are declared by the user through the
	// --repo_platform command line flag, and are sorted by name.
	// None of them are built in.
	name := key.GetName()
	repoPlatforms := buildSpecification.Message.GetRepoPlatforms()
	index, ok := sort.Find(
		repoPlatforms.Len(),
		func(i int) int { return strings.Compare(name, repoPlatforms.At(i).GetName()) },
	)
	if !ok {
		return PatchedRegisteredRepoPlatformValue[TMetadata]{}, fmt.Errorf("repo platform %#v is not declared; use --repo_platform=%s to declare it", name, name)
	}
	repoPlatform := repoPlatforms.At(index).GetRepoPlatform()

	// TODO: Run commands of repo platforms that have a container
	// image in that image, with the environment variables of
	// RepoPlatformEnvironmentVariables. Until then, a repo platform
	// with a container image can't have workers, as commands would
	// observe the root directory of the worker as opposed to the
	// image.
	if repoPlatform.GetContainerImage().IsSet() && len(repoPlatform.GetExecPkixPublicKey()) > 0 {
		return PatchedRegisteredRepoPlatformValue[TMetadata]{}, fmt.Errorf("repo platform %#[1]v has a container image and a PKIX public key; running commands in the image of a repo platform is not supported yet, remove --repo_platform_exec_pkix_public_key=%[1]s to resolve paths in the image without running commands", name)
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
			model_core.Patch(e, model_core.Nested(buildSpecification, repoPlatform)).Merge(patcher),
		),
		patcher,
	), nil
}

// getRepoEnvironmentVariables returns the environment variables of
// module extensions and repository rules of a repo platform as a map.
// String templates contained in their values are expanded, using the
// stable input root path of the repo platform as the absolute path of
// the input root. This path is only obtained if any of the values
// actually reference it.
func getRepoEnvironmentVariables[TReference any](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_command_pb.EnvironmentVariableListView]],
	environmentVariables model_core.Message[model_analysis_pb.RepoPlatformEnvironmentVariables_ValueView, TReference],
	getInputRootAbsolutePath func() (string, error),
) (map[string]string, error) {
	environment := map[string]string{}
	var errIter error
	for environmentVariable := range btree.AllLeaves(ctx, reader, model_core.Nested(environmentVariables, environmentVariables.Message.GetEnvironmentVariables()), &errIter) {
		name := environmentVariable.Message.GetName()
		value, err := model_command.ExpandStringTemplate(environmentVariable.Message.GetValue(), getInputRootAbsolutePath)
		if err != nil {
			return nil, fmt.Errorf("environment variable %#v: %w", name, err)
		}
		environment[name] = value
	}
	if errIter != nil {
		return nil, errIter
	}
	return environment, nil
}

// RegisteredRepoPlatformEnvironmentForTesting is used to generate
// mocks for testing ComputeRegisteredRepoPlatformValue().
type RegisteredRepoPlatformEnvironmentForTesting RegisteredRepoPlatformEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
