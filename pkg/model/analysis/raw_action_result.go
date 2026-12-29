package analysis

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"

	"bonanza.build/pkg/crypto"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	"bonanza.build/pkg/model/evaluation"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

var commandActionObjectType = util.Must(protorecord.NewKey(model_command_pb.ActionView{}.Type()))

func (c *baseComputer[TReference, TMetadata]) ComputeRawActionResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.RawActionResult_KeyView, TReference], e RawActionResultEnvironment[TReference, TMetadata]) (PatchedRawActionResultValue[TMetadata], error) {
	actionEncodersValue := e.GetActionEncodersValue(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	if !actionEncodersValue.IsSet() || !gotActionEncoders {
		return PatchedRawActionResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Obtain the public key of the target platform, which is used
	// to route the request to the right worker and to encrypt the
	// action.
	executeRequest := model_core.Nested(key, key.Message.GetExecuteRequest())
	if !executeRequest.Message.IsSet() {
		return PatchedRawActionResultValue[TMetadata]{}, errors.New("no execute request specified")
	}
	platformECDHPublicKey, err := crypto.ParsePKIXECDHPublicKey(executeRequest.Message.GetPlatformPkixPublicKey())
	if err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, fmt.Errorf("invalid platform PKIX public key: %w", err)
	}

	// Use the reference of the Command message as the stable
	// fingerprint of the action, which the scheduler can use to
	// keep track of performance characteristics. Compute a hash to
	// masquerade the actual Command reference.
	actionReference, err := model_core.FlattenDecodableReference(model_core.Nested(executeRequest, executeRequest.Message.GetActionReference()))
	if err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, fmt.Errorf("invalid action reference: %w", err)
	}
	action, err := actionEncoders.Readers.CommandAction.ReadObject(ctx, actionReference)
	if err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, fmt.Errorf("failed to read action: %w", err)
	}
	commandReference, err := model_core.FlattenDecodableReference(model_core.Nested(action, action.Message.GetCommandReference()))
	if err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, fmt.Errorf("invalid command reference: %w", err)
	}
	commandReferenceSHA256 := sha256.Sum256(commandReference.Value.GetRawReference())

	var resultReference *model_core.Decodable[TReference]
	var errExecution error
	for update := range c.executionClient.RunAction(
		ctx,
		platformECDHPublicKey,
		&model_executewithstorage.Action[TReference]{
			Reference: &actionReference,
			Encoders:  actionEncodersValue.Message.GetActionEncoders(),
			Type:      commandActionObjectType,
		},
		encryptedaction_pb.Action_AdditionalData_builder{
			StableFingerprint: commandReferenceSHA256[:],
			ExecutionTimeout:  executeRequest.Message.GetExecutionTimeout().ToProto(),
		}.Build(),
		&resultReference,
		&errExecution,
	) {
		stage := model_analysis_pb.RawActionResult_Progress_QUEUED
		if update.Stage == remoteexecution.ExecutionStageExecuting {
			stage = model_analysis_pb.RawActionResult_Progress_EXECUTING
		}
		e.ReportRawActionResultProgress((&model_analysis_pb.RawActionResult_ProgressBuilder{}).SetStage(stage))
	}
	if errExecution != nil {
		return PatchedRawActionResultValue[TMetadata]{}, errExecution
	}
	if resultReference == nil {
		return PatchedRawActionResultValue[TMetadata]{}, errors.New("worker did not return a result")
	}

	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.RawActionResult_ValueBuilder {
		return (&model_analysis_pb.RawActionResult_ValueBuilder{}).SetResultReference(patcher.AddDecodableReference(
			model_core.CopyDecodable(
				*resultReference,
				model_core.CaptureExistingObject(e, resultReference.Value),
			),
		).Build())
	}), nil
}

// newCommandEnvironment converts the environment variables of a command
// to StringTemplates, given the execution requirements of the action
// created by ctx.actions.run(), or of the call to module_ctx.execute()
// or repository_ctx.execute().
//
// Unlike Bazel, which ignores it, the "supports-jobserver" execution
// requirement causes the path of a FIFO to be appended to MAKEFLAGS,
// through which tools that implement the jobserver protocol of GNU make
// obtain job slots. This lets actions use processors of the worker that
// are idle, without making the number of jobs part of the action. Tools
// ignore the jobserver if a number of jobs is specified explicitly. If
// env does not contain MAKEFLAGS, the value the command would otherwise
// inherit is obtained by calling getInheritedMakeflags. It may return
// a StringTemplate that is not set.
//
// TODO: Provide a way to place the path in arguments, for tools that
// don't read MAKEFLAGS.
func newCommandEnvironment(env, executionRequirements map[string]string, getInheritedMakeflags func() (model_command_pb.StringTemplateView, error)) (map[string]protorecord.Built[model_command_pb.StringTemplateView], error) {
	environment := make(map[string]protorecord.Built[model_command_pb.StringTemplateView], len(env)+1)
	for name, value := range env {
		environment[name] = model_command.NewPlainStringTemplate(value)
	}
	if _, ok := executionRequirements["supports-jobserver"]; ok {
		var makeflags model_command_pb.StringTemplateView
		if value, ok := environment["MAKEFLAGS"]; ok {
			makeflags = protorecord.ToView(value)
		} else {
			var err error
			makeflags, err = getInheritedMakeflags()
			if err != nil {
				return nil, err
			}
		}
		value, err := appendJobserverToMakeflags(makeflags)
		if err != nil {
			return nil, fmt.Errorf("environment variable \"MAKEFLAGS\": %w", err)
		}
		environment["MAKEFLAGS"] = value
	}
	return environment, nil
}

// appendJobserverToMakeflags appends the option that names the FIFO of
// the jobserver to a value of MAKEFLAGS, which may not be set.
func appendJobserverToMakeflags(makeflags model_command_pb.StringTemplateView) (protorecord.Built[model_command_pb.StringTemplateView], error) {
	option := "--jobserver-auth=fifo:"
	prefix := ""
	var parts []protorecord.Built[model_command_pb.StringTemplate_PartView]
	if makeflags.IsSet() {
		prefix = makeflags.GetPrefix()
		existingParts := makeflags.GetParts()
		if prefix != "" || existingParts.Len() > 0 {
			option = " " + option
		}
		for index, part := range existingParts.All() {
			suffix := part.GetSuffix()
			if index == existingParts.Len()-1 {
				suffix += option
			}
			partBuilder := (&model_command_pb.StringTemplate_PartBuilder{}).SetSuffix(suffix)
			switch part.WhichDirective() {
			case model_command_pb.StringTemplate_Part_InputRootAbsolutePath_case:
				partBuilder.SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build())
			case model_command_pb.StringTemplate_Part_JobserverFifoAbsolutePath_case:
				partBuilder.SetJobserverFifoAbsolutePath((&wellknown.EmptyBuilder{}).Build())
			default:
				return protorecord.Built[model_command_pb.StringTemplateView]{}, fmt.Errorf("part at index %d does not contain a known directive", index)
			}
			parts = append(parts, partBuilder.Build())
		}
	}
	if len(parts) == 0 {
		prefix += option
	}
	parts = append(parts, (&model_command_pb.StringTemplate_PartBuilder{}).
		SetJobserverFifoAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
		Build())
	return (&model_command_pb.StringTemplateBuilder{}).
		SetPrefix(prefix).
		SetParts(protorecord.BuildRepeatedMessage(parts...)).
		Build(), nil
}

// newEnvironmentVariableList creates a B-tree of environment variables
// of a command, sorted by name.
func newEnvironmentVariableList[TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	environment map[string]protorecord.Built[model_command_pb.StringTemplateView],
	actionCreators *ActionCreators[TMetadata],
	referenceFormat object.ReferenceFormat,
	capturer model_core.CreatedObjectCapturer[TMetadata],
) (model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata], error) {
	environmentVariablesBuilder := btree.NewBuilder(
		ctx,
		newActionBTreeOptions(referenceFormat, capturer),
		actionCreators.CommandEnvironmentVariableList,
		btree.Summarizer[model_command_pb.EnvironmentVariableView, model_command_pb.EnvironmentVariableListSummaryView, string](model_command.EnvironmentVariableListSummarizer),
	)
	defer environmentVariablesBuilder.Discard()
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		if err := environmentVariablesBuilder.PushLeaf(
			model_core.NewSimplePatchedMessage[TMetadata](
				(&model_command_pb.EnvironmentVariableBuilder{}).
					SetName(name).
					SetValue(environment[name]).
					Build(),
			),
			name,
		); err != nil {
			return model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata]{}, err
		}
	}
	envList, err := environmentVariablesBuilder.FinalizeList()
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata]{}, err
	}
	return buildAllPatched(envList), nil
}

// newActionBTreeOptions returns the options that are needed to
// construct B-trees that are stored in commands of actions. These use
// fixed chunking parameters.
func newActionBTreeOptions[TMetadata model_core.ReferenceMetadata](referenceFormat object.ReferenceFormat, capturer model_core.CreatedObjectCapturer[TMetadata]) btree.Options[TMetadata] {
	return btree.Options[TMetadata]{
		Capturer:           capturer,
		ChunkingParameters: newActionChunkingParameters(referenceFormat),
	}
}

// newActionChunkingParameters returns the chunking parameters of
// objects belonging to commands of actions.
func newActionChunkingParameters(referenceFormat object.ReferenceFormat) chunking.Parameters {
	return util.Must(chunking.NewParameters(1<<16, 8<<16, referenceFormat))
}

// newActionSpillOptions returns the options that are needed to
// construct messages containing Spillable fields that are stored in
// commands of actions.
func newActionSpillOptions[TMetadata model_core.ReferenceMetadata](referenceFormat object.ReferenceFormat, capturer model_core.CreatedObjectCapturer[TMetadata]) spill.Options[TMetadata] {
	return spill.Options[TMetadata]{
		Capturer:         capturer,
		MinimumSizeBytes: newActionChunkingParameters(referenceFormat).GetMinimumSizeBytes(),
	}
}

// newPlainArgumentList creates the root of a B-tree of type
// Command.ArgumentNode containing a small number of arguments, which
// are stored as leaves.
func newPlainArgumentList[TMetadata model_core.ReferenceMetadata](arguments ...string) model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.Command_ArgumentNodeView]], TMetadata] {
	elements := make([]protorecord.Built[model_command_pb.Command_ArgumentNodeView], 0, len(arguments))
	for _, argument := range arguments {
		elements = append(elements, newArgumentListLeaf(argument).Built)
	}
	return model_core.NewSimplePatchedMessage[TMetadata](protorecord.BuildRepeatedMessage(elements...))
}

// buildCommand builds a Command message, given a builder that has all
// fields set that are not spillable, other than the directory and file
// creation parameters. The arguments, environment variables and output
// path pattern are spilled into a separate object if the command is
// large. Ownership of the values is transferred to buildCommand().
func buildCommand[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	actionCreators *ActionCreators[TMetadata],
	referenceFormat object.ReferenceFormat,
	capturer model_core.ObjectCapturer[TReference, TMetadata],
	command *model_command_pb.CommandBuilder,
	directoryCreationParameters model_core.Message[model_filesystem_pb.DirectoryCreationParametersView, TReference],
	fileCreationParameters model_core.Message[model_filesystem_pb.FileCreationParametersView, TReference],
	arguments model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.Command_ArgumentNodeView]], TMetadata],
	environmentVariables model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata],
	outputPathPattern model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata],
) (model_core.PatchedMessage[*model_command_pb.CommandBuilder, TMetadata], error) {
	patcher := model_core.NewReferencePatcher[TMetadata]()
	command.
		SetDirectoryCreationParameters(model_core.Patch(capturer, directoryCreationParameters).Merge(patcher)).
		SetFileCreationParameters(model_core.Patch(capturer, fileCreationParameters).Merge(patcher))
	return spill.Build(
		ctx,
		newActionSpillOptions(referenceFormat, capturer),
		actionCreators.CommandCommand,
		model_core.NewPatchedMessage(command, patcher),
		spill.NewListField((*model_command_pb.CommandBuilder).SetArguments, arguments),
		spill.NewListField((*model_command_pb.CommandBuilder).SetEnvironmentVariables, environmentVariables),
		spill.NewField((*model_command_pb.CommandBuilder).SetOutputPathPattern, outputPathPattern),
	)
}

type (
	// argumentListNode is a node of a B-tree of type
	// Command.ArgumentNode that is under construction.
	argumentListNode = btree.Node[model_command_pb.StringTemplateView, wellknown.EmptyView, struct{}]
	// environmentVariableListNode is a node of a B-tree of type
	// EnvironmentVariableList that is under construction.
	environmentVariableListNode = btree.Node[model_command_pb.EnvironmentVariableView, model_command_pb.EnvironmentVariableListSummaryView, string]
)

// buildAllPatched converts the nodes of the root of a B-tree to their
// built form, so that they can be provided to spill.NewListField().
// Ownership of the references is transferred to the returned message.
func buildAllPatched[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TSummary any,
	TMetadata model_core.ReferenceMetadata,
](nodes model_core.PatchedMessage[[]btree.Node[TLeafView, TSummaryView, TSummary], TMetadata]) model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]], TMetadata] {
	return model_core.NewPatchedMessage(btree.BuildAll(nodes.Message), nodes.Patcher)
}

// newArgumentListLeaf creates a leaf of a B-tree of type Command.ArgumentNode
// that is under construction.
func newArgumentListLeaf(argument string) argumentListNode {
	return btree.NewLeaf[model_command_pb.StringTemplateView, wellknown.EmptyView](model_command.NewPlainStringTemplate(argument), struct{}{})
}

func newArgumentsBuilder[TMetadata model_core.ReferenceMetadata](ctx context.Context, actionCreators *ActionCreators[TMetadata], referenceFormat object.ReferenceFormat, objectCapturer model_core.CreatedObjectCapturer[TMetadata]) btree.Builder[model_command_pb.StringTemplateView, wellknown.EmptyView, struct{}, TMetadata] {
	return btree.NewBuilder(
		ctx,
		newActionBTreeOptions(referenceFormat, objectCapturer),
		actionCreators.CommandArgumentList,
		btree.Summarizer[model_command_pb.StringTemplateView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_command_pb.StringTemplateView]{}),
	)
}
