package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

var componentMainWorkspaceName = path.MustNewComponent("_main")

func (*baseComputer[TReference, TMetadata]) ComputeTargetActionInputRootValue(ctx context.Context, key model_core.Message[model_analysis_pb.TargetActionInputRoot_KeyView, TReference], e TargetActionInputRootEnvironment[TReference, TMetadata]) (PatchedTargetActionInputRootValue[TMetadata], error) {
	analysisReaders, gotAnalysisReaders := getAnalysisReaders(e)

	id := model_core.Nested(key, key.Message.GetId())
	if !id.Message.IsSet() {
		return PatchedTargetActionInputRootValue[TMetadata]{}, errors.New("no target action identifier specified")
	}
	targetLabel, err := label.NewCanonicalLabel(id.Message.GetLabel())
	if err != nil {
		return PatchedTargetActionInputRootValue[TMetadata]{}, errors.New("invalid target label")
	}

	patchedID := model_core.Patch(e, id)
	action := e.GetTargetActionValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.TargetAction_KeyBuilder{}).
				SetId(patchedID.Message),
			patchedID.Patcher,
		),
	)
	patchedID = model_core.Patch(e, id)
	command := e.GetTargetActionCommandValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.TargetActionCommand_KeyBuilder{}).
				SetId(patchedID.Message),
			patchedID.Patcher,
		),
	)
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileCreationParametersMessage := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	if !action.IsSet() ||
		!command.IsSet() ||
		!gotAnalysisReaders ||
		!gotDirectoryCreationParameters ||
		!gotDirectoryReaders ||
		!fileCreationParametersMessage.IsSet() {
		return PatchedTargetActionInputRootValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	actionDefinition := model_core.Nested(action, action.Message.GetDefinition())
	if !actionDefinition.Message.IsSet() {
		return PatchedTargetActionInputRootValue[TMetadata]{}, errors.New("action definition missing")
	}

	var rootDirectory model_filesystem.MergedDirectory[TReference]

	// Add empty directories for the output directory of the current
	// package and configuration.
	outputDirectoryPath, err := getPackageOutputDirectoryPath(
		model_core.Nested(id, id.Message.GetVariant().GetConfigurationReference()),
		targetLabel.GetCanonicalPackage(),
		model_analysis_pb.DirectoryLayout_INPUT_ROOT,
	)
	if err != nil {
		return PatchedTargetActionInputRootValue[TMetadata]{}, fmt.Errorf("failed to get package output directory: %w", err)
	}
	outputDirectory := &rootDirectory
	for _, component := range outputDirectoryPath {
		outputDirectory = outputDirectory.GetOrCreateDirectory(component)
	}
	initialOutputDirectory, err := spill.GetList(ctx, analysisReaders.TargetActionDefinition, actionDefinition, model_analysis_pb.TargetActionDefinitionView.GetInitialOutputDirectory)
	if err != nil {
		return PatchedTargetActionInputRootValue[TMetadata]{}, fmt.Errorf("failed to get initial output directory: %w", err)
	}
	outputDirectory.MergeDirectoryContents(initialOutputDirectory)

	// Add param files to which arguments of the command have been
	// spilled.
	for _, paramFile := range command.Message.GetParamFiles().All() {
		name, ok := path.NewComponent(paramFile.GetName())
		if !ok {
			return PatchedTargetActionInputRootValue[TMetadata]{}, fmt.Errorf("invalid param file name %#v", paramFile.GetName())
		}
		outputDirectory.AddFile(name, model_core.Nested(command, paramFile.GetProperties()))
	}

	// Add input files.
	inputs, err := spill.GetList(ctx, analysisReaders.TargetActionDefinition, actionDefinition, model_analysis_pb.TargetActionDefinitionView.GetInputs)
	if err != nil {
		return PatchedTargetActionInputRootValue[TMetadata]{}, fmt.Errorf("failed to get input files: %w", err)
	}
	missingDependencies := false
	if err := addFilesToMergedDirectory(
		ctx,
		e,
		directoryReaders.DirectoryEntries,
		inputs,
		&rootDirectory,
		model_analysis_pb.DirectoryLayout_INPUT_ROOT,
	); err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return PatchedTargetActionInputRootValue[TMetadata]{}, fmt.Errorf("failed to add input files to input root: %w", err)
		}
		missingDependencies = true
	}

	// Add tools.
	tools, err := spill.GetList(ctx, analysisReaders.TargetActionDefinition, actionDefinition, model_analysis_pb.TargetActionDefinitionView.GetTools)
	if err != nil {
		return PatchedTargetActionInputRootValue[TMetadata]{}, fmt.Errorf("failed to get tools: %w", err)
	}
	var errIter error
	for tool := range btree.AllLeaves(ctx, analysisReaders.FilesToRunProviderList, tools, &errIter) {
		if _, err := addFilesToRunToMergedDirectory(ctx, e, analysisReaders, directoryReaders.DirectoryEntries, tool, &rootDirectory); err != nil {
			if !errors.Is(err, evaluation.ErrMissingDependency) {
				return PatchedTargetActionInputRootValue[TMetadata]{}, fmt.Errorf("failed to add tool to input root: %w", err)
			}
			missingDependencies = true
		}
	}
	if errIter != nil {
		return PatchedTargetActionInputRootValue[TMetadata]{}, errIter
	}
	if missingDependencies {
		return PatchedTargetActionInputRootValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	createdRootDirectory, err := model_filesystem.CreateMergedDirectory(
		ctx,
		directoryReaders.DirectoryEntries,
		directoryCreationParameters,
		e,
		model_filesystem.MergeConflictPolicyError,
		&rootDirectory,
	)
	if err != nil {
		return PatchedTargetActionInputRootValue[TMetadata]{}, err
	}

	inputRootReference, err := createdRootDirectory.CaptureDirectoryReference(ctx, directoryCreationParameters, e)
	if err != nil {
		return PatchedTargetActionInputRootValue[TMetadata]{}, err
	}
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.TargetActionInputRoot_ValueBuilder {
		return (&model_analysis_pb.TargetActionInputRoot_ValueBuilder{}).
			SetInputRootReference(inputRootReference.Merge(patcher).Build())
	}), nil
}

// addFilesToRunToMergedDirectory adds the executable of a
// FilesToRunProvider to a MergedDirectory corresponding to an input
// root, and creates a runfiles directory next to it. The input root
// relative path of the runfiles directory is returned.
func addFilesToRunToMergedDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	e addFilesToMergedDirectoryEnvironment[TReference, TMetadata],
	analysisReaders *Readers[TReference],
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	filesToRun model_core.Message[model_analysis_pb.FilesToRunProviderView, TReference],
	rootDirectory *model_filesystem.MergedDirectory[TReference],
) (path.ComponentPath, error) {
	// Add the executable to the input root.
	missingDependencies := false
	executable := model_core.Nested(filesToRun, filesToRun.Message.GetExecutable())
	if err := addFileToMergedDirectory(
		ctx,
		e,
		directoryEntriesReader,
		executable,
		rootDirectory,
		model_analysis_pb.DirectoryLayout_INPUT_ROOT,
	); err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return nil, fmt.Errorf("failed to add executable to input root: %w", err)
		}
		missingDependencies = true
	}

	// Create the runfiles directory next to the executable.
	executablePath, err := model_starlark.FileGetInputRootPath(executable, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get path of executable: %w", err)
	}
	runfilesDirectoryPath := append(
		executablePath[:len(executablePath)-1:len(executablePath)-1],
		path.MustNewComponent(executablePath[len(executablePath)-1].String()+".runfiles"),
	)
	runfilesDirectory := rootDirectory
	for _, component := range runfilesDirectoryPath {
		runfilesDirectory = runfilesDirectory.GetOrCreateDirectory(component)
	}

	// Like Bazel, include the executable in its own runfiles.
	if err := addFileToMergedDirectory(
		ctx,
		e,
		directoryEntriesReader,
		executable,
		runfilesDirectory,
		model_analysis_pb.DirectoryLayout_RUNFILES,
	); err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return nil, fmt.Errorf("failed to add executable to runfiles directory: %w", err)
		}
		missingDependencies = true
	}
	runfilesFiles, err := spill.GetList(ctx, analysisReaders.FilesToRunProvider, filesToRun, model_analysis_pb.FilesToRunProviderView.GetRunfilesFiles)
	if err != nil {
		return nil, fmt.Errorf("failed to get runfiles files of executable with path %#v: %w", executablePath.GetUNIXString(), err)
	}
	if err := addFilesToMergedDirectory(
		ctx,
		e,
		directoryEntriesReader,
		runfilesFiles,
		runfilesDirectory,
		model_analysis_pb.DirectoryLayout_RUNFILES,
	); err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return nil, fmt.Errorf("failed to add runfiles files of executable with path %#v to input root: %w", executablePath.GetUNIXString(), err)
		}
		missingDependencies = true
	}

	// Create a ctx.workspace_name == "_main" directory.
	// This is needed to make path lookups of the form
	// "${RUNFILES_DIR}/_main/../${path}" work.
	runfilesDirectory.GetOrCreateDirectory(componentMainWorkspaceName)

	// Empty depsets are stored as unset fields.
	if filesToRun.Message.GetRunfilesSymlinks().IsSet() {
		return nil, errors.New("TODO: add runfiles symlinks to the input root")
	}
	if filesToRun.Message.GetRunfilesRootSymlinks().IsSet() {
		return nil, errors.New("TODO: add runfiles root symlinks to the input root")
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}
	return runfilesDirectoryPath, nil
}
