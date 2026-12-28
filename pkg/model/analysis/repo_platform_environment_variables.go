package analysis

import (
	"context"
	"iter"

	"bonanza.build/pkg/encoding/protorecord"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
)

func (c *baseComputer[TReference, TMetadata]) ComputeRepoPlatformEnvironmentVariablesValue(ctx context.Context, key model_analysis_pb.RepoPlatformEnvironmentVariables_KeyView, e RepoPlatformEnvironmentVariablesEnvironment[TReference, TMetadata]) (PatchedRepoPlatformEnvironmentVariablesValue[TMetadata], error) {
	repoPlatformName := key.GetRepoPlatformName()
	repoPlatformValue := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(repoPlatformName))
	if !repoPlatformValue.IsSet() {
		return PatchedRepoPlatformEnvironmentVariablesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	repoPlatform := repoPlatformValue.Message.GetRepoPlatform()
	environmentVariables := model_core.Nested(repoPlatformValue, repoPlatform.GetEnvironmentVariables())
	if !repoPlatform.GetContainerImage().IsSet() {
		patcher := model_core.NewReferencePatcher[TMetadata]()
		return model_core.NewPatchedMessage(
			(&model_analysis_pb.RepoPlatformEnvironmentVariables_ValueBuilder{}).SetEnvironmentVariables(
				model_core.Patch(e, environmentVariables).Merge(patcher),
			),
			patcher,
		), nil
	}

	// The repo platform has a container image. Merge the
	// environment variables provided through --repo_platform_env,
	// the ones stored in the configuration of the image and the ones
	// provided through --repo_env, in decreasing order of
	// precedence. All lists are sorted by name.
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	imageConfig, err := getRepoPlatformImageConfig(e, repoPlatformName, repoPlatform)
	if err != nil {
		return PatchedRepoPlatformEnvironmentVariablesValue[TMetadata]{}, err
	}
	if !gotActionEncoders {
		return PatchedRepoPlatformEnvironmentVariablesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	builder := btree.NewBuilder(
		ctx,
		newActionBTreeOptions(c.referenceFormat, e),
		actionEncoders.Creators.CommandEnvironmentVariableList,
		btree.Summarizer[model_command_pb.EnvironmentVariableView, model_command_pb.EnvironmentVariableListSummaryView, string](model_command.EnvironmentVariableListSummarizer),
	)
	defer builder.Discard()

	type environmentVariableCursor struct {
		next    func() (model_core.Message[model_command_pb.EnvironmentVariableView, TReference], bool)
		current model_core.Message[model_command_pb.EnvironmentVariableView, TReference]
		ok      bool
		errIter error
	}
	sources := []model_core.Message[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView], TReference]{
		environmentVariables,
		model_core.Nested(imageConfig, imageConfig.Message.GetEnvironmentVariables()),
		model_core.Nested(repoPlatformValue, repoPlatform.GetDefaultEnvironmentVariables()),
	}
	cursors := make([]environmentVariableCursor, len(sources))
	for i, source := range sources {
		cursor := &cursors[i]
		next, stop := iter.Pull(btree.AllLeaves(ctx, actionEncoders.Readers.CommandEnvironmentVariableList, source, &cursor.errIter))
		defer stop()
		cursor.next = next
		cursor.current, cursor.ok = next()
	}
	for {
		// Pick the lowest name. If multiple lists contain it,
		// pick the first, as it takes precedence, and skip it
		// in the others.
		var first *environmentVariableCursor
		for i := range cursors {
			if cursor := &cursors[i]; cursor.ok && (first == nil || cursor.current.Message.GetName() < first.current.Message.GetName()) {
				first = cursor
			}
		}
		if first == nil {
			break
		}
		environmentVariable := first.current
		name := environmentVariable.Message.GetName()
		if err := builder.PushLeaf(model_core.Patch(e, environmentVariable), name); err != nil {
			return PatchedRepoPlatformEnvironmentVariablesValue[TMetadata]{}, err
		}
		for i := range cursors {
			if cursor := &cursors[i]; cursor.ok && cursor.current.Message.GetName() == name {
				cursor.current, cursor.ok = cursor.next()
			}
		}
	}
	for _, cursor := range cursors {
		if cursor.errIter != nil {
			return PatchedRepoPlatformEnvironmentVariablesValue[TMetadata]{}, cursor.errIter
		}
	}

	list, err := builder.FinalizeList()
	if err != nil {
		return PatchedRepoPlatformEnvironmentVariablesValue[TMetadata]{}, err
	}
	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RepoPlatformEnvironmentVariables_ValueBuilder{}).SetEnvironmentVariables(
			btree.BuildAll(list.Merge(patcher)),
		),
		patcher,
	), nil
}

// RepoPlatformEnvironmentVariablesEnvironmentForTesting is used to
// generate mocks for testing
// ComputeRepoPlatformEnvironmentVariablesValue().
type RepoPlatformEnvironmentVariablesEnvironmentForTesting RepoPlatformEnvironmentVariablesEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
