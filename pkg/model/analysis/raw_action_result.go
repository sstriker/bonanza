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
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/status"
)

var commandActionObjectType = util.Must(protorecord.NewKey(model_command_pb.ActionView{}.Type()))

func (c *baseComputer[TReference, TMetadata]) ComputeRawActionResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.RawActionResult_KeyView, TReference], e RawActionResultEnvironment[TReference, TMetadata]) (PatchedRawActionResultValue[TMetadata], error) {
	executeRequest := model_core.Nested(key, key.Message.GetExecuteRequest())
	if !executeRequest.Message.IsSet() {
		return PatchedRawActionResultValue[TMetadata]{}, errors.New("no execute request specified")
	}

	// The command may obtain credentials for the hosts listed in
	// the execute request, if the build may obtain them. Depend on
	// whether it may, so that results are only reused by builds
	// with the same access, even if the command didn't use them.
	// Only send the hosts the build may access to the worker.
	credentialHosts := executeRequest.Message.GetCredentialHosts()
	if err := validateCredentialHosts(credentialHosts.Values()); err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, err
	}
	credentialGrant, authorizedCredentialHosts, gotAllAccess := c.getCredentialHostAccess(e, credentialHosts.Values())

	actionEncodersValue := e.GetActionEncodersValue(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	if !actionEncodersValue.IsSet() || !gotActionEncoders || !gotAllAccess {
		return PatchedRawActionResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Obtain the public key of the target platform, which is used
	// to route the request to the right worker and to encrypt the
	// action.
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
	for attempt, update := range runActionWithRetries(
		ctx,
		c.executionClient,
		platformECDHPublicKey,
		&model_executewithstorage.Action[TReference]{
			Reference: &actionReference,
			Encoders:  actionEncodersValue.Message.GetActionEncoders(),
			Type:      commandActionObjectType,

			CredentialGrant: credentialGrant,
			CredentialHosts: authorizedCredentialHosts,
		},
		encryptedaction_pb.Action_AdditionalData_builder{
			StableFingerprint: commandReferenceSHA256[:],
			ExecutionTimeout:  executeRequest.Message.GetExecutionTimeout().ToProto(),
		}.Build(),
		&resultReference,
		&errExecution,
	) {
		e.ReportRawActionResultProgress((&model_analysis_pb.RawActionResult_ProgressBuilder{}).
			SetExecution(newExecutionProgress(attempt, update).Build()))
	}
	if errExecution != nil {
		return PatchedRawActionResultValue[TMetadata]{}, errExecution
	}
	if resultReference == nil {
		return PatchedRawActionResultValue[TMetadata]{}, errors.New("worker did not return a result")
	}

	result, err := actionEncoders.Readers.CommandResult.ReadObject(ctx, *resultReference)
	if err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, fmt.Errorf("failed to read result: %w", err)
	}

	// Workers report that the command did not run to completion
	// (e.g., due to a timeout, or a failure to download inputs, to
	// start the command or to capture its outputs) through the
	// status of the result. Such results say more about the worker
	// than about the action. Return them to the caller, so that it
	// can report the failure (e.g., a test that timed out), but
	// don't let them be written to the evaluation cache, so that
	// subsequent builds run the action again. This is in line with
	// the remote execution API, which says that results having a
	// status other than OK must not be cached.
	//
	// Results of commands that ran to completion with a non-zero
	// exit code are only written to the evaluation cache if the
	// requester reads the exit code as data. Otherwise the result is
	// a failure (e.g., a compilation error or a failed test), which
	// subsequent builds need to retry. A cache hit of this key or of
	// any key depending on it would prevent that.
	if status.ErrorProto(result.Message.GetStatus().ToProto()) != nil ||
		(result.Message.GetExitCode() != 0 && key.Message.GetFailureDeclaration() != model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA) {
		e.TaintValue()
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

// GetRawActionResultIdentity computes the value of ActionResult from a
// value of RawActionResult. Values that differ in how the action was
// executed (e.g., the worker on which it ran and how long it took) but
// not in its exit code and outputs have the same identity. If the
// action did not complete successfully, the identity is unknown.
func (*baseComputer[TReference, TMetadata]) GetRawActionResultIdentity(ctx context.Context, key model_core.Message[model_analysis_pb.RawActionResult_KeyView, TReference], value model_core.Message[model_analysis_pb.RawActionResult_ValueView, TReference], e RawActionResultEnvironment[TReference, TMetadata]) (PatchedActionResultValue[TMetadata], bool, error) {
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	if !gotActionEncoders {
		return PatchedActionResultValue[TMetadata]{}, false, evaluation.ErrMissingDependency
	}
	actionResultValue, failure, err := getActionResultValue(ctx, actionEncoders, value, key.Message.GetFailureDeclaration(), e)
	if err != nil || failure != nil {
		return PatchedActionResultValue[TMetadata]{}, false, err
	}
	return actionResultValue, true, nil
}

// RawActionResultEnvironmentForTesting is used to generate mocks for
// unit testing ComputeRawActionResultValue().
type RawActionResultEnvironmentForTesting RawActionResultEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

// convertDictToEnvironmentVariableList converts a map of environment
// variables to a B-tree that can be embedded into a Command.
func convertDictToEnvironmentVariableList[TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	environment map[string]string,
	actionCreators *ActionCreators[TMetadata],
	referenceFormat object.ReferenceFormat,
	capturer model_core.CreatedObjectCapturer[TMetadata],
) (model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata], error) {
	templates := make(map[string]protorecord.Built[model_command_pb.StringTemplateView], len(environment))
	for name, value := range environment {
		templates[name] = model_command.NewPlainStringTemplate(value)
	}
	return convertTemplateDictToEnvironmentVariableList(ctx, templates, actionCreators, referenceFormat, capturer)
}

// convertTemplateDictToEnvironmentVariableList is identical to
// convertDictToEnvironmentVariableList, except that the values of the
// environment variables are StringTemplates.
func convertTemplateDictToEnvironmentVariableList[TMetadata model_core.ReferenceMetadata](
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

// RawActionResultEnvironmentForTesting is used to generate mocks for
// testing ComputeRawActionResultValue().
type RawActionResultEnvironmentForTesting RawActionResultEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
