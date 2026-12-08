package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

func (c *baseComputer[TReference, TMetadata]) ComputeRepoPlatformHostPathValue(ctx context.Context, key model_analysis_pb.RepoPlatformHostPath_KeyView, e RepoPlatformHostPathEnvironment[TReference, TMetadata]) (PatchedRepoPlatformHostPathValue[TMetadata], error) {
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryCreationParametersMessage := e.GetDirectoryCreationParametersValue(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileCreationParametersMessage := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	repoPlatform := e.GetRegisteredRepoPlatformValue(&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{})
	if !gotActionEncoders ||
		!gotDirectoryCreationParameters ||
		!directoryCreationParametersMessage.IsSet() ||
		!gotDirectoryReaders ||
		!fileCreationParametersMessage.IsSet() ||
		!repoPlatform.IsSet() {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	referenceFormat := c.referenceFormat
	environmentVariableList := model_core.Patch(e, model_core.Nested(repoPlatform, repoPlatform.Message.GetRepoPlatform().GetEnvironmentVariables()))

	// Request that the worker captures a given path. Instead of
	// letting the operating system resolve the path, it is resolved
	// one component at a time, so that symbolic links that are
	// encountered can be captured as well.
	outputPathPattern, err := model_command.PrependDirectoryToPathPattern(
		ctx,
		newActionBTreeOptions(actionEncoders.Encoder, referenceFormat, e),
		repoPlatformHostPathOutputFilename,
		model_command.NewPathPatternMatchingEverything[TMetadata](),
	)
	if err != nil {
		environmentVariableList.Discard()
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
	}
	command, err := buildCommand(
		ctx,
		actionEncoders.Encoder,
		referenceFormat,
		e,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory((*path.Trace)(nil).GetUNIXString()),
		model_core.Nested(directoryCreationParametersMessage, directoryCreationParametersMessage.Message.GetDirectoryCreationParameters()),
		model_core.Nested(fileCreationParametersMessage, fileCreationParametersMessage.Message.GetFileCreationParameters()),
		newPlainArgumentList[TMetadata]("sh", "-c", repoPlatformHostPathCaptureScript, "sh", key.GetAbsolutePath()),
		environmentVariableList,
		outputPathPattern,
	)
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
	}
	createdCommand, err := model_core.MarshalAndEncodeDeterministic(
		command,
		referenceFormat,
		actionEncoders.Encoder,
	)
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to create command: %w", err)
	}

	// We can assume that paths outside the input root do not
	// resolve to any location inside the input root. It should
	// therefore be fine to run these actions with an empty input
	// root.
	inputRootReference, err := c.createMerkleTreeFromChangeTrackingDirectory(
		ctx,
		e,
		&changeTrackingDirectory[TReference, TMetadata]{},
		directoryCreationParameters,
		directoryReaders,
		/* fileCreationParameters = */ nil,
		/* patchedFiles = */ nil,
	)
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to create Merkle tree of root directory: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (protorecord.PayloadBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(ctx, e)
		if err != nil {
			return nil, err
		}
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference(inputRootReference.Merge(patcher)), nil
	})
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := model_core.MarshalAndEncodeDeterministic(action, referenceFormat, actionEncoders.Encoder)
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to encode action: %w", err)
	}

	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.SuccessfulActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(ctx, createdAction, e)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(repoPlatform.Message.GetRepoPlatform().GetExecPkixPublicKey()).
				SetActionReference(actionReference.Build()).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(600).Build()).Build()), nil
	})
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to create action result key: %w", err)
	}
	actionResult := e.GetSuccessfulActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	outputs, err := model_parser.MaybeDereference(ctx, directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}
	outputDirectory, err := model_filesystem.DirectoryLookupChild(
		ctx,
		directoryReaders.DirectoryEntries,
		model_core.Nested(outputs, outputs.Message.GetOutputRoot()),
		path.MustNewComponent(repoPlatformHostPathOutputFilename),
	)
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to look up output directory: %w", err)
	}
	if !outputDirectory.IsSet() {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, errors.New("action did not yield an output directory")
	}

	// Merge the captured file or directory and the symbolic links
	// that were followed into a single root directory.
	loadOptions := &changeTrackingDirectoryLoadOptions[TReference]{
		context:                ctx,
		directoryEntriesReader: directoryReaders.DirectoryEntries,
	}
	var rootDirectory changeTrackingDirectory[TReference, TMetadata]
	for _, name := range []string{"captured", "symlinks"} {
		directory, err := model_filesystem.DirectoryLookupChild(ctx, directoryReaders.DirectoryEntries, outputDirectory, path.MustNewComponent(name))
		if err != nil {
			return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to look up %#v directory: %w", name, err)
		}
		if directory.IsSet() {
			if err := rootDirectory.mergeDirectoryMessage(newUnmodifiedDirectoryFromContents(directory), loadOptions); err != nil {
				return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to merge %#v directory: %w", name, err)
			}
		}
	}

	// If the path could be resolved, the action creates a symbolic
	// link pointing to the location of the captured file or
	// directory. Find symbolic links contained in it that point to
	// locations outside of it.
	var uncapturedSymlinkPaths []string
	finalNode, _, err := model_filesystem.DirectoryLookupNode(ctx, directoryReaders.DirectoryEntries, outputDirectory, path.MustNewComponent("final"))
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to look up location of captured path: %w", err)
	}
	if finalNode.IsSet() {
		finalPath := finalNode.Message.GetSymlink().GetTarget()
		d := &rootDirectory
		var components []string
		for _, componentStr := range strings.Split(strings.TrimPrefix(finalPath, "/"), "/") {
			component, ok := path.NewComponent(componentStr)
			if !ok {
				return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("invalid location of captured path %#v", finalPath)
			}
			components = append(components, componentStr)
			if err := d.maybeLoadContents(loadOptions); err != nil {
				return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
			}
			child, ok := d.directories[component]
			if !ok {
				// Captured path is a regular file.
				d = nil
				break
			}
			d = child
		}
		if d != nil {
			if err := findUncapturedRepoPlatformSymlinks(d, loadOptions, components, 0, &uncapturedSymlinkPaths); err != nil {
				return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
			}
		}
	}

	if err := rewriteRepoPlatformSymlinks(&rootDirectory, loadOptions, 0); err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
	}

	group, groupCtx := errgroup.WithContext(ctx)
	var createdRootDirectory model_filesystem.CreatedDirectory[TMetadata]
	group.Go(func() error {
		return model_filesystem.CreateDirectoryMerkleTree(
			groupCtx,
			semaphore.NewWeighted(1),
			group,
			directoryCreationParameters,
			&capturableChangeTrackingDirectory[TReference, TMetadata]{
				options: &capturableChangeTrackingDirectoryOptions[TReference, TMetadata]{
					context:                groupCtx,
					directoryEntriesReader: directoryReaders.DirectoryEntries,
					objectCapturer:         e,
				},
				directory: &rootDirectory,
			},
			model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
			&createdRootDirectory,
		)
	})
	if err := group.Wait(); err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	value := &model_analysis_pb.RepoPlatformHostPath_ValueBuilder{}
	model_filesystem.SetCreatedDirectoryEntries(&createdRootDirectory, patcher, value.SetRootDirectory)
	sort.Strings(uncapturedSymlinkPaths)
	value.SetUncapturedSymlinkPaths(protorecord.BuildRepeatedString(uncapturedSymlinkPaths...))
	return model_core.NewPatchedMessage(value, patcher), nil
}

// repoPlatformHostPathOutputFilename is the name of the directory in
// which the action run by RepoPlatformHostPath stores its results.
const repoPlatformHostPathOutputFilename = "output"

// repoPlatformHostPathCaptureScript is a shell script that is run by
// RepoPlatformHostPath to capture a path on a worker of the repo
// platform. It resolves the path one component at a time. Any symbolic
// links that are encountered are recreated in "output/symlinks" at
// their original location, while the file or directory that the path
// resolves to is copied to "output/captured" without following any
// symbolic links contained in it. Its location is stored in the
// symbolic link "output/final".
//
// Paths that cannot be resolved (e.g., because they don't exist, or
// contain a cycle of symbolic links) yield the symbolic links that were
// encountered before resolution failed.
const repoPlatformHostPathCaptureScript = `set -eu
remaining=$1
current=
symlinks=0
mkdir -p output/captured output/symlinks
capture() {
	mkdir -p "output/captured${1%/*}"
	cp -RP "$1" "output/captured$1"
	ln -s "$1" output/final
	exit 0
}
while [ -n "$remaining" ]; do
	case $remaining in
	*/*)
		component=${remaining%%/*}
		remaining=${remaining#*/}
		;;
	*)
		component=$remaining
		remaining=
		;;
	esac
	case $component in
	'' | .) ;;
	..) current=${current%/*} ;;
	*)
		candidate=$current/$component
		if [ -L "$candidate" ]; then
			symlinks=$((symlinks + 1))
			[ "$symlinks" -le 40 ] || exit 0
			target=$(readlink "$candidate")
			mkdir -p "output/symlinks$current"
			[ -L "output/symlinks$candidate" ] || ln -s "$target" "output/symlinks$candidate"
			case $target in
			/*) current= ;;
			esac
			remaining=$target${remaining:+/$remaining}
		elif [ -z "$remaining" ]; then
			[ -e "$candidate" ] || exit 0
			capture "$candidate"
		elif [ -d "$candidate" ]; then
			current=$candidate
		else
			exit 0
		fi
		;;
	esac
done
[ -z "$current" ] || capture "$current"
`

// findUncapturedRepoPlatformSymlinks traverses a directory that was
// captured by RepoPlatformHostPath, and returns the absolute paths of
// all symbolic links contained in it whose targets may lie outside
// the directory.
func findUncapturedRepoPlatformSymlinks[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	d *changeTrackingDirectory[TReference, TMetadata],
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	dComponents []string,
	maximumEscapementLevels uint32,
	uncapturedSymlinkPaths *[]string,
) error {
	if d.maximumSymlinkEscapementLevelsAtMost(maximumEscapementLevels) {
		return nil
	}
	if err := d.maybeLoadContents(loadOptions); err != nil {
		return err
	}
	for name, target := range d.symlinks {
		escapementCounter := model_filesystem.NewEscapementCountingScopeWalker()
		if err := path.Resolve(target, escapementCounter); err != nil {
			return fmt.Errorf("failed to resolve target of symbolic link %#v: %w", "/"+strings.Join(append(dComponents, name.String()), "/"), err)
		}
		if levels := escapementCounter.GetLevels(); levels == nil || *levels > maximumEscapementLevels {
			*uncapturedSymlinkPaths = append(*uncapturedSymlinkPaths, "/"+strings.Join(append(dComponents, name.String()), "/"))
		}
	}
	for name, child := range d.directories {
		if err := findUncapturedRepoPlatformSymlinks(child, loadOptions, append(dComponents, name.String()), maximumEscapementLevels+1, uncapturedSymlinkPaths); err != nil {
			return err
		}
	}
	return nil
}

// rewriteRepoPlatformSymlinks traverses the root directory of the
// file system of the repo platform, and rewrites the targets of all
// symbolic links, so that they no longer contain absolute paths or
// escape the root directory.
func rewriteRepoPlatformSymlinks[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	d *changeTrackingDirectory[TReference, TMetadata],
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	depth uint32,
) error {
	if d.maximumSymlinkEscapementLevelsAtMost(depth) {
		return nil
	}
	if err := d.maybeLoadContents(loadOptions); err != nil {
		return err
	}
	for name, target := range d.symlinks {
		targetPath, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
		if err := path.Resolve(target, scopeWalker); err != nil {
			return fmt.Errorf("invalid target for symbolic link %#v: %w", name.String(), err)
		}
		if newTarget, ok := rewriteRepoPlatformSymlinkTarget(targetPath.GetUNIXString(), depth); ok {
			d.symlinks[name] = path.UNIXFormat.NewParser(newTarget)
		}
	}
	for _, child := range d.directories {
		if err := rewriteRepoPlatformSymlinks(child, loadOptions, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// rewriteRepoPlatformSymlinkTarget rewrites the target of a symbolic
// link captured from the repo platform, given the number of
// directories between the root directory and the symbolic link.
// Absolute targets are made relative. As "/.." resolves to "/", any
// leading ".." components that escape the root directory are removed.
func rewriteRepoPlatformSymlinkTarget(target string, depth uint32) (string, bool) {
	isAbsolute := strings.HasPrefix(target, "/")
	var components []string
	if isAbsolute {
		components = slices.Repeat([]string{".."}, int(depth))
	}
	for _, component := range strings.Split(target, "/") {
		if component != "" && component != "." {
			components = append(components, component)
		}
	}
	dotDots := 0
	for dotDots < len(components) && components[dotDots] == ".." {
		dotDots++
	}
	if dotDots > int(depth) {
		components = components[dotDots-int(depth):]
	} else if !isAbsolute {
		return target, false
	}
	if len(components) == 0 {
		return ".", true
	}
	return strings.Join(components, "/"), true
}

// RepoPlatformHostPathEnvironmentForTesting is used to generate mocks
// for testing ComputeRepoPlatformHostPathValue().
type RepoPlatformHostPathEnvironmentForTesting RepoPlatformHostPathEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
