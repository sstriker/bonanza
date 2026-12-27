package analysis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/unpack"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/go-cdc"
	"github.com/kballard/go-shellquote"
)

// splitArgsTemplate preprocesses format strings that are provided to
// Args.add*()'s format, format_each, and format_joined. These format
// strings are only permitted to contain zero or more "%%" directives,
// and exactly one "%s" directive. This means we can precompute strings
// to prepend and append to the observed values.
func splitArgsTemplate(template string) (string, string, error) {
	gotPercent := false
	gotPlaceholder := false
	var prefix strings.Builder
	var suffix strings.Builder
	for _, r := range template {
		if gotPercent {
			switch r {
			case '%':
				if gotPlaceholder {
					suffix.WriteByte('%')
				} else {
					prefix.WriteByte('%')
				}
			case 's':
				if gotPlaceholder {
					return "", "", errors.New("template contains multiple %s substitution placeholders")
				}
				gotPlaceholder = true
			default:
				return "", "", fmt.Errorf("unsupported conversion specifier %q", r)
			}
			gotPercent = false
		} else {
			switch r {
			case '%':
				gotPercent = true
			default:
				if gotPlaceholder {
					suffix.WriteRune(r)
				} else {
					prefix.WriteRune(r)
				}
			}
		}
	}
	if gotPercent {
		return "", "", errors.New("unterminated % directive")
	}
	if !gotPlaceholder {
		return "", "", errors.New("template contains no %s substitution placeholders")
	}
	return prefix.String(), suffix.String(), nil
}

// filesUnderDirectoryReporter is used by expandFileIfDirectory to
// recursively traverse a directory hierarchy and report all files
// contained within as a File object having a tree relative path.
type filesUnderDirectoryReporter[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// Immutable fields.
	context          context.Context
	directoryReaders *DirectoryReaders[TReference]
	yield            func(*model_starlark.File[TReference, TMetadata]) bool
	directoryFile    *model_starlark.File[TReference, TMetadata]

	// Mutable fields.
	resolver *symlinkFollowingResolver[storedDirectory[TReference], storedFile[TReference]]
}

func (r *filesUnderDirectoryReporter[TReference, TMetadata]) yieldFilesUnderCurrentDirectory(trace *path.Trace) (bool, error) {
	currentDirectory := r.resolver.getCurrentDirectory()

	// Iterate over the contents of subdirectories in lockstep with
	// the nodes, as we traverse into all subdirectories.
	var errChildren error
	nextChild, stopChildren := iter.Pull2(model_filesystem.DirectoryAllChildren(r.context, r.directoryReaders.DirectoryEntries, currentDirectory, &errChildren))
	defer stopChildren()

	var errIter error
	for node := range model_filesystem.DirectoryAllNodes(
		r.context,
		r.directoryReaders.DirectoryEntries,
		currentDirectory,
		&errIter,
	) {
		name, ok := path.NewComponent(node.Message.GetName())
		if !ok {
			return false, fmt.Errorf("invalid name %#v for node under directory %#v", node.Message.GetName(), trace.GetUNIXString())
		}
		childTrace := trace.Append(name)

		switch node.Message.WhichKind() {
		case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
			_, childDirectory, ok := nextChild()
			if !ok {
				if errChildren != nil {
					return false, fmt.Errorf("failed to get contents of directory %#v: %w", childTrace.GetUNIXString(), errChildren)
				}
				return false, fmt.Errorf("contents of directory %#v are missing", childTrace.GetUNIXString())
			}

			r.resolver.pushDirectory(name, childDirectory)
			if shouldContinue, err := r.yieldFilesUnderCurrentDirectory(childTrace); !shouldContinue {
				return shouldContinue, err
			}
			r.resolver.popDirectory()

		case model_filesystem_pb.DirectoryLeaf_Node_File_case:
			if !r.yield(r.directoryFile.WithTreeRelativePath(childTrace)) {
				return false, nil
			}

		case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
			// To be consistent with how Bazel works, only
			// report symlinks if they refer to files. If
			// they refer to directories, we don't recurse
			// into them.
			targetResolver := r.resolver.clone()
			if err := targetResolver.resolve(path.UNIXFormat.NewParser(node.Message.GetSymlink().GetTarget())); err != nil {
				return false, fmt.Errorf("failed to resolve symlink %#v: %w", childTrace.GetUNIXString(), err)
			}
			if _, isFile := targetResolver.getFile(); isFile {
				if !r.yield(r.directoryFile.WithTreeRelativePath(childTrace)) {
					return false, nil
				}
			}
		}
	}
	if errIter != nil {
		return false, fmt.Errorf("failed to iterate directory %#v: %w", trace.GetUNIXString(), errIter)
	}
	return true, nil
}

type expandFileIfDirectoryEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ExistingObjectCapturer[TReference, TMetadata]

	FileRootValueGetter[TReference, TMetadata]
}

// expandFileIfDirectory checks whether a File provided to Args.add*()
// corresponds to a directory. If so, it expands it to a sequence of
// File objects corresponding to its children.
func expandFileIfDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	e expandFileIfDirectoryEnvironment[TReference, TMetadata],
	directoryReaders *DirectoryReaders[TReference],
	file *model_starlark.File[TReference, TMetadata],
	errOut *error,
) iter.Seq[*model_starlark.File[TReference, TMetadata]] {
	fileDefinition := file.GetDefinition()
	if o := fileDefinition.Message.GetOwner(); !o.IsSet() || o.GetType() != model_starlark_pb.File_Owner_DIRECTORY {
		return func(yield func(*model_starlark.File[TReference, TMetadata]) bool) {
			yield(file)
		}
	}

	// Obtain an input root that only contains the directory.
	patchedFile := model_core.Patch(e, fileDefinition)
	fileRoot := e.GetFileRootValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.FileRoot_KeyBuilder{}).
				SetFile(patchedFile.Message).
				SetDirectoryLayout(model_analysis_pb.DirectoryLayout_INPUT_ROOT),
			patchedFile.Patcher,
		),
	)
	if !fileRoot.IsSet() {
		*errOut = evaluation.ErrMissingDependency
		return func(yield func(*model_starlark.File[TReference, TMetadata]) bool) {}
	}

	// Traverse to the root of the directory for which files need to
	// be reported.
	directoryPath, err := model_starlark.FileGetInputRootPath(fileDefinition, nil)
	if err != nil {
		*errOut = err
		return func(yield func(*model_starlark.File[TReference, TMetadata]) bool) {}
	}
	resolver := newStoredDirectoryResolver(ctx, directoryReaders.DirectoryEntries, model_core.Nested(fileRoot, fileRoot.Message.GetRootDirectory()))
	if err := resolver.resolve(directoryPath); err != nil {
		*errOut = fmt.Errorf("failed to resolve directory %#v: %w", directoryPath.GetUNIXString(), err)
		return func(yield func(*model_starlark.File[TReference, TMetadata]) bool) {}
	}
	if _, isFile := resolver.getFile(); isFile {
		*errOut = fmt.Errorf("path %#v resolves to a file, even though it was expected to be a directory", directoryPath.GetUNIXString())
		return func(yield func(*model_starlark.File[TReference, TMetadata]) bool) {}
	}

	return func(yield func(*model_starlark.File[TReference, TMetadata]) bool) {
		reporter := filesUnderDirectoryReporter[TReference, TMetadata]{
			context:          ctx,
			directoryReaders: directoryReaders,
			yield:            yield,
			directoryFile:    file,

			resolver: resolver,
		}
		if _, err := reporter.yieldFilesUnderCurrentDirectory(nil); err != nil {
			*errOut = err
		}
	}
}

// expandFormattedValues evaluates the stored formatting instructions, emitting
// each resulting string in order.
func expandFormattedValues[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	expander *directoryExpander[TReference, TMetadata],
	thread *eval.Thread,
	addView model_core.Message[model_analysis_pb.FormattedValuesView, TReference],
	emit func(string) error,
) error {
	values, err := model_starlark.DecodeValue[TReference, TMetadata](
		thread, model_core.Nested(addView, addView.Message.GetValues()),
		/* currentIdentifier = */ nil,
	)
	if err != nil {
		return err
	}
	var valuesIter iter.Seq[eval.Value]
	switch typedValues := values.(type) {
	case *model_starlark.Depset[TReference, TMetadata]:
		list, err := typedValues.ToList(thread)
		if err != nil {
			return err
		}
		valuesIter = slices.Values(list)
	case eval.List, eval.Tuple:
		list, err := eval.Elements(thread, typedValues)
		if err != nil {
			return err
		}
		valuesIter = slices.Values(list)
	default:
		return errors.New("expected a depset or list of values")
	}

	// Apply the following transformation steps:
	// https://bazel.build/rules/lib/builtins/Args#add_all

	// Step 1: Each directory File item is replaced by all
	// Files recursively contained in that directory.
	if addView.Message.GetExpandDirectories() {
		if expander == nil {
			return errors.New("directory expansion is unavailable")
		}
		var expandedValues []eval.Value
		for v := range valuesIter {
			if f, ok := v.(*model_starlark.File[TReference, TMetadata]); ok {
				var errIter error
				for child := range expandFileIfDirectory(expander.context, expander.environment, expander.directoryReaders, f, &errIter) {
					expandedValues = append(expandedValues, child)
				}
				if errIter != nil {
					return errIter
				}
			} else {
				expandedValues = append(expandedValues, v)
			}
		}
		valuesIter = slices.Values(expandedValues)
	}

	// Step 2: If map_each is given, it is applied
	// to each item, and the resulting lists of
	// strings are concatenated to form the initial
	// argument list. Otherwise, the initial
	// argument list is the result of applying the
	// standard conversion to each item.
	var stringValues []string
	if mapEach := addView.Message.GetMapEach(); mapEach.IsSet() {
		mapEachFunc := model_starlark.DecodeFunction[TReference, TMetadata](model_core.Nested(addView, mapEach))

		// The map_each function is allowed to have
		// multiple shapes. If it has a single
		// parameter, it's only called with the File.
		// If it has two parameters, it is invoked
		// with a DirectoryExpander that can be used
		// to selectively perform expansion.
		mapEachFuncArgs := make([]eval.Value, 1, 2)
		if expander != nil {
			mapEachFuncode, err := mapEachFunc.Funcode(thread)
			if err != nil {
				return fmt.Errorf("unable to determine number of parameters of map_each function: %w", err)
			}
			switch mapEachFuncode.NumParams {
			case 1:
			case 2:
				mapEachFuncArgs = append(mapEachFuncArgs, expander)
			default:
				return errors.New("map_each function should have 1 or 2 parameters")
			}
		}

		for v := range valuesIter {
			mapEachFuncArgs[0] = v
			returnValue, err := eval.Call(thread, mapEachFunc, eval.Args{Positional: mapEachFuncArgs})
			if err != nil {
				return formatStarlarkError(err)
			}
			var s []string
			if err := unpack.IfNotNone(unpack.Or([]unpack.UnpackerInto[[]string]{
				unpack.Singleton(unpack.String),
				unpack.List(unpack.String),
			})).UnpackInto(thread, returnValue, &s); err != nil {
				return fmt.Errorf("failed to unpack map function return value: %w", err)
			}
			stringValues = append(stringValues, s...)
		}
	} else {
		// No mapping function provided. Apply
		// standard conversion rules.
		for v := range valuesIter {
			var s string
			switch typedV := v.(type) {
			case eval.String, *eval.LargeString:
				s, _, err = eval.AsString(thread, typedV)
				if err != nil {
					return err
				}
			case *model_starlark.File[TReference, TMetadata]:
				p, err := model_starlark.FileGetInputRootPath(typedV.GetDefinition(), typedV.GetTreeRelativePath())
				if err != nil {
					return err
				}
				s = p.GetUNIXString()
			case model_starlark.Label[TReference, TMetadata]:
				s = typedV.GetLabel().String()
			default:
				return fmt.Errorf("argument value is of type %#v, while a string, File or Label were expected", typedV.Type())
			}
			stringValues = append(stringValues, s)
		}
	}

	if len(stringValues) == 0 && addView.Message.GetOmitIfEmpty() {
		return nil
	}

	// Step 6 (early): Except in the case that the
	// list is empty and omit_if_empty is true,
	// start_with is inserted as the first argument,
	// if it is given.
	if addView.Message.HasStartWith() {
		startWith := addView.Message.GetStartWith()
		if err := emit(startWith); err != nil {
			return err
		}
	}

	formatEach := addView.Message.GetFormatEach()
	formatEachPrefix, formatEachSuffix, err := splitArgsTemplate(formatEach)
	if err != nil {
		return fmt.Errorf("invalid value for format_each %#v: %w", formatEach, err)
	}
	var seen map[string]struct{}
	if addView.Message.GetUniquify() {
		seen = make(map[string]struct{}, len(stringValues))
	}

	switch addView.Message.WhichStyle() {
	case model_analysis_pb.FormattedValues_Separate_case:
		separate := addView.Message.GetSeparate()
		for _, v := range stringValues {
			// Step 4: If uniquify is true,
			// duplicate arguments are removed.
			// The first occurrence is the one
			// that remains.
			if seen != nil {
				if _, ok := seen[v]; ok {
					continue
				}
				seen[v] = struct{}{}
			}

			// Step 5: If a before_each string
			// is given, it is inserted as a new
			// argument before each existing
			// argument in the list.
			if separate.HasBeforeEach() {
				beforeEach := separate.GetBeforeEach()
				if err := emit(beforeEach); err != nil {
					return err
				}
			}

			// Step 3: Each argument in the list
			// is formatted with format_each.
			if err := emit(formatEachPrefix + v + formatEachSuffix); err != nil {
				return err
			}
		}

		// Step 6: Except in the case that the
		// list is empty and omit_if_empty is
		// true, terminate_with is inserted as
		// the last argument, if it is given.
		if separate.HasTerminateWith() {
			terminateWith := separate.GetTerminateWith()
			if err := emit(terminateWith); err != nil {
				return err
			}
		}
	case model_analysis_pb.FormattedValues_Joined_case:
		joined := addView.Message.GetJoined()
		formatJoined := joined.GetFormatJoined()
		formatJoinedPrefix, formatJoinedSuffix, err := splitArgsTemplate(formatJoined)
		if err != nil {
			return fmt.Errorf("invalid value for format_joined %#v: %w", formatJoined, err)
		}
		joinWith := joined.GetJoinWith()
		var joinedValues strings.Builder
		joinedValues.WriteString(formatJoinedPrefix)

		for i, v := range stringValues {
			// Step 4: If uniquify is true,
			// duplicate arguments are removed.
			// The first occurrence is the one
			// that remains.
			if seen != nil {
				if _, ok := seen[v]; ok {
					continue
				}
				seen[v] = struct{}{}
			}

			if i > 0 {
				joinedValues.WriteString(joinWith)
			}

			// Step 3: Each argument in the list
			// is formatted with format_each.
			joinedValues.WriteString(formatEachPrefix)
			joinedValues.WriteString(v)
			joinedValues.WriteString(formatEachSuffix)
		}

		joinedValues.WriteString(formatJoinedSuffix)
		if err := emit(joinedValues.String()); err != nil {
			return err
		}
	default:
		return errors.New("unknown formatting style")
	}
	return nil
}

func (c *baseComputer[TReference, TMetadata]) ComputeTargetActionCommandValue(ctx context.Context, key model_core.Message[model_analysis_pb.TargetActionCommand_KeyView, TReference], e TargetActionCommandEnvironment[TReference, TMetadata]) (PatchedTargetActionCommandValue[TMetadata], error) {
	analysisReaders, gotAnalysisReaders := getAnalysisReaders(e)
	starlarkValueEncoders, gotStarlarkValueEncoders := getStarlarkValueEncoders(e)

	id := model_core.Nested(key, key.Message.GetId())
	if !id.Message.IsSet() {
		return PatchedTargetActionCommandValue[TMetadata]{}, errors.New("no target action identifier specified")
	}
	targetLabel, err := label.NewCanonicalLabel(id.Message.GetLabel())
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, fmt.Errorf("invalid target label: %w", err)
	}

	patchedID := model_core.Patch(e, id)
	action := e.GetTargetActionValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.TargetAction_KeyBuilder{}).
				SetId(patchedID.Message),
			patchedID.Patcher,
		),
	)
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	allBuiltinsModulesNames := e.GetBuiltinsModuleNamesValue(&model_analysis_pb.BuiltinsModuleNames_KeyBuilder{})
	directoryCreationParametersMessage := e.GetDirectoryCreationParametersValue(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileCreationParametersMessage := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	fileCreationParameters, gotFileCreationParameters := e.GetFileCreationParametersObject(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	if !action.IsSet() ||
		!gotFileCreationParameters ||
		!allBuiltinsModulesNames.IsSet() ||
		!gotActionEncoders ||
		!directoryCreationParametersMessage.IsSet() ||
		!gotDirectoryReaders ||
		!fileCreationParametersMessage.IsSet() {
		return PatchedTargetActionCommandValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	actionDefinition := model_core.Nested(action, action.Message.GetDefinition())
	if !actionDefinition.Message.IsSet() {
		return PatchedTargetActionCommandValue[TMetadata]{}, errors.New("action definition missing")
	}

	// Construct the list of command line arguments.
	referenceFormat := c.referenceFormat
	argumentsBuilder := newArgumentsBuilder(ctx, &actionEncoders.Creators, referenceFormat, e)

	if !gotAnalysisReaders || !gotStarlarkValueEncoders {
		return PatchedTargetActionCommandValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	thread, err := c.newStarlarkThread(ctx, e, starlarkValueEncoders, allBuiltinsModulesNames.Message.GetBuiltinsModuleNames().ToSlice())
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, err
	}
	actionArguments, err := spill.GetList(ctx, analysisReaders.TargetActionDefinition, actionDefinition, model_analysis_pb.TargetActionDefinitionView.GetArguments)
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, fmt.Errorf("failed to get arguments: %w", err)
	}
	expander := &directoryExpander[TReference, TMetadata]{
		context:          ctx,
		environment:      e,
		directoryReaders: directoryReaders,
	}
	outputDirectoryPath, err := getPackageOutputDirectoryPath(
		model_core.Nested(id, id.Message.GetVariant().GetConfigurationReference()),
		targetLabel.GetCanonicalPackage(),
		model_analysis_pb.DirectoryLayout_INPUT_ROOT,
	)
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, fmt.Errorf("failed to get package output directory: %w", err)
	}
	var paramFiles []model_core.PatchedMessage[protorecord.Built[model_analysis_pb.TargetActionCommand_Value_ParamFileView], TMetadata]
	defer func() {
		for _, paramFile := range paramFiles {
			paramFile.Discard()
		}
	}()

	// Whether the arguments of an Args object are spilled to a param
	// file depends on the length of the command line as a whole.
	// Like Bazel, reserve room for the arguments referring to param
	// files.
	var argsList []model_core.Message[model_analysis_pb.ArgsView, TReference]
	var errIterArgs error
	for argsView := range btree.AllLeaves(ctx, analysisReaders.Args, actionArguments, &errIterArgs) {
		argsList = append(argsList, argsView)
	}
	if errIterArgs != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, errIterArgs
	}
	commandLineSizeBytes := len(argsList) * paramFileArgumentSizeBytesEstimate
	for _, argsView := range argsList {
		var argumentGroups [][]string
		var errIterAdd error
		for addView := range btree.AllLeaves(ctx, analysisReaders.FormattedValues, model_core.Nested(argsView, argsView.Message.GetAdds()), &errIterAdd) {
			var group []string
			if err := expandFormattedValues(expander, thread, addView, func(argument string) error {
				group = append(group, argument)
				return nil
			}); err != nil {
				return PatchedTargetActionCommandValue[TMetadata]{}, err
			}
			argumentGroups = append(argumentGroups, group)
		}
		if errIterAdd != nil {
			return PatchedTargetActionCommandValue[TMetadata]{}, errIterAdd
		}

		paramFileName := getParamFileName(id.Message.GetActionId(), len(paramFiles))
		arguments, paramFileContents, spilled, err := spillArguments(
			argumentGroups,
			argsView.Message.GetUseParamFile(),
			commandLineSizeBytes,
			append(slices.Clone(outputDirectoryPath), path.MustNewComponent(paramFileName)).GetUNIXString(),
		)
		if err != nil {
			return PatchedTargetActionCommandValue[TMetadata]{}, err
		}
		if spilled {
			fileContents, err := model_filesystem.CreateFileMerkleTree(
				ctx,
				fileCreationParameters,
				cdc.NewBytesPeeker(paramFileContents),
				model_filesystem.NewSimpleFileMerkleTreeCapturer(e),
			)
			if err != nil {
				return PatchedTargetActionCommandValue[TMetadata]{}, fmt.Errorf("failed to create param file: %w", err)
			}
			paramFiles = append(paramFiles, model_core.NewPatchedMessage(
				(&model_analysis_pb.TargetActionCommand_Value_ParamFileBuilder{}).
					SetName(paramFileName).
					SetProperties(
						(&model_filesystem_pb.FilePropertiesBuilder{}).
							SetContents(fileContents.Message).Build(),
					).Build(),
				fileContents.Patcher,
			))
		}
		for _, argument := range arguments {
			commandLineSizeBytes += len(argument) + 1
			if err := argumentsBuilder.PushChild(model_core.NewSimplePatchedMessage[TMetadata](newArgumentListLeaf(argument))); err != nil {
				return PatchedTargetActionCommandValue[TMetadata]{}, err
			}
		}
	}
	argumentsList, err := argumentsBuilder.FinalizeList()
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, err
	}

	// Copy the root of the B-tree of environment variables into
	// the command. As B-trees are in normal form, the root can be
	// copied as is.
	// TODO: Also respect use_default_shell_env.
	env, err := spill.GetList(ctx, analysisReaders.TargetActionDefinition, actionDefinition, model_analysis_pb.TargetActionDefinitionView.GetEnv)
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, fmt.Errorf("failed to get environment variables: %w", err)
	}
	environmentVariablesPatcher := model_core.NewReferencePatcher[TMetadata]()
	environmentVariables := model_core.EmbedView(environmentVariablesPatcher, env, model_core.NewExistingObjectMetadataCreator(env.OutgoingReferences, e))

	// The provided output path pattern is relative to the output
	// directory of the current configuration and package. Prepend
	// pathname components to make it relative to the input root.
	packageRelativeOutputPathPattern, err := spill.Get(ctx, analysisReaders.TargetActionDefinition, actionDefinition, model_analysis_pb.TargetActionDefinitionView.GetOutputPathPattern)
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, fmt.Errorf("failed to get output path pattern: %w", err)
	}
	// The pattern refers to objects created using the action
	// encoder, meaning it can be embedded into the command as is.
	outputPathPattern := model_command.NewPathPatternMatchingEverything[TMetadata]()
	if packageRelativeOutputPathPattern.Message.IsSet() {
		outputPathPattern = model_core.Patch(e, packageRelativeOutputPathPattern)
	}
	outputPathPattern, err = model_command.PrependDirectoryToPathPattern(
		ctx,
		newActionBTreeOptions(referenceFormat, e),
		actionEncoders.Creators.CommandPathPattern,
		actionEncoders.Creators.CommandPathPatternChildList,
		outputDirectoryPath,
		outputPathPattern,
	)
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, err
	}

	// Construct the command of the action.
	command, err := buildCommand(
		ctx,
		&actionEncoders.Creators,
		referenceFormat,
		e,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory((*path.Trace)(nil).GetUNIXString()),
		model_core.Nested(directoryCreationParametersMessage, directoryCreationParametersMessage.Message.GetDirectoryCreationParameters()),
		model_core.Nested(fileCreationParametersMessage, fileCreationParametersMessage.Message.GetFileCreationParameters()),
		buildAllPatched(argumentsList),
		model_core.NewPatchedMessage(environmentVariables, environmentVariablesPatcher),
		outputPathPattern,
	)
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, err
	}
	createdCommand, err := actionEncoders.Creators.CommandCommand.CreateObject(model_core.BuildPatched(command))
	if err != nil {
		return PatchedTargetActionCommandValue[TMetadata]{}, err
	}

	return model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.TargetActionCommand_ValueBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(ctx, e)
		if err != nil {
			return nil, err
		}
		paramFilesBuilder := make([]protorecord.Built[model_analysis_pb.TargetActionCommand_Value_ParamFileView], 0, len(paramFiles))
		for _, paramFile := range paramFiles {
			paramFilesBuilder = append(paramFilesBuilder, paramFile.Merge(patcher))
		}
		paramFiles = nil
		return (&model_analysis_pb.TargetActionCommand_ValueBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetParamFiles(protorecord.BuildRepeatedMessage(paramFilesBuilder...)), nil
	})
}

// maximumCommandLineSizeBytes is the size of the command line above
// which arguments of Args objects for which Args.use_param_file() was
// called are spilled to param files. This is the default value of
// Bazel's --min_param_file_size, which accounts for Windows limiting
// command lines to 32767 characters.
const maximumCommandLineSizeBytes = 32768

// paramFileArgumentSizeBytesEstimate is the size of the command line
// that is reserved for every Args object, so that the arguments
// referring to param files fit. This is the value Bazel uses.
const paramFileArgumentSizeBytesEstimate = 512

// getParamFileName returns the name of the file to which arguments of
// an action are spilled. Each action has an input root of its own, so
// the name only needs to be distinct from those of the files the
// target declares.
func getParamFileName(actionID []byte, index int) string {
	hash := sha256.Sum256(actionID)
	return fmt.Sprintf("params-%s-%d", hex.EncodeToString(hash[:16]), index)
}

// spillArguments returns the arguments that an Args object places on
// the command line, given the arguments yielded by each of its
// Args.add*() calls and the size of the command line so far. If
// Args.use_param_file() was called, and use_always was set or the
// command line would otherwise exceed maximumCommandLineSizeBytes, the
// arguments are spilled to a param file at the provided path, of which
// the contents are returned.
//
// Like Bazel, the flag_per_line format joins the arguments of every
// call that yields two or more of them into a single argument, the
// first being separated from the others by '=', or omitted if empty.
// This is done regardless of whether the arguments are spilled. Only
// flags are spilled. Other arguments remain on the command line,
// following the argument that refers to the param file.
func spillArguments(argumentGroups [][]string, useParamFile model_analysis_pb.Args_UseParamFileView, commandLineSizeBytes int, paramFilePath string) ([]string, []byte, bool, error) {
	var arguments []string
	if !useParamFile.IsSet() {
		for _, group := range argumentGroups {
			arguments = append(arguments, group...)
		}
		return arguments, nil, false, nil
	}

	format := useParamFile.GetFormat()
	for _, group := range argumentGroups {
		if format == model_analysis_pb.Args_UseParamFile_FLAG_PER_LINE && len(group) >= 2 {
			joined := strings.Join(group[1:], " ")
			if group[0] != "" {
				joined = group[0] + "=" + joined
			}
			arguments = append(arguments, joined)
		} else {
			arguments = append(arguments, group...)
		}
	}
	if !useParamFile.GetUseAlways() {
		for _, argument := range arguments {
			commandLineSizeBytes += len(argument) + 1
		}
		if commandLineSizeBytes <= maximumCommandLineSizeBytes {
			return arguments, nil, false, nil
		}
	}

	paramFileArgPrefix, paramFileArgSuffix, err := splitArgsTemplate(useParamFile.GetParamFileArg())
	if err != nil {
		return nil, nil, false, fmt.Errorf("invalid param file argument %#v: %w", useParamFile.GetParamFileArg(), err)
	}
	unspilledArguments := []string{paramFileArgPrefix + paramFilePath + paramFileArgSuffix}
	var paramFileContents []byte
	for _, argument := range arguments {
		switch format {
		case model_analysis_pb.Args_UseParamFile_MULTILINE:
			paramFileContents = append(paramFileContents, argument...)
		case model_analysis_pb.Args_UseParamFile_SHELL:
			paramFileContents = append(paramFileContents, shellquote.Join(argument)...)
		case model_analysis_pb.Args_UseParamFile_FLAG_PER_LINE:
			if !strings.HasPrefix(argument, "--") {
				unspilledArguments = append(unspilledArguments, argument)
				continue
			}
			paramFileContents = append(paramFileContents, argument...)
		default:
			return nil, nil, false, errors.New("unknown param file format")
		}
		paramFileContents = append(paramFileContents, '\n')
	}
	return unspilledArguments, paramFileContents, true, nil
}

// directoryExpander implements the DirectoryExpander type that is
// provided to the "map_each" callback used by Args.add_*(). It provides
// the ability to expand directories to a list of files.
type directoryExpander[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	context          context.Context
	environment      expandFileIfDirectoryEnvironment[TReference, TMetadata]
	directoryReaders *DirectoryReaders[TReference]
}

var _ eval.HasAttrs = (*directoryExpander[object.LocalReference, model_core.ReferenceMetadata])(nil)

// Repr writes the representation of the value.
func (directoryExpander[TReference, TMetadata]) Repr(_ *eval.Thread, p *eval.Printer) error {
	p.WriteString("<DirectoryExpander>")
	return nil
}

func (directoryExpander[TReference, TMetadata]) Type() string {
	return "DirectoryExpander"
}

func (directoryExpander[TReference, TMetadata]) Truth(*eval.Thread) (bool, error) {
	return true, nil
}

func (de *directoryExpander[TReference, TMetadata]) Attr(thread *eval.Thread, name string) (eval.Value, error) {
	switch name {
	case "expand":
		return eval.NewBuiltin("DirectoryExpander.expand", de.doExpand), nil
	default:
		return nil, eval.NoSuchAttrError{Value: de, Name: name}
	}
}

var directoryExpanderAttrNames = []string{
	"expand",
}

func (directoryExpander[TReference, TMetadata]) AttrNames(*eval.Thread) ([]string, error) {
	return directoryExpanderAttrNames, nil
}

func (de *directoryExpander[TReference, TMetadata]) doExpand(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	var file *model_starlark.File[TReference, TMetadata]
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"file", unpack.Bind(&file, unpack.Type[*model_starlark.File[TReference, TMetadata]]("File")),
	); err != nil {
		return nil, err
	}

	var files []eval.Value
	var errIter error
	for child := range expandFileIfDirectory(
		de.context,
		de.environment,
		de.directoryReaders,
		file,
		&errIter,
	) {
		files = append(files, child)
	}
	if errIter != nil {
		return nil, errIter
	}
	return eval.NewList(files), nil
}
