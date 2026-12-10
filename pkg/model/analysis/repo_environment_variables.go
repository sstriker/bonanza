package analysis

import (
	"context"
	"fmt"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoEnvironmentVariablesValue(ctx context.Context, key model_analysis_pb.RepoEnvironmentVariables_KeyView, e RepoEnvironmentVariablesEnvironment[TReference, TMetadata]) (PatchedRepoEnvironmentVariablesValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedRepoEnvironmentVariablesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// The environment variables are provided by the client
	// through --repo_env. They don't depend on the repo platform,
	// so that module extensions and repository rules can read them
	// without one being provided.
	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RepoEnvironmentVariables_ValueBuilder{}).SetEnvironmentVariables(
			model_core.Patch(e, model_core.Nested(buildSpecification, buildSpecification.Message.GetRepoEnvironmentVariables())).Merge(patcher),
		),
		patcher,
	), nil
}

// getRepoEnvironmentVariables returns the environment variables of
// module extensions and repository rules as a map. String templates
// contained in their values are expanded, using the stable input root
// path of the repo platform as the absolute path of the input root.
// This path is only obtained if any of the values actually reference
// it.
func getRepoEnvironmentVariables[TReference any](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_command_pb.EnvironmentVariableListView]],
	repoEnvironmentVariables model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, TReference],
	getInputRootAbsolutePath func() (string, error),
) (map[string]string, error) {
	environment := map[string]string{}
	var errIter error
	for environmentVariable := range btree.AllLeaves(ctx, reader, model_core.Nested(repoEnvironmentVariables, repoEnvironmentVariables.Message.GetEnvironmentVariables()), &errIter) {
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
