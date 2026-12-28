package analysis

import (
	"context"
	"fmt"
	"strings"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoPlatformImageWhichValue(ctx context.Context, key model_analysis_pb.RepoPlatformImageWhich_KeyView, e RepoPlatformImageWhichEnvironment[TReference, TMetadata]) (PatchedRepoPlatformImageWhichValue[TMetadata], error) {
	repoPlatformName := key.GetRepoPlatformName()
	program, ok := path.NewComponent(key.GetProgram())
	if !ok {
		return PatchedRepoPlatformImageWhichValue[TMetadata]{}, fmt.Errorf("invalid program name %#v", key.GetProgram())
	}
	pathValue := e.GetRepoEnvironmentVariableValue(
		(&model_analysis_pb.RepoEnvironmentVariable_KeyBuilder{}).
			SetEnvironmentVariableName("PATH").
			SetRepoPlatformName(repoPlatformName),
	)
	if !pathValue.IsSet() {
		return PatchedRepoPlatformImageWhichValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Unlike shells, which use a built-in default if PATH is not
	// set, require that it is set, as shells don't agree on a
	// default.
	template := pathValue.Message.GetValue()
	if !template.IsSet() {
		return PatchedRepoPlatformImageWhichValue[TMetadata]{}, fmt.Errorf("which(%#[1]v) on repo platform %#[2]v: PATH is not set; provide --repo_platform_env=%[2]s=PATH=<value>", program.String(), repoPlatformName)
	}
	pathStr, err := model_command.ExpandStringTemplate(template, func() (string, error) {
		return fixedInputRootPath.GetUNIXString(), nil
	})
	if err != nil {
		return PatchedRepoPlatformImageWhichValue[TMetadata]{}, fmt.Errorf("environment variable \"PATH\": %w", err)
	}

	// Search the entries of PATH in order. Stop at the first entry
	// containing an executable file having the provided name, so
	// that the value does not depend on the entries following it.
	//
	// TODO: PATH is parsed as a list of UNIX pathnames separated by
	// colons, as only images of Linux are supported. Images of
	// Windows separate them by semicolons.
	for entry := range strings.SplitSeq(pathStr, ":") {
		// Like Bazel's which(), skip empty and relative entries.
		// A shell would search the working directory.
		entryParser := path.UNIXFormat.NewParser(entry)
		if path.Resolve(entryParser, path.NewAbsoluteScopeWalker(path.VoidComponentWalker)) != nil {
			continue
		}
		entryPath, exists, err := cleanRepoPlatformImagePath(e, repoPlatformName, entryParser)
		if err != nil {
			return PatchedRepoPlatformImageWhichValue[TMetadata]{}, err
		}
		if !exists {
			continue
		}
		if len(entryPath) > 0 && entryPath[0] == fixedInputRootComponent {
			return PatchedRepoPlatformImageWhichValue[TMetadata]{}, fmt.Errorf("which(%#v) on repo platform %#v: PATH entry %#v is inside the input root; which() searches the image", program.String(), repoPlatformName, entry)
		}
		programPath := append(entryPath, program)
		pathType := e.GetRepoPlatformImagePathTypeValue(
			(&model_analysis_pb.RepoPlatformImagePathType_KeyBuilder{}).
				SetRepoPlatformName(repoPlatformName).
				SetPath(getRepoPlatformImagePathString(programPath)),
		)
		if !pathType.IsSet() {
			return PatchedRepoPlatformImageWhichValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		if pathType.Message.GetType() == model_analysis_pb.RepoPlatformImagePathType_Value_EXECUTABLE_FILE {
			return model_core.NewSimplePatchedMessage[TMetadata](
				(&model_analysis_pb.RepoPlatformImageWhich_ValueBuilder{}).
					SetPath(getRepoPlatformImagePathString(programPath)),
			), nil
		}
	}
	return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.RepoPlatformImageWhich_ValueBuilder{}), nil
}

// RepoPlatformImageWhichEnvironmentForTesting is used to generate mocks
// for testing ComputeRepoPlatformImageWhichValue().
type RepoPlatformImageWhichEnvironmentForTesting RepoPlatformImageWhichEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
