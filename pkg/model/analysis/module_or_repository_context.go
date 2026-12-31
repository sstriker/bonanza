package analysis

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/syntax"
	"bonanza.build/pkg/starlark/unpack"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/kballard/go-shellquote"
)

// repoRuleStableInputRootPathUUID is a randomly generated UUID that is
// sent to workers for all actions that belong to repository rules and
// module extensions. This causes the working directory path of these
// actions to be stable.
const repoRuleStableInputRootPathUUID = "c6add83b-eeae-4755-9dde-68ad80fed342"

type moduleOrRepositoryContextEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ObjectCapturer[TReference, TMetadata]

	ActionEncodersObjectGetter[TReference, TMetadata]
	ActionResultValueGetter[TReference, TMetadata]
	ArchiveContentsValueGetter[TReference, TMetadata]
	DirectoryCreationParametersObjectGetter
	DirectoryCreationParametersValueGetter[TReference]
	DirectoryAccessParametersObjectGetter[TReference]
	FileCreationParametersObjectGetter
	FileCreationParametersValueGetter[TReference]
	FileAccessParametersObjectGetter[TReference]
	HTTPArchiveContentsValueGetter[TReference, TMetadata]
	HTTPFileContentsValueGetter[TReference, TMetadata]
	RegisteredRepoPlatformValueGetter[TReference]
	RepoCredentialHostsValueGetter[TReference]
	RepoEnvironmentVariableValueGetter[TReference]
	RepoPlatformEnvironmentVariablesValueGetter[TReference]
	RepoPlatformExecPkixPublicKeyValueGetter[TReference]
	RepoPlatformHasImageValueGetter[TReference]
	RepoPlatformHostPathValueGetter[TReference]
	RepoPlatformImagePathTypeValueGetter[TReference]
	RepoPlatformImagePathValueGetter[TReference]
	RepoPlatformImageWhichValueGetter[TReference]
	RepoPlatformOperatingSystemValueGetter[TReference]
	SourceTreeValueGetter[TReference]
	RootModuleValueGetter[TReference]
	StableInputRootPathObjectGetter
	SuccessfulActionResultValueGetter[TReference, TMetadata]
}

type moduleOrRepositoryContext[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	computer         *baseComputer[TReference, TMetadata]
	context          context.Context
	environment      moduleOrRepositoryContextEnvironment[TReference, TMetadata]
	subdirectoryPath path.ComponentPath

	// The kind ("module extension" or "repository rule") and the
	// canonical Starlark identifier of what is evaluated using this
	// context, which are reported in errors.
	kind       string
	identifier label.CanonicalStarlarkIdentifier
	// The name of the repo platform on which the module extension
	// or repository rule is evaluated.
	repoPlatformName path.Component

	// Hosts for which commands run by execute() may obtain
	// credentials.
	credentialHosts    []string
	gotCredentialHosts bool

	actionCreators                     *ActionCreators[TMetadata]
	actionReaders                      *ActionReaders[TReference]
	defaultWorkingDirectoryPath        *model_starlark.BarePath
	directoryCreationParameters        *model_filesystem.DirectoryCreationParameters
	directoryCreationParametersMessage model_core.Message[model_filesystem_pb.DirectoryCreationParametersView, TReference]
	directoryLoadOptions               *changeTrackingDirectoryLoadOptions[TReference]
	directoryReaders                   *DirectoryReaders[TReference]
	externalPath                       *model_starlark.BarePath
	fileCreationParameters             *model_filesystem.FileCreationParameters
	fileCreationParametersMessage      model_core.Message[model_filesystem_pb.FileCreationParametersView, TReference]
	fileReader                         *model_filesystem.FileReader[TReference]
	pathUnpackerInto                   unpack.UnpackerInto[*model_starlark.BarePath]
	repoEnvironmentVariables           map[string]string
	repoPlatform                       model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, TReference]
	repoPlatformHasImage               model_core.Message[model_analysis_pb.RepoPlatformHasImage_ValueView, TReference]
	repoPlatformOperatingSystem        model_core.Message[model_analysis_pb.RepoPlatformOperatingSystem_ValueView, TReference]
	stableInputRootPath                *model_starlark.BarePath
	virtualRootScopeWalkerFactory      *path.VirtualRootScopeWalkerFactory

	inputRootDirectory *changeTrackingDirectory[TReference, TMetadata]
	// Names of repos that have been accessed by the module
	// extension or repository rule. These are placed in the input
	// root directory, but their contents are only loaded on demand.
	// The contents of these repos are only loaded in full when
	// executing commands. They cannot be modified, as writing
	// outside the repo's own directory is not permitted.
	addedExternalRepos map[path.Component]struct{}
	// Paths of SourceTree values that have been merged into the
	// input root directory. Source trees may also contain parts of
	// other repos, meaning the presence of external/${repo} in the
	// input root does not imply that the repo has been accessed.
	loadedSourceTreePaths map[string]struct{}
	patchedFiles          filesystem.FileReader
	patchedFilesWriter    *model_filesystem.SectionWriter
}

// newModuleOrRepositoryContext creates the context in which a module
// extension or repository rule is evaluated. The name of the repo
// platform on which it is evaluated is the one that RepoStrategy
// returned, which callers request together with their other initial
// dependencies.
func (c *baseComputer[TReference, TMetadata]) newModuleOrRepositoryContext(ctx context.Context, e moduleOrRepositoryContextEnvironment[TReference, TMetadata], subdirectoryPath path.ComponentPath, kind string, identifier label.CanonicalStarlarkIdentifier, repoPlatformNameStr string) (*moduleOrRepositoryContext[TReference, TMetadata], error) {
	repoPlatformName, ok := path.NewComponent(repoPlatformNameStr)
	if !ok {
		return nil, fmt.Errorf("invalid repo platform name %#v", repoPlatformNameStr)
	}
	return &moduleOrRepositoryContext[TReference, TMetadata]{
		computer:         c,
		context:          ctx,
		environment:      e,
		subdirectoryPath: subdirectoryPath,
		kind:             kind,
		identifier:       identifier,
		repoPlatformName: repoPlatformName,

		inputRootDirectory:    &changeTrackingDirectory[TReference, TMetadata]{},
		addedExternalRepos:    map[path.Component]struct{}{},
		loadedSourceTreePaths: map[string]struct{}{},
	}, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) release() {
	if mrc.patchedFiles != nil {
		mrc.patchedFiles.Close()
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) resolveRepoDirectory() (*changeTrackingDirectory[TReference, TMetadata], error) {
	repoDirectory := mrc.inputRootDirectory
	for _, component := range mrc.subdirectoryPath {
		childDirectory, ok := repoDirectory.directories[component]
		if !ok {
			return nil, errors.New("repository rule removed its own repository directory")
		}
		repoDirectory = childDirectory
	}
	return repoDirectory, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetActionEncoders() {
	if mrc.actionCreators == nil {
		if v, ok := mrc.environment.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{}); ok {
			mrc.actionReaders = &v.Readers
			mrc.actionCreators = &v.Creators
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetDirectoryCreationParameters() {
	mrc.maybeGetDirectoryReaders()
	if mrc.directoryCreationParameters == nil {
		if v, ok := mrc.environment.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{}); ok {
			mrc.directoryCreationParameters = v
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetDirectoryCreationParametersMessage() {
	if !mrc.directoryCreationParametersMessage.IsSet() {
		if v := mrc.environment.GetDirectoryCreationParametersValue(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{}); v.IsSet() {
			mrc.directoryCreationParametersMessage = model_core.Nested(v, v.Message.GetDirectoryCreationParameters())
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetDirectoryReaders() {
	if mrc.directoryReaders == nil {
		if v, ok := mrc.environment.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}); ok {
			mrc.directoryReaders = v
			mrc.directoryLoadOptions = &changeTrackingDirectoryLoadOptions[TReference]{
				context:                mrc.context,
				directoryEntriesReader: v.DirectoryEntries,
				partialDirectoryLoader: mrc,
			}
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetFileCreationParameters() {
	if mrc.fileCreationParameters == nil {
		if v, ok := mrc.environment.GetFileCreationParametersObject(&model_analysis_pb.FileCreationParameters_KeyBuilder{}); ok {
			mrc.fileCreationParameters = v
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetFileCreationParametersMessage() {
	if !mrc.fileCreationParametersMessage.IsSet() {
		if v := mrc.environment.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{}); v.IsSet() {
			mrc.fileCreationParametersMessage = model_core.Nested(v, v.Message.GetFileCreationParameters())
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetFileReader() {
	if mrc.fileReader == nil {
		if v, ok := mrc.environment.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{}); ok {
			mrc.fileReader = v
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeInitializePatchedFiles() error {
	if mrc.patchedFiles == nil {
		patchedFiles, err := mrc.computer.filePool.NewFile(pool.ZeroHoleSource, 0)
		if err != nil {
			return err
		}
		mrc.patchedFiles = patchedFiles
		mrc.patchedFilesWriter = model_filesystem.NewSectionWriter(patchedFiles)
	}
	return nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetRepoEnvironmentVariables() error {
	if mrc.repoEnvironmentVariables == nil {
		// Only request the environment variables, so that
		// changes to other properties of the repo platform
		// don't affect module extensions and repository rules
		// that enumerate them.
		mrc.maybeGetActionEncoders()
		environmentVariables := mrc.environment.GetRepoPlatformEnvironmentVariablesValue(
			(&model_analysis_pb.RepoPlatformEnvironmentVariables_KeyBuilder{}).SetRepoPlatformName(mrc.repoPlatformName.String()),
		)
		if mrc.actionReaders == nil || !environmentVariables.IsSet() {
			return evaluation.ErrMissingDependency
		}
		environment, err := getRepoEnvironmentVariables(
			mrc.context,
			mrc.actionReaders.CommandEnvironmentVariableList,
			environmentVariables,
			mrc.getStableInputRootPathString,
		)
		if err != nil {
			return err
		}
		mrc.repoEnvironmentVariables = environment
	}
	return nil
}

// maybeGetCredentialHosts obtains the names of the hosts for which
// commands run by execute() may obtain credentials. Commands of rules
// for which no hosts are listed don't depend on the access to any
// host, so that their keys are the same for every build.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetCredentialHosts() error {
	if !mrc.gotCredentialHosts {
		repoCredentialHosts := mrc.environment.GetRepoCredentialHostsValue(
			(&model_analysis_pb.RepoCredentialHosts_KeyBuilder{}).SetCanonicalStarlarkIdentifier(mrc.identifier.String()),
		)
		if !repoCredentialHosts.IsSet() {
			return evaluation.ErrMissingDependency
		}
		mrc.credentialHosts = repoCredentialHosts.Message.GetHosts().ToSlice()
		mrc.gotCredentialHosts = true
	}
	return nil
}

// newNoWorkersError returns the error to report if the module extension
// or repository rule needs a host, but is evaluated on a repo platform
// that has no workers. It states how to place it on one that does. On a
// repo platform that has a container image, files are captured from the
// image, meaning that only commands need workers.
//
// This cannot occur in Bazel, as a host is always present there.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) newNoWorkersError() error {
	hasImage, err := mrc.getRepoPlatformHasImage()
	if err != nil {
		return err
	}
	missing := "run commands on or to capture files from"
	if hasImage {
		missing = "run commands on"
	}
	return fmt.Errorf(
		"%s %#v is evaluated on repo platform %#v, which has no workers to %s; use --repo_strategy=%s=<platform> to evaluate it on a repo platform that has workers",
		mrc.kind,
		mrc.identifier.String(),
		mrc.repoPlatformName.String(),
		missing,
		mrc.identifier.GetStarlarkIdentifier().String(),
	)
}

// getRepoPlatformHasImage returns whether the repo platform on which
// the module extension or repository rule is evaluated has a container
// image.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getRepoPlatformHasImage() (bool, error) {
	if !mrc.repoPlatformHasImage.IsSet() {
		mrc.repoPlatformHasImage = mrc.environment.GetRepoPlatformHasImageValue((&model_analysis_pb.RepoPlatformHasImage_KeyBuilder{}).SetRepoPlatformName(mrc.repoPlatformName.String()))
		if !mrc.repoPlatformHasImage.IsSet() {
			return false, evaluation.ErrMissingDependency
		}
	}
	return mrc.repoPlatformHasImage.Message.GetHasImage(), nil
}

// getRepoPlatformWorkersOrImage returns the PKIX public key of the
// workers of the repo platform, or nil if it has none, and whether
// paths outside the input root need to be resolved in its container
// image. A repo platform with workers has no image, as
// RegisteredRepoPlatform refuses the combination, meaning that
// RepoPlatformHasImage is only requested for ones without workers.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getRepoPlatformWorkersOrImage() ([]byte, bool, error) {
	execPKIXPublicKey, gotExecPKIXPublicKey := getRepoPlatformExecPKIXPublicKey(mrc.environment, mrc.repoPlatformName.String())
	if !gotExecPKIXPublicKey {
		return nil, false, evaluation.ErrMissingDependency
	}
	if execPKIXPublicKey != nil {
		return execPKIXPublicKey, false, nil
	}
	hasImage, err := mrc.getRepoPlatformHasImage()
	return nil, hasImage, err
}

// getRepoPlatformImagePath resolves a path outside the input root in
// the container image of the repo platform. Only what the path resolves
// to is requested, so that the module extension or repository rule
// does not depend on the image as a whole. If the path does not exist,
// false is returned.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getRepoPlatformImagePath(repoPlatformPath *path.Builder) (model_core.Message[model_analysis_pb.RepoPlatformImagePath_ValueView, TReference], bool, error) {
	imagePath, exists, err := cleanRepoPlatformImagePath(mrc.environment, mrc.repoPlatformName.String(), repoPlatformPath)
	if err != nil || !exists {
		return model_core.Message[model_analysis_pb.RepoPlatformImagePath_ValueView, TReference]{}, false, err
	}
	v := mrc.environment.GetRepoPlatformImagePathValue(
		(&model_analysis_pb.RepoPlatformImagePath_KeyBuilder{}).
			SetRepoPlatformName(mrc.repoPlatformName.String()).
			SetPath(getRepoPlatformImagePathString(imagePath)),
	)
	if !v.IsSet() {
		return model_core.Message[model_analysis_pb.RepoPlatformImagePath_ValueView, TReference]{}, false, evaluation.ErrMissingDependency
	}
	return v, v.Message.WhichNode() != model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, nil
}

// getRepoPlatformImagePathType returns the type of a path outside the
// input root in the container image of the repo platform. Unlike
// getRepoPlatformImagePath(), the caller does not depend on the
// contents of the file or directory to which the path resolves.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getRepoPlatformImagePathType(repoPlatformPath *path.Builder) (model_analysis_pb.RepoPlatformImagePathType_Value_Type, error) {
	imagePath, exists, err := cleanRepoPlatformImagePath(mrc.environment, mrc.repoPlatformName.String(), repoPlatformPath)
	if err != nil || !exists {
		return model_analysis_pb.RepoPlatformImagePathType_Value_NONEXISTENT, err
	}
	v := mrc.environment.GetRepoPlatformImagePathTypeValue(
		(&model_analysis_pb.RepoPlatformImagePathType_KeyBuilder{}).
			SetRepoPlatformName(mrc.repoPlatformName.String()).
			SetPath(getRepoPlatformImagePathString(imagePath)),
	)
	if !v.IsSet() {
		return model_analysis_pb.RepoPlatformImagePathType_Value_NONEXISTENT, evaluation.ErrMissingDependency
	}
	return v.Message.GetType(), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetRepoPlatform() {
	if !mrc.repoPlatform.IsSet() {
		mrc.repoPlatform = mrc.environment.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(mrc.repoPlatformName.String()))
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetRepoPlatformOperatingSystem() {
	if !mrc.repoPlatformOperatingSystem.IsSet() {
		mrc.repoPlatformOperatingSystem = mrc.environment.GetRepoPlatformOperatingSystemValue((&model_analysis_pb.RepoPlatformOperatingSystem_KeyBuilder{}).SetRepoPlatformName(mrc.repoPlatformName.String()))
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetStableInputRootPath() error {
	if mrc.virtualRootScopeWalkerFactory == nil {
		stableInputRootPath, ok := mrc.environment.GetStableInputRootPathObject((&model_analysis_pb.StableInputRootPath_KeyBuilder{}).SetRepoPlatformName(mrc.repoPlatformName.String()))
		if !ok {
			return evaluation.ErrMissingDependency
		}

		defaultWorkingDirectoryPath := stableInputRootPath
		for _, component := range mrc.subdirectoryPath {
			defaultWorkingDirectoryPath = defaultWorkingDirectoryPath.Append(component)
		}

		virtualRootScopeWalkerFactory, err := path.NewVirtualRootScopeWalkerFactory(stableInputRootPath, nil)
		if err != nil {
			return err
		}

		mrc.defaultWorkingDirectoryPath = defaultWorkingDirectoryPath
		mrc.stableInputRootPath = stableInputRootPath

		externalPath := stableInputRootPath.Append(model_starlark.ComponentExternal)
		mrc.externalPath = externalPath

		mrc.pathUnpackerInto = &externalRepoAddingPathUnpackerInto[TReference, TMetadata]{
			context: mrc,
			base: model_starlark.NewPathOrLabelOrStringUnpackerInto[TReference, TMetadata](
				func(canonicalRepo label.CanonicalRepo) (*model_starlark.BarePath, error) {
					// Map labels to paths under external/${repo}.
					return externalPath.Append(canonicalRepo.ToComponent()), nil
				},
				defaultWorkingDirectoryPath,
			),
		}
		mrc.virtualRootScopeWalkerFactory = virtualRootScopeWalkerFactory
	}
	return nil
}

// getStableInputRootPathString returns the stable input root path as a
// string. It can be provided to model_command.ExpandStringTemplate(),
// so that the stable input root path is only requested if string
// templates actually reference it.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getStableInputRootPathString() (string, error) {
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return "", err
	}
	return mrc.stableInputRootPath.GetUNIXString(), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeAddExternalRepo(repoName path.Component) error {
	if slices.Equal(mrc.subdirectoryPath, path.ComponentPath{model_starlark.ComponentExternal, repoName}) {
		// Path belongs to the repo that is currently being
		// constructed.
		return nil
	}
	if _, ok := mrc.addedExternalRepos[repoName]; ok {
		// Repo has already been added to the input root.
		return nil
	}
	if repoName == componentCopiedFromRepoPlatform {
		// Files on repo platforms are only added to the
		// input root on demand by maybeAddRepoPlatformPath().
		return nil
	}
	if _, err := label.NewCanonicalRepo(repoName.String()); err != nil {
		return fmt.Errorf("invalid canonical repo %#v: %w", repoName.String(), err)
	}

	// Path belongs to an external repo that is different from the
	// repo that is currently being constructed. Make the repo
	// accessible through the input root. Instead of merging the
	// source tree of the repo as a whole, its contents are loaded
	// on demand. This ensures that the module extension or
	// repository rule only depends on the parts of the repo that
	// are actually accessed.
	externalDirectory, err := mrc.inputRootDirectory.getOrCreateDirectory(model_starlark.ComponentExternal)
	if err != nil {
		return fmt.Errorf("failed to create directory %#v: %w", model_starlark.ComponentStrExternal, err)
	}
	if _, ok := externalDirectory.directories[repoName]; !ok {
		// Repo is not present yet. If it was present, it was
		// either placed there as a dependency of another
		// source tree, in which case it's partially present, or
		// because it was loaded completely.
		if externalDirectory.hasChild(repoName) {
			return fmt.Errorf("repo %#v conflicts with an existing file or symbolic link", repoName.String())
		}
		externalDirectory.setDirectorySimple(repoName, &changeTrackingDirectory[TReference, TMetadata]{
			partialSourceTreePath: (*path.Trace)(nil).Append(repoName),
		})
	}
	mrc.addedExternalRepos[repoName] = struct{}{}
	return nil
}

// loadSourceTreePath merges the SourceTree value of a path inside a
// repo into the input root. This method is called into by
// changeTrackingDirectory to load the contents of directories that
// are only partially present.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) loadSourceTreePath(sourceTreePath *path.Trace) error {
	if err := mrc.mergeSourceTree(sourceTreePath.GetUNIXString()); err != nil {
		return err
	}

	// The source tree contains the full contents of the requested
	// path. If the path refers to a directory, there is no need to
	// load any of its descendants on demand.
	if d, err := mrc.lookupExternalDirectory(sourceTreePath.ToComponentPath()); err != nil {
		return err
	} else if d != nil {
		d.clearPartialSourceTreePath()
	}
	return nil
}

// mergeSourceTree merges the SourceTree value of a given key path into
// the input root, so that the path and anything that is needed to
// resolve it can be accessed. In addition to the path itself, the
// source tree provides any files in other repos that symbolic links
// contained in it may point to.
//
// Directories belonging to repos that were not present in the input
// root are marked as being partially present, so that any of their
// remaining contents can be loaded on demand.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) mergeSourceTree(sourceTreePath string) error {
	if _, ok := mrc.loadedSourceTreePaths[sourceTreePath]; ok {
		return nil
	}
	mrc.maybeGetDirectoryReaders()
	sourceTree := mrc.environment.GetSourceTreeValue((&model_analysis_pb.SourceTree_KeyBuilder{}).
		SetPath(sourceTreePath))
	if mrc.directoryLoadOptions == nil || !sourceTree.IsSet() {
		return evaluation.ErrMissingDependency
	}

	reposRootDirectory := changeTrackingDirectory[TReference, TMetadata]{
		unmodifiedDirectory: newUnmodifiedDirectoryFromContents(model_core.Nested(sourceTree, sourceTree.Message.GetRootDirectory())),
	}
	if err := reposRootDirectory.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
		return err
	}
	if len(reposRootDirectory.files) > 0 || len(reposRootDirectory.symlinks) > 0 {
		return fmt.Errorf("source tree of path %#v contains files or symbolic links in its root directory", sourceTreePath)
	}

	if err := mrc.mergeReposRootDirectory(&reposRootDirectory); err != nil {
		return fmt.Errorf("failed to merge source tree of path %#v: %w", sourceTreePath, err)
	}
	mrc.loadedSourceTreePaths[sourceTreePath] = struct{}{}
	return nil
}

// mergeReposRootDirectory merges a directory containing parts of repos
// as siblings into the external/ directory of the input root. Repos that
// were not present are marked as being partially present.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) mergeReposRootDirectory(reposRootDirectory *changeTrackingDirectory[TReference, TMetadata]) error {
	externalDirectory, err := mrc.inputRootDirectory.getOrCreateDirectory(model_starlark.ComponentExternal)
	if err != nil {
		return fmt.Errorf("failed to create directory %#v: %w", model_starlark.ComponentStrExternal, err)
	}
	externalPath := (*path.Trace)(nil).Append(model_starlark.ComponentExternal)
	for _, name := range slices.SortedFunc(maps.Keys(reposRootDirectory.directories), func(a, b path.Component) int {
		return strings.Compare(a.String(), b.String())
	}) {
		repoDirectory := reposRootDirectory.directories[name]
		if existingDirectory, ok := externalDirectory.directories[name]; ok {
			if err := existingDirectory.mergeDirectoryAtPath(externalPath.Append(name), repoDirectory, mrc.directoryLoadOptions); err != nil {
				return fmt.Errorf("failed to merge repo %#v into %#v directory: %w", name.String(), model_starlark.ComponentStrExternal, err)
			}
		} else {
			if externalDirectory.hasChild(name) {
				return fmt.Errorf("repo %#v conflicts with an existing file or symbolic link", name.String())
			}
			if name != componentCopiedFromRepoPlatform {
				// Only the parts of the repo that are
				// needed are present.
				repoDirectory.partialSourceTreePath = (*path.Trace)(nil).Append(name)
			}
			externalDirectory.setDirectorySimple(name, repoDirectory)
		}
	}
	return nil
}

// mergeFileRootDirectory merges the directory hierarchy containing a
// file into the input root, and returns the absolute path of the file.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) mergeFileRootDirectory(fileRootDirectory *fileRootDirectory[TReference]) (*model_starlark.BarePath, error) {
	rootDirectory := &changeTrackingDirectory[TReference, TMetadata]{
		unmodifiedDirectory: newUnmodifiedDirectoryFromContents(fileRootDirectory.contents),
	}
	filePath := mrc.stableInputRootPath
	for _, component := range fileRootDirectory.prefix {
		filePath = filePath.Append(component)
	}
	for _, component := range fileRootDirectory.filePath {
		filePath = filePath.Append(component)
	}

	if err := rootDirectory.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
		return nil, err
	}
	reposRootDirectory := rootDirectory
	if len(fileRootDirectory.prefix) == 0 {
		// Output file. In addition to the file itself, the
		// directory may contain files in repos that are reached
		// through symbolic links.
		externalDirectory, ok := rootDirectory.directories[model_starlark.ComponentExternal]
		delete(rootDirectory.directories, model_starlark.ComponentExternal)
		if err := mrc.inputRootDirectory.mergeDirectory(rootDirectory, mrc.directoryLoadOptions); err != nil {
			return nil, fmt.Errorf("failed to merge output file %#v into the input root: %w", filePath.GetUNIXString(), err)
		}
		if !ok {
			return filePath, nil
		}
		if err := externalDirectory.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
			return nil, err
		}
		reposRootDirectory = externalDirectory
	}
	if err := mrc.mergeReposRootDirectory(reposRootDirectory); err != nil {
		return nil, err
	}
	return filePath, nil
}

// lookupExternalDirectory looks up a directory in the input root,
// given its path relative to the external/ directory.
// Symbolic links are not followed. If the path does not refer to a
// directory that is present in the input root, nil is returned.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) lookupExternalDirectory(directoryPath path.ComponentPath) (*changeTrackingDirectory[TReference, TMetadata], error) {
	d, ok := mrc.inputRootDirectory.directories[model_starlark.ComponentExternal]
	for _, component := range directoryPath {
		if !ok {
			return nil, nil
		}
		if err := d.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
			return nil, err
		}
		d, ok = d.directories[component]
	}
	if !ok {
		return nil, nil
	}
	return d, nil
}

// getPartialRepoDirectory returns the directory in the input root
// belonging to an external repo, if the path refers to a location
// inside a repo that is only partially present in the input root.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getPartialRepoDirectory(p *model_starlark.BarePath) (*changeTrackingDirectory[TReference, TMetadata], path.ComponentPath) {
	components := p.GetRelativeTo(mrc.externalPath)
	if len(components) < 1 {
		return nil, nil
	}
	externalDirectory, ok := mrc.inputRootDirectory.directories[model_starlark.ComponentExternal]
	if !ok {
		return nil, nil
	}
	repoDirectory, ok := externalDirectory.directories[components[0]]
	if !ok || repoDirectory.partialSourceTreePath == nil {
		return nil, nil
	}
	return repoDirectory, components
}

// maybePreloadPath loads a path inside a repo that is only partially
// present in the input root. This is not strictly necessary, as the
// contents of such repos are loaded on demand while resolving paths.
// However, loading the path in its entirety prevents the need for
// loading each of its components separately.
//
// This should only be called by operations that access the path, as
// it causes the module extension or repository rule to depend on the
// contents of the path. Merely constructing a path (e.g., using
// repository_ctx.path()) should not cause any data to be loaded.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybePreloadPath(p *model_starlark.BarePath) error {
	repoDirectory, components := mrc.getPartialRepoDirectory(p)
	if repoDirectory == nil || len(components) < 2 {
		return nil
	}

	// Don't load the path if it resides in a directory that has
	// already been loaded completely.
	d := repoDirectory
	for _, component := range components[1 : len(components)-1] {
		if err := d.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
			return err
		}
		dChild, ok := d.directories[component]
		if !ok {
			break
		}
		if dChild.partialSourceTreePath == nil {
			return nil
		}
		d = dChild
	}

	var sourceTreePath *path.Trace
	for _, component := range components {
		sourceTreePath = sourceTreePath.Append(component)
	}
	return mrc.loadSourceTreePath(sourceTreePath)
}

// resolveInputRootPath resolves a path, following any symbolic links
// contained in the input root. If the path resolves to a location
// inside the input root, a resolver pointing to that location is
// returned. Otherwise, the path of the location on the repo platform is
// returned.
//
// Errors for which isDanglingSymlinkError() returns true indicate that
// the path does not exist.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) resolveInputRootPath(p *model_starlark.BarePath) (*symlinkFollowingResolver[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]], *path.Builder, error) {
	r := newChangeTrackingDirectoryResolver(mrc.directoryLoadOptions, mrc.inputRootDirectory)
	r.allowAbsolutePaths = true
	repoPlatformPath, scopeWalker := path.EmptyBuilder.Join(mrc.virtualRootScopeWalkerFactory.New(r))
	if err := path.Resolve(p, path.NewLoopDetectingScopeWalker(scopeWalker)); err != nil {
		return nil, nil, err
	}
	if !r.isInRoot() {
		return nil, repoPlatformPath, nil
	}
	return r, nil, nil
}

// resolveExistingFile resolves a path that refers to an existing
// file, following any symbolic links contained in the input root. If
// the path resolves to a location inside the input root, the file is
// returned. Otherwise, the path at which the file is located on the
// repo platform is returned.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) resolveExistingFile(p *model_starlark.BarePath) (*changeTrackingFile[TReference, TMetadata], *path.Builder, error) {
	r, repoPlatformPath, err := mrc.resolveInputRootPath(p)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot resolve %#v: %w", p.GetUNIXString(), err)
	}
	if r == nil {
		return nil, repoPlatformPath, nil
	}
	f, ok := r.getFile()
	if !ok {
		return nil, nil, fmt.Errorf("%#v does not resolve to a file", p.GetUNIXString())
	}
	return f, nil, nil
}

// checkWritablePath returns an error if a path resides outside the
// directory of the repo that is being fetched, or outside the working
// directory of the module extension. Like Bazel, modifying the
// contents of other repos or other locations in the input root is not
// permitted. This also ensures that directories of repos that are only
// partially present in the input root are never modified.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) checkWritablePath(p *model_starlark.BarePath) error {
	if p.GetRelativeTo(mrc.defaultWorkingDirectoryPath) == nil {
		return fmt.Errorf("cannot write to %#v, as it is located outside of %#v", p.GetUNIXString(), mrc.defaultWorkingDirectoryPath.GetUNIXString())
	}
	return nil
}

// completeAddedExternalRepos loads the contents of all repos that have
// been accessed in full. This needs to be done prior to executing
// commands, as it cannot be determined which files are accessed by
// them.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) completeAddedExternalRepos() error {
	externalDirectory, ok := mrc.inputRootDirectory.directories[model_starlark.ComponentExternal]
	if !ok {
		return nil
	}

	// Load all repos in parallel, by only reporting missing
	// dependencies at the very end.
	missingDependencies := false
	for _, repoName := range slices.SortedFunc(maps.Keys(mrc.addedExternalRepos), func(a, b path.Component) int {
		return strings.Compare(a.String(), b.String())
	}) {
		if repoDirectory, ok := externalDirectory.directories[repoName]; ok {
			if err := repoDirectory.maybeMakeComplete(mrc.directoryLoadOptions); err != nil {
				if !errors.Is(err, evaluation.ErrMissingDependency) {
					return fmt.Errorf("failed to load repo %#v: %w", repoName.String(), err)
				}
				missingDependencies = true
			}
		}
	}
	if missingDependencies {
		return evaluation.ErrMissingDependency
	}
	return nil
}

// maybeAddRepoPlatformPath merges the SourceTree of a path on the repo
// platform into the input root, so that symbolic links pointing into
// external/copied_from_repo_platform can be resolved.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeAddRepoPlatformPath(hostPath path.ComponentPath) error {
	return mrc.mergeSourceTree(getRepoPlatformSourceTreeKeyPath(mrc.repoPlatformName, hostPath).GetUNIXString())
}

// resolveRepoPlatformPath removes ".." components from an absolute path
// on the repo platform, so that SourceTree can be requested for it. As
// components preceding ".." components may be symbolic links, these are
// resolved physically. The final component of the path is not
// followed. Like on the repo platform, "/.." resolves to "/". On a repo
// platform with a container image, the path is resolved within the
// image (cleanRepoPlatformImagePath); otherwise within the files
// captured by RepoPlatformHostPath.
//
// If the path does not exist on the repo platform, false is returned.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) resolveRepoPlatformPath(hostPath *path.Builder) (path.ForwardPath, bool, error) {
	absolutePath := hostPath.GetUNIXString()
	if forwardPath, err := parseForwardPath(absolutePath, path.NewAbsoluteScopeWalker); err == nil {
		// Path does not contain any ".." components.
		return forwardPath, true, nil
	}
	if _, useImage, err := mrc.getRepoPlatformWorkersOrImage(); err != nil {
		return path.ForwardPath{}, false, err
	} else if useImage {
		imagePath, exists, err := cleanRepoPlatformImagePath(mrc.environment, mrc.repoPlatformName.String(), hostPath)
		return imagePath.ToForwardPath(), exists, err
	}

	mrc.maybeGetDirectoryReaders()
	hostPathValue := mrc.environment.GetRepoPlatformHostPathValue(
		(&model_analysis_pb.RepoPlatformHostPath_KeyBuilder{}).
			SetRepoPlatformName(mrc.repoPlatformName.String()).
			SetAbsolutePath(absolutePath),
	)
	if mrc.directoryLoadOptions == nil || !hostPathValue.IsSet() {
		return path.ForwardPath{}, false, evaluation.ErrMissingDependency
	}
	r := newChangeTrackingDirectoryResolver(
		mrc.directoryLoadOptions,
		&changeTrackingDirectory[TReference, TMetadata]{
			unmodifiedDirectory: newUnmodifiedDirectoryFromContents(model_core.Nested(hostPathValue, hostPathValue.Message.GetRootDirectory())),
		},
	)
	r.allowAbsolutePaths = true
	r.noFollowTerminal = true
	r.clampAboveRoot = true
	if err := path.Resolve(hostPath, path.NewLoopDetectingScopeWalker(r)); err != nil {
		if isDanglingSymlinkError(err) {
			return path.ForwardPath{}, false, nil
		}
		return path.ForwardPath{}, false, err
	}
	return r.getRealPath(), true, nil
}

func createDownloadSuccessResult[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](integrity *model_fetch_pb.SubresourceIntegrityBuilder, sha256 []byte) eval.Value {
	fields := map[string]any{
		"success": eval.Bool(true),
	}

	if integrity == nil {
		integrity = (&model_fetch_pb.SubresourceIntegrityBuilder{}).
			SetHashAlgorithm(model_fetch_pb.SubresourceIntegrity_SHA256).
			SetHash(sha256)
	}
	fields["integrity"] = eval.String(strings.ToLower(integrity.GetHashAlgorithm().String()) + "-" + base64.StdEncoding.EncodeToString(integrity.GetHash()))
	if integrity.GetHashAlgorithm() == model_fetch_pb.SubresourceIntegrity_SHA256 {
		fields["sha256"] = eval.String(hex.EncodeToString(integrity.GetHash()))
	}

	return model_starlark.NewStructFromDict[TReference, TMetadata](nil, fields)
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doDownload(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}

	if len(args.Positional) > 8 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 8", b.Name(), len(args.Positional))
	}
	var urls []string
	output := mrc.defaultWorkingDirectoryPath
	sha256 := ""
	executable := false
	allowFail := false
	canonicalID := ""
	var auth map[string]map[string]string
	var headers map[string]string
	integrity := ""
	block := true
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"url", unpack.Bind(&urls, unpack.Or([]unpack.UnpackerInto[[]string]{
			unpack.List(unpack.Stringer(unpack.URL)),
			unpack.Singleton(unpack.Stringer(unpack.URL)),
		})),
		"output?", unpack.Bind(&output, mrc.pathUnpackerInto),
		"sha256?", unpack.Bind(&sha256, unpack.String),
		"executable?", unpack.Bind(&executable, unpack.Bool),
		"allow_fail?", unpack.Bind(&allowFail, unpack.Bool),
		"canonical_id?", unpack.Bind(&canonicalID, unpack.String),
		"auth?", unpack.Bind(&auth, unpack.Dict(unpack.Stringer(unpack.URL), unpack.Dict(unpack.String, unpack.String))),
		"headers?", unpack.Bind(&headers, unpack.Dict(unpack.String, unpack.String)),
		"integrity?", unpack.Bind(&integrity, unpack.String),
		"block?", unpack.Bind(&block, unpack.Bool),
	); err != nil {
		return nil, err
	}

	integrityMessage, err := parseSubresourceIntegrityOrSHA256(integrity, sha256)
	if err != nil {
		return nil, err
	}

	targetHeaders, err := getDownloadHeaders(headers)
	if err != nil {
		return nil, err
	}
	unusedCredentialHosts := getUnusedCredentialHosts(urls, auth, headers)
	urls = stripURLCredentials(urls)
	target := (&model_fetch_pb.TargetBuilder{}).
		SetUrls(protorecord.BuildRepeatedString(urls...)).
		SetIntegrity(integrityMessage.Build()).
		SetHeaders(targetHeaders)

	fileContentsValue := mrc.environment.GetHTTPFileContentsValue(
		model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.HttpFileContents_KeyBuilder{}).
				SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
					SetTarget(target.Build()).
					SetAllowFail(allowFail).
					SetUnusedCredentialHosts(protorecord.BuildRepeatedString(unusedCredentialHosts...)).Build()),
		),
	)

	// Depending on whether "block" is set to true or not,
	// immediately attempt to insert the downloaded file into the
	// file system or delay it until result.wait() is called.
	if block {
		return mrc.completeDownload(output, executable, integrityMessage, fileContentsValue)
	}
	return model_starlark.NewStructFromDict[TReference, TMetadata](nil, map[string]any{
		"wait": eval.NewBuiltin("repository_ctx.download.wait", func(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
			return mrc.completeDownload(output, executable, integrityMessage, fileContentsValue)
		}),
	}), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) completeDownload(output *model_starlark.BarePath, executable bool, integrity *model_fetch_pb.SubresourceIntegrityBuilder, fileContentsValue model_core.Message[model_analysis_pb.HttpFileContents_ValueView, TReference]) (eval.Value, error) {
	if !fileContentsValue.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}
	exists := fileContentsValue.Message.GetExists()
	if !exists.IsSet() {
		// File does not exist, or allow_fail was set and an
		// error occurred.
		return model_starlark.NewStructFromDict[TReference, TMetadata](nil, map[string]any{
			"success": eval.Bool(false),
		}), nil
	}

	// Insert the downloaded file into the file system.
	if err := mrc.checkWritablePath(output); err != nil {
		return nil, err
	}
	r := &changeTrackingDirectoryNewFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(output, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", output.GetUNIXString(), err)
	}
	if r.TerminalName == nil {
		return nil, fmt.Errorf("%#v does not resolve to a file", output.GetUNIXString())
	}

	if err := r.stack.Peek().setFile(
		mrc.directoryLoadOptions,
		*r.TerminalName,
		&changeTrackingFile[TReference, TMetadata]{
			isExecutable: executable,
			contents: unmodifiedFileContents[TReference, TMetadata]{
				contents: model_core.Nested(fileContentsValue, exists.GetContents()),
			},
		},
	); err != nil {
		return nil, err
	}

	return createDownloadSuccessResult[TReference, TMetadata](integrity, exists.GetSha256()), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doDownloadAndExtract(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}

	if len(args.Positional) > 9 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 9", b.Name(), len(args.Positional))
	}
	var urls []string
	output := mrc.defaultWorkingDirectoryPath
	sha256 := ""
	typeStr := ""
	var stripPrefix path.Parser = &path.EmptyBuilder
	allowFail := false
	canonicalID := ""
	var auth map[string]map[string]string
	var headers map[string]string
	integrity := ""
	var renameFiles map[string]string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"url", unpack.Bind(&urls, unpack.Or([]unpack.UnpackerInto[[]string]{
			unpack.List(unpack.Stringer(unpack.URL)),
			unpack.Singleton(unpack.Stringer(unpack.URL)),
		})),
		"output?", unpack.Bind(&output, mrc.pathUnpackerInto),
		"sha256?", unpack.Bind(&sha256, unpack.String),
		"type?", unpack.Bind(&typeStr, unpack.String),
		"strip_prefix?", unpack.Bind(&stripPrefix, unpack.PathParser(path.UNIXFormat)),
		"allow_fail?", unpack.Bind(&allowFail, unpack.Bool),
		"canonical_id?", unpack.Bind(&canonicalID, unpack.String),
		"auth?", unpack.Bind(&auth, unpack.Dict(unpack.Stringer(unpack.URL), unpack.Dict(unpack.String, unpack.String))),
		"headers?", unpack.Bind(&headers, unpack.Dict(unpack.String, unpack.String)),
		"integrity?", unpack.Bind(&integrity, unpack.String),
		"rename_files?", unpack.Bind(&renameFiles, unpack.Dict(unpack.String, unpack.String)),
		// For compatibility with Bazel < 8.
		"stripPrefix?", unpack.Bind(&stripPrefix, unpack.PathParser(path.UNIXFormat)),
	); err != nil {
		return nil, err
	}

	integrityMessage, err := parseSubresourceIntegrityOrSHA256(integrity, sha256)
	if err != nil {
		return nil, err
	}
	renamedFiles, err := newArchiveRenamedFiles(renameFiles)
	if err != nil {
		return nil, err
	}

	var typeToMatch string
	if typeStr != "" {
		typeToMatch = "." + typeStr
	} else if len(urls) > 0 {
		typeToMatch = urls[0]
	} else {
		return nil, errors.New("no URLs provided")
	}
	archiveFormat, ok := inferArchiveFormatFromURL(typeToMatch)
	if !ok {
		return nil, fmt.Errorf("cannot derive archive format from file extension of %#v", typeToMatch)
	}

	targetHeaders, err := getDownloadHeaders(headers)
	if err != nil {
		return nil, err
	}
	unusedCredentialHosts := getUnusedCredentialHosts(urls, auth, headers)
	urls = stripURLCredentials(urls)
	archiveContentsValue := mrc.environment.GetHTTPArchiveContentsValue(
		model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.HttpArchiveContents_KeyBuilder{}).
				SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
					SetTarget((&model_fetch_pb.TargetBuilder{}).
						SetIntegrity(integrityMessage.Build()).
						SetUrls(protorecord.BuildRepeatedString(urls...)).
						SetHeaders(targetHeaders).Build()).
					SetAllowFail(allowFail).
					SetUnusedCredentialHosts(protorecord.BuildRepeatedString(unusedCredentialHosts...)).Build()).
				SetExtractOptions((&model_analysis_pb.ExtractOptionsBuilder{}).
					SetFormat(archiveFormat).
					SetRenameFiles(renamedFiles).
					Build()),
		),
	)
	if !archiveContentsValue.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}
	archive := archiveContentsValue.Message.GetExists()
	if !archive.IsSet() {
		// File does not exist, or allow_fail was set and an
		// error occurred.
		return model_starlark.NewStructFromDict[TReference, TMetadata](nil, map[string]any{
			"success": eval.Bool(false),
		}), nil
	}

	// Determine which directory to place inside the file system.
	archiveRootDirectory := changeTrackingDirectory[TReference, TMetadata]{
		unmodifiedDirectory: newUnmodifiedDirectoryFromReference(model_core.Nested(archiveContentsValue, archiveContentsValue.Message.GetExists().GetContents())),
	}
	rootDirectoryResolver := changeTrackingDirectoryResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(&archiveRootDirectory),
	}
	if err := path.Resolve(stripPrefix, path.NewRelativeScopeWalker(&rootDirectoryResolver)); err != nil {
		return nil, errors.New("failed to strip prefix from contents")
	}

	// Insert the directory into the file system.
	if err := mrc.checkWritablePath(output); err != nil {
		return nil, err
	}
	r := &changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(output, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", output.GetUNIXString(), err)
	}

	if err := r.stack.Peek().overlayDirectory(rootDirectoryResolver.stack.Peek(), mrc.directoryLoadOptions); err != nil {
		return nil, fmt.Errorf("failed to extract archive into %#v: %w", output.GetUNIXString(), err)
	}

	return createDownloadSuccessResult[TReference, TMetadata](integrityMessage, archiveContentsValue.Message.GetExists().GetSha256()), nil
}

// bytesToValidString converts a byte slice containing UTF-8 encoded
// characters to a string. If invalid UTF-8 sequences are encountered,
// U+FFFD is emitted.
func bytesToValidString(p []byte) (string, bool) {
	if utf8.Valid(p) {
		// Fast path: byte slice is already valid UTF-8.
		return string(p), true
	}

	// Slow path: byte slice contains one or more invalid sequences.
	var sb strings.Builder
	for {
		r, size := utf8.DecodeRune(p)
		if size == 0 {
			return sb.String(), false
		}
		sb.WriteRune(r)
		p = p[size:]
	}
}

// newCommandEnvironmentVariableList creates the list of environment
// variables of a command that is run as part of a module extension or
// repository rule. It contains the environment variables of the repo
// platform, overridden by the ones that are provided explicitly.
// String templates contained in the environment variables of the repo
// platform are preserved, so that they are expanded by the worker.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) newCommandEnvironmentVariableList(environment map[string]string) (model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata], error) {
	var badMessage model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata]
	builder := btree.NewBuilder(
		mrc.context,
		newActionBTreeOptions(mrc.computer.referenceFormat, mrc.environment),
		mrc.actionCreators.CommandEnvironmentVariableList,
		btree.Summarizer[model_command_pb.EnvironmentVariableView, model_command_pb.EnvironmentVariableListSummaryView, string](model_command.EnvironmentVariableListSummarizer),
	)
	defer builder.Discard()

	// Merge both lists, which are both sorted by name.
	names := slices.Sorted(maps.Keys(environment))
	pushExplicit := func() error {
		name := names[0]
		names = names[1:]
		return builder.PushLeaf(
			model_core.NewSimplePatchedMessage[TMetadata](
				(&model_command_pb.EnvironmentVariableBuilder{}).
					SetName(name).
					SetValue(model_command.NewPlainStringTemplate(environment[name])).
					Build(),
			),
			name,
		)
	}
	var errIter error
	for repoEnvironmentVariable := range btree.AllLeaves(
		mrc.context,
		mrc.actionReaders.CommandEnvironmentVariableList,
		model_core.Nested(mrc.repoPlatform, mrc.repoPlatform.Message.GetRepoPlatform().GetEnvironmentVariables()),
		&errIter,
	) {
		name := repoEnvironmentVariable.Message.GetName()
		for len(names) > 0 && names[0] < name {
			if err := pushExplicit(); err != nil {
				return badMessage, err
			}
		}
		if len(names) > 0 && names[0] == name {
			// Overridden by an explicitly provided value.
			continue
		}
		if err := builder.PushLeaf(model_core.Patch(mrc.environment, repoEnvironmentVariable), name); err != nil {
			return badMessage, err
		}
	}
	if errIter != nil {
		return badMessage, errIter
	}
	for len(names) > 0 {
		if err := pushExplicit(); err != nil {
			return badMessage, err
		}
	}

	list, err := builder.FinalizeList()
	if err != nil {
		return badMessage, err
	}
	return buildAllPatched(list), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doExecute(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	execPKIXPublicKey, gotExecPKIXPublicKey := getRepoPlatformExecPKIXPublicKey(mrc.environment, mrc.repoPlatformName.String())
	if !gotExecPKIXPublicKey {
		return nil, evaluation.ErrMissingDependency
	}
	if execPKIXPublicKey == nil {
		return nil, mrc.newNoWorkersError()
	}
	mrc.maybeGetActionEncoders()
	mrc.maybeGetDirectoryCreationParameters()
	mrc.maybeGetDirectoryCreationParametersMessage()
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileCreationParameters()
	mrc.maybeGetFileCreationParametersMessage()
	mrc.maybeGetFileReader()
	mrc.maybeGetRepoPlatform()
	stableInputRootPathError := mrc.maybeGetStableInputRootPath()
	credentialHostsError := mrc.maybeGetCredentialHosts()
	if mrc.actionCreators == nil ||
		mrc.directoryCreationParameters == nil ||
		!mrc.directoryCreationParametersMessage.IsSet() ||
		mrc.directoryReaders == nil ||
		mrc.fileCreationParameters == nil ||
		!mrc.fileCreationParametersMessage.IsSet() ||
		mrc.fileReader == nil ||
		!mrc.repoPlatform.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}
	if stableInputRootPathError != nil {
		return nil, stableInputRootPathError
	}
	if credentialHostsError != nil {
		return nil, credentialHostsError
	}

	var arguments []any
	timeout := int64(600)
	environment := map[string]string{}
	quiet := true
	workingDirectory := mrc.defaultWorkingDirectoryPath
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"arguments", unpack.Bind(&arguments, unpack.List(
			unpack.Or([]unpack.UnpackerInto[any]{
				unpack.Decay(unpack.String),
				unpack.Decay(mrc.pathUnpackerInto),
			}),
		)),
		"timeout?", unpack.Bind(&timeout, unpack.Int[int64]()),
		"environment?", unpack.Bind(&environment, unpack.Dict(unpack.String, unpack.String)),
		"quiet?", unpack.Bind(&quiet, unpack.Bool),
		"working_directory?", unpack.Bind(&workingDirectory, mrc.pathUnpackerInto),
	); err != nil {
		return nil, err
	}

	// Convert arguments and environment
	// variables to B-trees, so that they can
	// be attached to the Command message.
	referenceFormat := mrc.computer.referenceFormat
	argumentsBuilder := newArgumentsBuilder(mrc.context, mrc.actionCreators, referenceFormat, mrc.environment)
	for _, argument := range arguments {
		var argumentStr string
		switch typedArgument := argument.(type) {
		case string:
			argumentStr = typedArgument
		case *model_starlark.BarePath:
			argumentStr = typedArgument.GetUNIXString()
		default:
			panic("unexpected argument type")
		}
		if err := argumentsBuilder.PushChild(
			model_core.NewSimplePatchedMessage[TMetadata](newArgumentListLeaf(argumentStr)),
		); err != nil {
			return nil, err
		}
	}
	argumentList, err := argumentsBuilder.FinalizeList()
	if err != nil {
		return nil, err
	}

	environmentVariableList, err := mrc.newCommandEnvironmentVariableList(environment)
	if err != nil {
		return nil, err
	}

	// It cannot be determined which files are accessed by the
	// command. Ensure that all repos that have been accessed are
	// present in the input root in their entirety.
	if err := mrc.completeAddedExternalRepos(); err != nil {
		return nil, err
	}

	// The working directory should be implicitly created.
	if err := path.Resolve(
		workingDirectory,
		mrc.virtualRootScopeWalkerFactory.New(
			&changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]{
				loadOptions: mrc.directoryLoadOptions,
				stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
			},
		),
	); err != nil {
		return nil, fmt.Errorf("failed to create working directory: %w", err)
	}

	// The command to execute is permitted to make changes to the
	// contents of the repo. These changes should be carried over to
	// any subsequent command and also become part of the repo's
	// final contents. Construct a pattern for capturing the
	// directory in the input root belonging to the repo.
	outputPathPattern, err := model_command.PrependDirectoryToPathPattern(
		mrc.context,
		newActionBTreeOptions(referenceFormat, mrc.environment),
		mrc.actionCreators.CommandPathPattern,
		mrc.actionCreators.CommandPathPatternChildList,
		mrc.subdirectoryPath,
		model_command.NewPathPatternMatchingEverything[TMetadata](),
	)
	if err != nil {
		return nil, err
	}

	command, err := buildCommand(
		mrc.context,
		mrc.actionCreators,
		referenceFormat,
		mrc.environment,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory(workingDirectory.GetUNIXString()).
			SetStableInputRootPathUuid(repoRuleStableInputRootPathUUID).
			SetNeedsWritableInputFiles(true),
		mrc.directoryCreationParametersMessage,
		mrc.fileCreationParametersMessage,
		buildAllPatched(argumentList),
		environmentVariableList,
		outputPathPattern,
	)
	if err != nil {
		return nil, err
	}
	createdCommand, err := mrc.actionCreators.CommandCommand.CreateObject(model_core.BuildPatched(command))
	if err != nil {
		return nil, fmt.Errorf("failed to create command: %w", err)
	}

	inputRootReference, err := mrc.computer.createMerkleTreeFromChangeTrackingDirectory(mrc.context, mrc.environment, mrc.inputRootDirectory, mrc.directoryCreationParameters, mrc.directoryReaders, mrc.fileCreationParameters, mrc.patchedFiles)
	if err != nil {
		return nil, fmt.Errorf("failed to create Merkle tree of root directory: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(mrc.context, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference(inputRootReference.Merge(patcher)), nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := mrc.actionCreators.CommandAction.CreateObject(model_core.BuildPatched(action))
	if err != nil {
		return nil, fmt.Errorf("failed to encode action: %w", err)
	}

	// Execute the command.
	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.ActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(mrc.context, createdAction, mrc.environment)
		if err != nil {
			return nil, err
		}
		executeRequest := (&model_analysis_pb.ExecuteRequestBuilder{}).
			SetPlatformPkixPublicKey(execPKIXPublicKey).
			SetActionReference(actionReference.Build()).
			SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(timeout).Build())
		if len(mrc.credentialHosts) > 0 {
			executeRequest.SetCredentialHosts(protorecord.BuildRepeatedString(mrc.credentialHosts...))
		}
		return (&model_analysis_pb.ActionResult_KeyBuilder{}).
			SetExecuteRequest(executeRequest.Build()).
			SetFailureDeclaration(model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA), nil
	})
	actionResult := mrc.environment.GetActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Extract standard output and standard error from the results.
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}

	// If the command failed to launch, standard output and
	// standard error may not have been captured. As Starlark code
	// expects these to be present, treat them as being empty.
	stdout, err := model_command.MaybeReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, maximumLargeStringSizeBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}

	stderr, err := model_command.MaybeReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StderrLogName, maximumLargeStringSizeBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard error: %w", err)
	}

	// The command may have mutated the repo's contents. Extract the
	// repo directory contents from the results and copy it into the
	// input root.
	outputRootDirectory := changeTrackingDirectory[TReference, TMetadata]{
		unmodifiedDirectory: newUnmodifiedDirectoryFromContents(model_core.Nested(outputs, outputs.Message.GetOutputRoot())),
	}
	inputRepoDirectory := mrc.inputRootDirectory
	outputRepoDirectory := &outputRootDirectory
	for _, component := range mrc.subdirectoryPath {
		if err := inputRepoDirectory.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
			return nil, err
		}
		if err := outputRepoDirectory.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
			return nil, err
		}
		var ok bool
		inputRepoDirectory, ok = inputRepoDirectory.directories[component]
		if !ok {
			return nil, fmt.Errorf("repo directory no longer exists")
		}
		outputRepoDirectory, ok = outputRepoDirectory.directories[component]
		if !ok {
			return nil, fmt.Errorf("repo directory no longer exists")
		}
	}
	*inputRepoDirectory = *outputRepoDirectory

	stderrStr, _ := bytesToValidString(stderr)
	stdoutStr, _ := bytesToValidString(stdout)
	return model_starlark.NewStructFromDict[TReference, TMetadata](nil, map[string]any{
		"return_code": eval.MakeInt64(int64(actionResult.Message.GetExitCode())),
		"stderr":      eval.String(stderrStr),
		"stdout":      eval.String(stdoutStr),
	}), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doExtract(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileCreationParameters()
	stableInputRootPathError := mrc.maybeGetStableInputRootPath()
	if mrc.directoryLoadOptions == nil || mrc.fileCreationParameters == nil {
		return nil, evaluation.ErrMissingDependency
	}
	if stableInputRootPathError != nil {
		return nil, stableInputRootPathError
	}

	if len(args.Positional) > 3 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 3", b.Name(), len(args.Positional))
	}
	var archive *model_starlark.BarePath
	output := mrc.defaultWorkingDirectoryPath
	var stripPrefix path.Parser = &path.EmptyBuilder
	var renameFiles map[string]string
	typeStr := ""
	watchArchive := "auto"
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"archive", unpack.Bind(&archive, mrc.pathUnpackerInto),
		"output?", unpack.Bind(&output, mrc.pathUnpackerInto),
		"strip_prefix?", unpack.Bind(&stripPrefix, unpack.PathParser(path.UNIXFormat)),
		"rename_files?", unpack.Bind(&renameFiles, unpack.Dict(unpack.String, unpack.String)),
		"type?", unpack.Bind(&typeStr, unpack.String),
		// Changes to files in the input root are always
		// tracked, so this parameter is a no-op.
		"watch_archive?", unpack.Bind(&watchArchive, unpack.String),
	); err != nil {
		return nil, err
	}

	renamedFiles, err := newArchiveRenamedFiles(renameFiles)
	if err != nil {
		return nil, err
	}

	typeToMatch := archive.GetUNIXString()
	if typeStr != "" {
		typeToMatch = "." + typeStr
	}
	archiveFormat, ok := inferArchiveFormatFromURL(typeToMatch)
	if !ok {
		return nil, fmt.Errorf("cannot derive archive format from file extension of %#v", typeToMatch)
	}

	// Open the archive.
	if err := mrc.maybePreloadPath(archive); err != nil {
		return nil, err
	}
	archiveFile, _, err := mrc.resolveExistingFile(archive)
	if err != nil {
		return nil, err
	}
	if archiveFile == nil {
		return nil, fmt.Errorf("archive %#v is not located in the input root", archive.GetUNIXString())
	}
	archiveContents, err := archiveFile.contents.createFileMerkleTree(
		mrc.context,
		&capturableChangeTrackingDirectoryOptions[TReference, TMetadata]{
			context:                mrc.context,
			fileCreationParameters: mrc.fileCreationParameters,
			fileMerkleTreeCapturer: model_filesystem.NewSimpleFileMerkleTreeCapturer(mrc.environment),
			patchedFiles:           mrc.patchedFiles,
			objectCapturer:         mrc.environment,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Merkle tree of file %#v: %w", archive.GetUNIXString(), err)
	}

	archiveContentsValue := mrc.environment.GetArchiveContentsValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.ArchiveContents_KeyBuilder {
			return (&model_analysis_pb.ArchiveContents_KeyBuilder{}).
				SetArchive(archiveContents.Merge(patcher)).
				SetExtractOptions(
					(&model_analysis_pb.ExtractOptionsBuilder{}).
						SetFormat(archiveFormat).
						SetRenameFiles(renamedFiles).
						Build(),
				)
		}),
	)
	if !archiveContentsValue.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Apply strip_prefix.
	rootDirectoryResolver := changeTrackingDirectoryResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack: util.NewNonEmptyStack(&changeTrackingDirectory[TReference, TMetadata]{
			unmodifiedDirectory: newUnmodifiedDirectoryFromReference(model_core.Nested(archiveContentsValue, archiveContentsValue.Message.GetContents())),
		}),
	}
	if err := path.Resolve(stripPrefix, path.NewRelativeScopeWalker(&rootDirectoryResolver)); err != nil {
		return nil, fmt.Errorf("failed to strip prefix from contents of %#v: %w", archive.GetUNIXString(), err)
	}

	// Place the contents of the archive in the output directory,
	// leaving any existing files that are not part of the archive
	// in place.
	if err := mrc.checkWritablePath(output); err != nil {
		return nil, err
	}
	outputResolver := &changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(output, mrc.virtualRootScopeWalkerFactory.New(outputResolver)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", output.GetUNIXString(), err)
	}
	if err := outputResolver.stack.Peek().overlayDirectory(rootDirectoryResolver.stack.Peek(), mrc.directoryLoadOptions); err != nil {
		return nil, fmt.Errorf("failed to extract %#v into %#v: %w", archive.GetUNIXString(), output.GetUNIXString(), err)
	}
	return eval.None, nil
}

// newArchiveRenamedFiles converts the rename_files argument of
// repository_ctx.download_and_extract() and repository_ctx.extract()
// to a list of renamed files, sorted by the normalized path in the
// archive.
//
// Unlike Bazel, which compares keys against the names of entries
// exactly as stored in the archive, keys are normalized, and so are
// the names they are compared against. Keys that can never refer to
// an entry (absolute paths, paths containing "..") are rejected
// instead of being ignored.
func newArchiveRenamedFiles(renameFiles map[string]string) (protorecord.Built[protorecord.RepeatedMessage[model_analysis_pb.ExtractOptions_RenamedFileView]], error) {
	originalKeys := make(map[string]string, len(renameFiles))
	for from := range renameFiles {
		normalizedFrom, err := normalizeArchiveEntryName(from)
		if err != nil {
			return protorecord.Built[protorecord.RepeatedMessage[model_analysis_pb.ExtractOptions_RenamedFileView]]{}, fmt.Errorf("invalid rename_files key %#v: %w", from, err)
		}
		if normalizedFrom == "." {
			return protorecord.Built[protorecord.RepeatedMessage[model_analysis_pb.ExtractOptions_RenamedFileView]]{}, fmt.Errorf("rename_files key %#v does not refer to an archive entry", from)
		}
		if otherFrom, ok := originalKeys[normalizedFrom]; ok {
			a, b := min(from, otherFrom), max(from, otherFrom)
			return protorecord.Built[protorecord.RepeatedMessage[model_analysis_pb.ExtractOptions_RenamedFileView]]{}, fmt.Errorf("rename_files keys %#v and %#v refer to the same archive entry", a, b)
		}
		originalKeys[normalizedFrom] = from
	}

	renamedFiles := make([]protorecord.Built[model_analysis_pb.ExtractOptions_RenamedFileView], 0, len(renameFiles))
	for _, normalizedFrom := range slices.Sorted(maps.Keys(originalKeys)) {
		renamedFiles = append(
			renamedFiles,
			(&model_analysis_pb.ExtractOptions_RenamedFileBuilder{}).
				SetFrom(normalizedFrom).
				SetTo(renameFiles[originalKeys[normalizedFrom]]).
				Build(),
		)
	}
	return protorecord.BuildRepeatedMessage(renamedFiles...), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doFile(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	stableInputRootPathError := mrc.maybeGetStableInputRootPath()
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}
	if stableInputRootPathError != nil {
		return nil, stableInputRootPathError
	}

	var filePath *model_starlark.BarePath
	var content any = []byte(nil)
	executable := true
	legacyUTF8 := true
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
		"content?", unpack.Bind(&content, unpack.Or([]unpack.UnpackerInto[any]{
			unpack.Decay(model_starlark.NewStoredStringFileContentsUnpackerInto[TReference, TMetadata]()),
			unpack.Decay(unpack.Bytes),
		})),
		"executable?", unpack.Bind(&executable, unpack.Bool),
		// This parameter is a no-op, as is the case for Bazel.
		"legacy_utf8?", unpack.Bind(&legacyUTF8, unpack.Bool),
	); err != nil {
		return nil, err
	}
	if err := mrc.checkWritablePath(filePath); err != nil {
		return nil, err
	}

	r := &changeTrackingDirectoryNewFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(filePath, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", filePath.GetUNIXString(), err)
	}
	if r.TerminalName == nil {
		return nil, fmt.Errorf("%#v does not resolve to a file", filePath.GetUNIXString())
	}

	var fileContents changeTrackingFileContents[TReference, TMetadata]
	switch typedContent := content.(type) {
	case model_core.Message[model_filesystem_pb.FileContentsView, TReference]:
		// Large string that is backed by storage. Its Merkle
		// tree is identical to the one that would be created
		// when writing it to a file, so there is no need to
		// read the string.
		fileContents = unmodifiedFileContents[TReference, TMetadata]{
			contents: typedContent,
		}
	case []byte:
		if err := mrc.maybeInitializePatchedFiles(); err != nil {
			return nil, err
		}
		patchedFileOffsetBytes := mrc.patchedFilesWriter.GetOffsetBytes()
		if _, err := mrc.patchedFilesWriter.Write(typedContent); err != nil {
			return nil, fmt.Errorf("failed to write to file at %#v: %w", filePath.GetUNIXString(), err)
		}
		fileContents = patchedFileContents[TReference, TMetadata]{
			offsetBytes: patchedFileOffsetBytes,
			sizeBytes:   mrc.patchedFilesWriter.GetOffsetBytes() - patchedFileOffsetBytes,
		}
	default:
		panic("unexpected argument type")
	}

	if err := r.stack.Peek().setFile(
		mrc.directoryLoadOptions,
		*r.TerminalName,
		&changeTrackingFile[TReference, TMetadata]{
			isExecutable: executable,
			contents:     fileContents,
		},
	); err != nil {
		return nil, err
	}

	return eval.None, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doGetenv(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	var name string
	var defaultValue *string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"name", unpack.Bind(&name, unpack.String),
		"default?", unpack.Bind(&defaultValue, unpack.IfNotNone(unpack.Pointer(unpack.String))),
	); err != nil {
		return nil, err
	}

	value, found, err := mrc.getRepoEnvironmentVariable(name)
	if err != nil {
		return nil, err
	}
	if found {
		return eval.String(value), nil
	}
	if defaultValue == nil {
		return eval.None, nil
	}
	return eval.String(*defaultValue), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doPath(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}

	var filePath *model_starlark.BarePath
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
	); err != nil {
		return nil, err
	}
	return model_starlark.NewPath(filePath, mrc), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doRead(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileReader()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil || mrc.fileReader == nil {
		return nil, evaluation.ErrMissingDependency
	}

	if len(args.Positional) > 1 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 1", b.Name(), len(args.Positional))
	}
	var filePath *model_starlark.BarePath
	var watch string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
		"watch?", unpack.Bind(&watch, unpack.String),
	); err != nil {
		return nil, err
	}
	if err := mrc.maybePreloadPath(filePath); err != nil {
		return nil, err
	}

	patchedFile, repoPlatformPath, err := mrc.resolveExistingFile(filePath)
	if err != nil {
		return nil, err
	}
	if patchedFile != nil {
		// Path resolves to a location inside the input root.
		// Read the file directly.
		f, err := patchedFile.contents.openRead(mrc.context, mrc.fileReader, mrc.patchedFiles)
		if err != nil {
			return nil, fmt.Errorf("failed to open file %#v: %w", filePath.GetUNIXString(), err)
		}

		data, err := io.ReadAll(io.LimitReader(f, maximumLargeStringSizeBytes+1))
		if err != nil {
			return nil, fmt.Errorf("failed to read file %#v: %w", filePath.GetUNIXString(), err)
		}
		if len(data) > maximumLargeStringSizeBytes {
			return nil, fmt.Errorf("file %#v exceeds the permitted maximum size of %d bytes", filePath.GetUNIXString(), maximumLargeStringSizeBytes)
		}
		return eval.String(string(data)), nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a file provided by the operating system or stored
	// in the home directory). Invoke "cat" to read the file's
	// contents, or read it from the image of the repo platform.
	execPKIXPublicKey, useImage, err := mrc.getRepoPlatformWorkersOrImage()
	if err != nil {
		return nil, err
	}
	if useImage {
		v, exists, err := mrc.getRepoPlatformImagePath(repoPlatformPath)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("cannot resolve %#v: path does not exist", filePath.GetUNIXString())
		}
		switch v.Message.WhichNode() {
		case model_analysis_pb.RepoPlatformImagePath_Value_File_case:
			fileContentsEntry, err := model_filesystem.NewFileContentsEntry(model_core.Nested(v, v.Message.GetFile().GetContents()))
			if err != nil {
				return nil, fmt.Errorf("invalid contents of file %#v: %w", filePath.GetUNIXString(), err)
			}
			if sizeBytes := fileContentsEntry.GetEndBytes(); sizeBytes > maximumLargeStringSizeBytes {
				return nil, fmt.Errorf("file %#v exceeds the permitted maximum size of %d bytes", filePath.GetUNIXString(), maximumLargeStringSizeBytes)
			}
			data, err := mrc.fileReader.FileReadAll(mrc.context, fileContentsEntry)
			if err != nil {
				return nil, fmt.Errorf("failed to read file %#v: %w", filePath.GetUNIXString(), err)
			}
			return eval.String(string(data)), nil
		case model_analysis_pb.RepoPlatformImagePath_Value_SandboxDevice_case:
			// Devices provide data that differs between
			// workers, or none at all.
			return nil, fmt.Errorf("%#v resolves to a device, which cannot be read", filePath.GetUNIXString())
		default:
			return nil, fmt.Errorf("%#v does not resolve to a file", filePath.GetUNIXString())
		}
	}
	if execPKIXPublicKey == nil {
		return nil, mrc.newNoWorkersError()
	}
	mrc.maybeGetActionEncoders()
	mrc.maybeGetDirectoryCreationParametersMessage()
	mrc.maybeGetFileCreationParameters()
	mrc.maybeGetFileCreationParametersMessage()
	mrc.maybeGetRepoPlatform()
	stableInputRootPathError := mrc.maybeGetStableInputRootPath()
	if mrc.actionCreators == nil ||
		!mrc.directoryCreationParametersMessage.IsSet() ||
		mrc.fileCreationParameters == nil ||
		!mrc.fileCreationParametersMessage.IsSet() ||
		mrc.fileReader == nil ||
		!mrc.repoPlatform.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}
	if stableInputRootPathError != nil {
		return nil, stableInputRootPathError
	}

	referenceFormat := mrc.computer.referenceFormat
	environmentVariableList := model_core.Patch(mrc.environment, model_core.Nested(mrc.repoPlatform, mrc.repoPlatform.Message.GetRepoPlatform().GetEnvironmentVariables()))

	command, err := buildCommand(
		mrc.context,
		mrc.actionCreators,
		referenceFormat,
		mrc.environment,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory("/").
			SetStableInputRootPathUuid(repoRuleStableInputRootPathUUID),
		mrc.directoryCreationParametersMessage,
		mrc.fileCreationParametersMessage,
		newPlainArgumentList[TMetadata]("cat", repoPlatformPath.GetUNIXString()),
		environmentVariableList,
		model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{},
	)
	if err != nil {
		return nil, err
	}
	createdCommand, err := mrc.actionCreators.CommandCommand.CreateObject(model_core.BuildPatched(command))
	if err != nil {
		return nil, fmt.Errorf("failed to create command: %w", err)
	}

	inputRootReference, err := mrc.computer.createMerkleTreeFromChangeTrackingDirectory(mrc.context, mrc.environment, mrc.inputRootDirectory, mrc.directoryCreationParameters, mrc.directoryReaders, mrc.fileCreationParameters, mrc.patchedFiles)
	if err != nil {
		return nil, fmt.Errorf("failed to create Merkle tree of root directory: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(mrc.context, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference(inputRootReference.Merge(patcher)), nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := mrc.actionCreators.CommandAction.CreateObject(model_core.BuildPatched(action))
	if err != nil {
		return nil, fmt.Errorf("failed to encode action: %w", err)
	}

	// Execute the command.
	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.SuccessfulActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(mrc.context, createdAction, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(execPKIXPublicKey).
				SetActionReference(actionReference.Build()).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(300).Build()).Build()), nil
	})
	if err != nil {
		return nil, err
	}
	actionResult := mrc.environment.GetSuccessfulActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Extract standard output.
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}

	stdout, err := model_command.ReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, maximumLargeStringSizeBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}
	return eval.String(string(stdout)), nil
}

func (moduleOrRepositoryContext[TReference, TMetadata]) doReportProgress(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	var status string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"status", unpack.Bind(&status, unpack.String),
	); err != nil {
		return nil, err
	}
	return eval.None, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doWatch(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}

	var filePath *model_starlark.BarePath
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
	); err != nil {
		return nil, err
	}
	return eval.None, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doWhich(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	var program string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"program", unpack.Bind(&program, unpack.String),
	); err != nil {
		return nil, err
	}

	execPKIXPublicKey, useImage, err := mrc.getRepoPlatformWorkersOrImage()
	if err != nil {
		return nil, err
	}
	if useImage {
		// Search the image of the repo platform, without
		// running any commands. Like in Bazel, the name of
		// the program can't contain slashes.
		if _, ok := path.NewComponent(program); !ok {
			return nil, fmt.Errorf("program name %#v is not a valid filename", program)
		}
		v := mrc.environment.GetRepoPlatformImageWhichValue(
			(&model_analysis_pb.RepoPlatformImageWhich_KeyBuilder{}).
				SetRepoPlatformName(mrc.repoPlatformName.String()).
				SetProgram(program),
		)
		if !v.IsSet() {
			return nil, evaluation.ErrMissingDependency
		}
		programPath := v.Message.GetPath()
		if programPath == "" {
			return eval.None, nil
		}
		barePath, err := parseRepoPlatformImageBarePath(programPath)
		if err != nil {
			return nil, fmt.Errorf("invalid path %#v: %w", programPath, err)
		}
		return model_starlark.NewPath(barePath, mrc), nil
	}
	if execPKIXPublicKey == nil {
		// Unlike Bazel, in which a host is always present, a
		// repo platform without workers has no programs. This
		// doesn't fail, as rules use which() to probe for
		// optional programs.
		return eval.None, nil
	}
	mrc.maybeGetActionEncoders()
	mrc.maybeGetDirectoryCreationParameters()
	mrc.maybeGetDirectoryCreationParametersMessage()
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileCreationParametersMessage()
	mrc.maybeGetFileReader()
	mrc.maybeGetRepoPlatform()
	if mrc.actionCreators == nil ||
		mrc.directoryCreationParameters == nil ||
		!mrc.directoryCreationParametersMessage.IsSet() ||
		mrc.directoryReaders == nil ||
		!mrc.fileCreationParametersMessage.IsSet() ||
		mrc.fileReader == nil ||
		!mrc.repoPlatform.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	referenceFormat := mrc.computer.referenceFormat
	environmentVariableList := model_core.Patch(mrc.environment, model_core.Nested(mrc.repoPlatform, mrc.repoPlatform.Message.GetRepoPlatform().GetEnvironmentVariables()))

	command, err := buildCommand(
		mrc.context,
		mrc.actionCreators,
		referenceFormat,
		mrc.environment,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory(path.EmptyBuilder.GetUNIXString()),
		mrc.directoryCreationParametersMessage,
		mrc.fileCreationParametersMessage,
		newPlainArgumentList[TMetadata]("sh", "-c", shellquote.Join("command", "-v", "--", program)),
		environmentVariableList,
		model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{},
	)
	if err != nil {
		return nil, err
	}
	createdCommand, err := mrc.actionCreators.CommandCommand.CreateObject(model_core.BuildPatched(command))
	if err != nil {
		return nil, fmt.Errorf("failed to create command: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(mrc.context, mrc.environment)
		if err != nil {
			return nil, err
		}
		// The input root is empty, meaning it is not
		// backed by an object.
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).
				SetMaximumSymlinkEscapementLevels(0).Build()), nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := mrc.actionCreators.CommandAction.CreateObject(model_core.BuildPatched(action))
	if err != nil {
		return nil, fmt.Errorf("failed to encode action: %w", err)
	}

	// Invoke command.
	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.ActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(mrc.context, createdAction, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.ActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(execPKIXPublicKey).
				SetActionReference(actionReference.Build()).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(60).Build()).Build()).
			SetFailureDeclaration(model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA), nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create action key: %w", err)
	}
	actionResult := mrc.environment.GetActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	if actionResult.Message.GetExitCode() != 0 {
		// A non-zero exit code indicates that the utility could
		// not be found.
		//
		// https://pubs.opengroup.org/onlinepubs/9799919799/utilities/command.html
		return eval.None, nil
	}

	// Capture the standard output of "command -v" and trim the
	// trailing newline character that it adds.
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}

	stdout, err := model_command.ReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, maximumLargeStringSizeBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}
	stdoutStr := strings.TrimSuffix(string(stdout), "\n")
	var resolver model_starlark.PathResolver
	if err := path.Resolve(
		path.UNIXFormat.NewParser(stdoutStr),
		path.NewAbsoluteScopeWalker(&resolver),
	); err != nil {
		return nil, fmt.Errorf("failed to resolve path %#v: %w", stdoutStr, err)
	}
	return model_starlark.NewPath(resolver.CurrentPath, mrc), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) Exists(p *model_starlark.BarePath) (bool, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return false, err
	}
	if mrc.directoryLoadOptions == nil {
		return false, evaluation.ErrMissingDependency
	}
	if err := mrc.maybePreloadPath(p); err != nil {
		return false, err
	}

	r, repoPlatformPath, err := mrc.resolveInputRootPath(p)
	if err != nil {
		if isDanglingSymlinkError(err) {
			return false, nil
		}
		return false, fmt.Errorf("cannot resolve %#v: %w", p.GetUNIXString(), err)
	}
	if r != nil {
		// Path resolves to a file or directory inside the
		// input root.
		return true, nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a file provided by the operating system or stored
	// in the home directory). Invoke "test -e" to check the file's
	// existence.
	//
	// Unlike Bazel, in which a host is always present, a repo
	// platform without workers has no such locations, unless it has
	// a container image. This doesn't fail, as rules such as
	// http_archive() probe for optional files like $HOME/.netrc.
	execPKIXPublicKey, useImage, err := mrc.getRepoPlatformWorkersOrImage()
	if err != nil {
		return false, err
	}
	if useImage {
		pathType, err := mrc.getRepoPlatformImagePathType(repoPlatformPath)
		return pathType != model_analysis_pb.RepoPlatformImagePathType_Value_NONEXISTENT, err
	}
	if execPKIXPublicKey == nil {
		return false, nil
	}
	executeRequest, err := mrc.newHostCommandExecuteRequest(
		[]string{"sh", "-c", shellquote.Join("test", "-e", repoPlatformPath.GetUNIXString())},
		"/",
	)
	if err != nil {
		return false, err
	}
	actionResult := mrc.environment.GetActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.ActionResult_KeyBuilder{}).
				SetExecuteRequest(executeRequest.Message.Build()).
				SetFailureDeclaration(model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA),
			executeRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return false, evaluation.ErrMissingDependency
	}
	return actionResult.Message.GetExitCode() == 0, nil
}

// newHostCommandExecuteRequest creates an execution request for
// running a command on the repo platform, using the current input root
// of the module or repository context. This can be used to inspect
// parts of the file system that are not part of the input root (e.g.,
// files provided by the operating system).
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) newHostCommandExecuteRequest(arguments []string, workingDirectory string) (model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata], error) {
	execPKIXPublicKey, gotExecPKIXPublicKey := getRepoPlatformExecPKIXPublicKey(mrc.environment, mrc.repoPlatformName.String())
	if !gotExecPKIXPublicKey {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, evaluation.ErrMissingDependency
	}
	if execPKIXPublicKey == nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, mrc.newNoWorkersError()
	}
	mrc.maybeGetActionEncoders()
	mrc.maybeGetDirectoryCreationParameters()
	mrc.maybeGetDirectoryCreationParametersMessage()
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileCreationParameters()
	mrc.maybeGetFileCreationParametersMessage()
	mrc.maybeGetRepoPlatform()
	if mrc.actionCreators == nil ||
		mrc.directoryCreationParameters == nil ||
		!mrc.directoryCreationParametersMessage.IsSet() ||
		mrc.directoryReaders == nil ||
		mrc.fileCreationParameters == nil ||
		!mrc.fileCreationParametersMessage.IsSet() ||
		!mrc.repoPlatform.IsSet() {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, evaluation.ErrMissingDependency
	}

	referenceFormat := mrc.computer.referenceFormat
	environmentVariableList := model_core.Patch(mrc.environment, model_core.Nested(mrc.repoPlatform, mrc.repoPlatform.Message.GetRepoPlatform().GetEnvironmentVariables()))

	command, err := buildCommand(
		mrc.context,
		mrc.actionCreators,
		referenceFormat,
		mrc.environment,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory(workingDirectory).
			SetStableInputRootPathUuid(repoRuleStableInputRootPathUUID),
		mrc.directoryCreationParametersMessage,
		mrc.fileCreationParametersMessage,
		newPlainArgumentList[TMetadata](arguments...),
		environmentVariableList,
		model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{},
	)
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, err
	}
	createdCommand, err := mrc.actionCreators.CommandCommand.CreateObject(model_core.BuildPatched(command))
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, fmt.Errorf("failed to create command: %w", err)
	}

	inputRootReference, err := mrc.computer.createMerkleTreeFromChangeTrackingDirectory(mrc.context, mrc.environment, mrc.inputRootDirectory, mrc.directoryCreationParameters, mrc.directoryReaders, mrc.fileCreationParameters, mrc.patchedFiles)
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, fmt.Errorf("failed to create Merkle tree of root directory: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(mrc.context, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference(inputRootReference.Merge(patcher)), nil
	})
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := mrc.actionCreators.CommandAction.CreateObject(model_core.BuildPatched(action))
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, fmt.Errorf("failed to encode action: %w", err)
	}

	return model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.ExecuteRequestBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(mrc.context, createdAction, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.ExecuteRequestBuilder{}).
			SetPlatformPkixPublicKey(execPKIXPublicKey).
			SetActionReference(actionReference.Build()).
			SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(300).Build()), nil
	})
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) IsDir(p *model_starlark.BarePath) (bool, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return false, err
	}
	if mrc.directoryLoadOptions == nil {
		return false, evaluation.ErrMissingDependency
	}
	if err := mrc.maybePreloadPath(p); err != nil {
		return false, err
	}

	r, repoPlatformPath, err := mrc.resolveInputRootPath(p)
	if err != nil {
		if isDanglingSymlinkError(err) {
			return false, nil
		}
		return false, fmt.Errorf("cannot resolve %#v: %w", p.GetUNIXString(), err)
	}
	if r != nil {
		// Path resolves to a file or directory inside the
		// input root.
		_, isFile := r.getFile()
		return !isFile, nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a directory provided by the operating system or
	// stored in the home directory). Invoke "test -d" to check
	// whether it is a directory.
	//
	// Unlike Bazel, in which a host is always present, a repo
	// platform without workers has no such locations, unless it has
	// a container image. This doesn't fail for the same reason as
	// path.exists: rules probe for optional files and directories.
	execPKIXPublicKey, useImage, err := mrc.getRepoPlatformWorkersOrImage()
	if err != nil {
		return false, err
	}
	if useImage {
		pathType, err := mrc.getRepoPlatformImagePathType(repoPlatformPath)
		return pathType == model_analysis_pb.RepoPlatformImagePathType_Value_DIRECTORY, err
	}
	if execPKIXPublicKey == nil {
		return false, nil
	}
	executeRequest, err := mrc.newHostCommandExecuteRequest(
		[]string{"sh", "-c", shellquote.Join("test", "-d", repoPlatformPath.GetUNIXString())},
		"/",
	)
	if err != nil {
		return false, err
	}
	actionResult := mrc.environment.GetActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.ActionResult_KeyBuilder{}).
				SetExecuteRequest(executeRequest.Message.Build()).
				SetFailureDeclaration(model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA),
			executeRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return false, evaluation.ErrMissingDependency
	}
	return actionResult.Message.GetExitCode() == 0, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) Readdir(p *model_starlark.BarePath) ([]path.Component, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}
	if err := mrc.maybePreloadPath(p); err != nil {
		return nil, err
	}

	r, repoPlatformPath, err := mrc.resolveInputRootPath(p)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", p.GetUNIXString(), err)
	}
	if r != nil {
		// Path resolves to a location inside the input root.
		// Directories of other repos may only be partially
		// present, meaning they need to be loaded completely
		// to obtain an accurate listing.
		if _, isFile := r.getFile(); isFile {
			return nil, fmt.Errorf("%#v is not a directory", p.GetUNIXString())
		}
		d := r.getCurrentDirectory()
		if err := d.maybeMakeComplete(mrc.directoryLoadOptions); err != nil {
			return nil, err
		}
		if err := d.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
			return nil, err
		}
		filenames := slices.Concat(
			slices.Collect(maps.Keys(d.directories)),
			slices.Collect(maps.Keys(d.files)),
			slices.Collect(maps.Keys(d.symlinks)),
		)
		slices.SortFunc(filenames, func(a, b path.Component) int {
			return strings.Compare(a.String(), b.String())
		})
		return filenames, nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a directory provided by the operating system or
	// stored in the home directory). List it in the image of the
	// repo platform, or invoke "ls -A" to obtain a directory
	// listing.
	if _, useImage, err := mrc.getRepoPlatformWorkersOrImage(); err != nil {
		return nil, err
	} else if useImage {
		v, exists, err := mrc.getRepoPlatformImagePath(repoPlatformPath)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("cannot resolve %#v: path does not exist", p.GetUNIXString())
		}
		filenames, err := readRepoPlatformImageDirectoryNames(mrc.context, mrc.directoryReaders.DirectoryEntries, v)
		if err != nil {
			return nil, fmt.Errorf("cannot list %#v: %w", p.GetUNIXString(), err)
		}
		if v.Message.GetRealPath() == "" {
			// The root directory also contains the
			// directories that the sandbox mounts, and
			// the input root.
			filenames = append(filenames, fixedInputRootComponent)
			for name := range repoPlatformSandboxDirectories {
				filenames = append(filenames, name)
			}
			slices.SortFunc(filenames, func(a, b path.Component) int {
				return strings.Compare(a.String(), b.String())
			})
			filenames = slices.Compact(filenames)
		}
		return filenames, nil
	}

	// Ideally we'd run "find . -depth 1 -print0", but that does not
	// return paths in sorted order. Sorting on our end leads to
	// unnecessary cache invalidation.
	mrc.maybeGetFileReader()
	if mrc.fileReader == nil {
		return nil, evaluation.ErrMissingDependency
	}
	executeRequest, err := mrc.newHostCommandExecuteRequest(
		[]string{"ls", "-A"},
		repoPlatformPath.GetUNIXString(),
	)
	if err != nil {
		return nil, err
	}
	actionResult := mrc.environment.GetSuccessfulActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
				SetExecuteRequest(executeRequest.Message.Build()),
			executeRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Extract filenames from the output of "ls".
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}
	stdout, err := model_command.ReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, maximumLargeStringSizeBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}
	var filenames []path.Component
	for filenameBytes := range bytes.SplitSeq(bytes.TrimSuffix(stdout, []byte{'\n'}), []byte{'\n'}) {
		filenameStr, valid := bytesToValidString(filenameBytes)
		if !valid {
			return nil, fmt.Errorf("invalid UTF-8 character sequences in filename %#v", filenameStr)
		}
		filename, ok := path.NewComponent(filenameStr)
		if !ok {
			return nil, fmt.Errorf("invalid filename %#v", filenameStr)
		}
		filenames = append(filenames, filename)
	}
	return filenames, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) Realpath(p *model_starlark.BarePath) (*model_starlark.BarePath, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}
	if err := mrc.maybePreloadPath(p); err != nil {
		return nil, err
	}

	r, repoPlatformPath, err := mrc.resolveInputRootPath(p)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", p.GetUNIXString(), err)
	}
	if r != nil {
		// Path resolves to a location inside the input root.
		// Return the path with all symbolic links expanded.
		realPath := mrc.stableInputRootPath
		for _, component := range r.getRealPath().ToComponentPath() {
			realPath = realPath.Append(component)
		}
		return realPath, nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a file provided by the operating system or stored
	// in the home directory). Resolve it in the image of the repo
	// platform, or invoke "realpath" to resolve it.
	if _, useImage, err := mrc.getRepoPlatformWorkersOrImage(); err != nil {
		return nil, err
	} else if useImage {
		v, exists, err := mrc.getRepoPlatformImagePath(repoPlatformPath)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("cannot resolve %#v: path does not exist", p.GetUNIXString())
		}
		realPath, err := parseRepoPlatformImageBarePath(v.Message.GetRealPath())
		if err != nil {
			return nil, fmt.Errorf("invalid real path %#v: %w", v.Message.GetRealPath(), err)
		}
		return realPath, nil
	}

	mrc.maybeGetFileReader()
	if mrc.fileReader == nil {
		return nil, evaluation.ErrMissingDependency
	}
	executeRequest, err := mrc.newHostCommandExecuteRequest(
		[]string{"realpath", "--", repoPlatformPath.GetUNIXString()},
		path.EmptyBuilder.GetUNIXString(),
	)
	if err != nil {
		return nil, err
	}
	actionResult := mrc.environment.GetSuccessfulActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
				SetExecuteRequest(executeRequest.Message.Build()),
			executeRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Capture the standard output of "realpath" and trim the
	// trailing newline character that it adds.
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}
	stdout, err := model_command.ReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, maximumLargeStringSizeBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}
	stdoutStr := strings.TrimSuffix(string(stdout), "\n")
	var resolver model_starlark.PathResolver
	if err := path.Resolve(
		path.UNIXFormat.NewParser(stdoutStr),
		path.NewAbsoluteScopeWalker(&resolver),
	); err != nil {
		return nil, fmt.Errorf("failed to resolve path %#v: %w", stdoutStr, err)
	}
	return resolver.CurrentPath, nil
}

// externalRepoAddingPathUnpackerInto is a decorator for
// UnpackerInto[*model_starlark.BarePath] that checks whether paths
// refer to ones belonging to external repositories. If they do, it
// ensures that the repo belonging to that path is added to the input
// root. Its contents are not loaded, as the path may never be
// accessed. Operations that access paths call maybePreloadPath().
type externalRepoAddingPathUnpackerInto[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	context *moduleOrRepositoryContext[TReference, TMetadata]
	base    unpack.UnpackerInto[*model_starlark.BarePath]
}

func (ui *externalRepoAddingPathUnpackerInto[TReference, TMetadata]) maybeAddExternalRepo(bp *model_starlark.BarePath) error {
	mrc := ui.context
	if components := bp.GetRelativeTo(mrc.externalPath); len(components) >= 1 {
		return mrc.maybeAddExternalRepo(components[0])
	}
	return nil
}

func (ui *externalRepoAddingPathUnpackerInto[TReference, TMetadata]) UnpackInto(thread *eval.Thread, v eval.Value, dst **model_starlark.BarePath) error {
	if err := ui.base.UnpackInto(thread, v, dst); err != nil {
		return err
	}
	return ui.maybeAddExternalRepo(*dst)
}

func (ui *externalRepoAddingPathUnpackerInto[TReference, TMetadata]) Canonicalize(thread *eval.Thread, v eval.Value) (eval.Value, error) {
	var bp *model_starlark.BarePath
	if err := ui.UnpackInto(thread, v, &bp); err != nil {
		return nil, err
	}
	if err := ui.maybeAddExternalRepo(bp); err != nil {
		return nil, err
	}
	return eval.String(bp.GetUNIXString()), nil
}

func (ui *externalRepoAddingPathUnpackerInto[TReference, TMetadata]) GetConcatenationOperator() syntax.Token {
	return ui.base.GetConcatenationOperator()
}

// relativizeSymlinks is a post-processing pass that can be applied
// against the repo contents to eliminate any symbolic links that have
// absolute targets, or are relative and for which we can't trivially
// determine they don't escape the repo.
//
// Symbolic links pointing to locations inside the stable input root
// are rewritten to relative paths. Symbolic links pointing to locations
// outside the stable input root refer to files on the repo platform.
// These are rewritten to point into copied_from_repo_platform, and the
// corresponding SourceTree is merged into the input root, so that the
// files can be copied into the repo's SourceTree.
//
// This post-processing is necessary to ensure that symbolic links can
// be expanded without depending on the stable input root path, or
// files stored on the host file system of the repo platform workers.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) relativizeSymlinks(maximumEscapementLevels uint32) error {
	mrc.maybeGetDirectoryCreationParameters()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return err
	}
	if mrc.directoryLoadOptions == nil {
		return evaluation.ErrMissingDependency
	}

	// Resolve symlink targets within the input root. Absolute
	// paths are resolved relative to the input root if they reside
	// below the stable input root path. Symlinks are not resolved
	// any further than needed: if the target of a symlink is
	// another symlink, it is left pointing to that symlink.
	r := newChangeTrackingDirectoryResolver(mrc.directoryLoadOptions, mrc.inputRootDirectory)
	r.allowAbsolutePaths = true
	r.noFollowTerminal = true
	var dPath *path.Trace
	for _, component := range mrc.subdirectoryPath {
		d, ok := r.getCurrentDirectory().directories[component]
		if !ok {
			return nil
		}
		r.pushDirectory(component, d)
		dPath = dPath.Append(component)
	}

	// Capture all files on the repo platform in parallel, by only
	// reporting missing dependencies at the very end.
	missingDependencies := false
	if err := mrc.relativizeSymlinksRecursively(r, dPath, maximumEscapementLevels, &missingDependencies); err != nil {
		return err
	}
	if missingDependencies {
		return evaluation.ErrMissingDependency
	}
	return nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) relativizeSymlinksRecursively(r *symlinkFollowingResolver[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]], dPath *path.Trace, maximumEscapementLevels uint32, missingDependencies *bool) error {
	d := r.getCurrentDirectory()
	if d.maximumSymlinkEscapementLevelsAtMost(maximumEscapementLevels) {
		// This directory is guaranteed to not contain any symlinks
		// that escape beyond the maximum number of permitted levels.
		// There is no need to traverse it.
		return nil
	}

	if err := d.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
		return err
	}
	for name, target := range d.symlinks {
		escapementCounter := model_filesystem.NewEscapementCountingScopeWalker()
		if err := path.Resolve(target, escapementCounter); err != nil {
			return fmt.Errorf("failed to resolve symlink %#v %w", name.String(), err)
		}
		if levels := escapementCounter.GetLevels(); levels != nil && *levels <= maximumEscapementLevels {
			continue
		}

		// Target of this symlink is absolute or has too many ".."
		// components.
		rTarget := r.clone()
		normalizedPath, scopeWalker := path.EmptyBuilder.Join(mrc.virtualRootScopeWalkerFactory.New(rTarget))
		if err := path.Resolve(target, path.NewLoopDetectingScopeWalker(scopeWalker)); err != nil {
			return fmt.Errorf("failed to resolve symlink %#v: %w", dPath.Append(name).GetUNIXString(), err)
		}
		if rTarget.isInRoot() {
			// Symlink points to a file that resides inside
			// the input root. Rewrite the target to be of
			// shape "../../a/b/c".
			newTarget := rTarget.getRealPath().RelativeToReversible(dPath.ToComponentPath())
			if newTarget.GetUp() > int(maximumEscapementLevels) {
				return fmt.Errorf("symlink %#v resolves to a path outside the repo", dPath.Append(name).GetUNIXString())
			}
			d.symlinks[name] = newTarget
		} else {
			// Symlink points to a file that resides outside
			// the input root, meaning it refers to a file
			// that is part of the installation of the repo
			// platform worker. Let the symlink point into
			// copied_from_repo_platform, and ensure that the
			// files it refers to are captured.
			//
			// Only capture files once the repo platform is
			// known to have workers or a container image. On
			// one that has neither, capturing fails without
			// saying what to do.
			execPKIXPublicKey, useImage, err := mrc.getRepoPlatformWorkersOrImage()
			if err != nil {
				if !errors.Is(err, evaluation.ErrMissingDependency) {
					return err
				}
				*missingDependencies = true
				continue
			}
			if execPKIXPublicKey == nil && !useImage {
				return fmt.Errorf("symlink %#v with target %#v: %w", dPath.Append(name).GetUNIXString(), normalizedPath.GetUNIXString(), mrc.newNoWorkersError())
			}

			// The path may contain ".." components, as
			// path.Builder can't remove them without knowing
			// whether the preceding components are symbolic
			// links. Resolve these physically, as SourceTree
			// can only be requested for paths without them.
			hostPath, hostPathExists, err := mrc.resolveRepoPlatformPath(normalizedPath)
			if err != nil {
				if !errors.Is(err, evaluation.ErrMissingDependency) {
					return fmt.Errorf("failed to resolve target of symlink %#v: %w", dPath.Append(name).GetUNIXString(), err)
				}
				*missingDependencies = true
				continue
			}
			if !hostPathExists {
				// The target does not exist on the
				// repo platform. Let the symlink point
				// to itself, so that it remains
				// dangling, even if files are merged
				// into copied_from_repo_platform.
				d.symlinks[name] = path.ComponentPath{name}
				continue
			}
			if len(hostPath.ToComponentPath()) == 0 {
				return fmt.Errorf("symlink %#v points to the root directory of the repo platform", dPath.Append(name).GetUNIXString())
			}
			if err := mrc.maybeAddRepoPlatformPath(hostPath.ToComponentPath()); err != nil {
				if !errors.Is(err, evaluation.ErrMissingDependency) {
					return err
				}
				*missingDependencies = true
			}

			// Rewrite the target of the symlink to be of
			// shape "../../external/copied_from_repo_platform/${name}/a/b/c",
			// relative to the directory containing the
			// symlink.
			newTarget, err := getRelativeSymlinkTarget(
				getCopiedFromRepoPlatformDirectoryPath(mrc.repoPlatformName),
				hostPath,
				dPath.ToComponentPath(),
			)
			if err != nil {
				return err
			}
			escapementCounter := model_filesystem.NewEscapementCountingScopeWalker()
			if err := path.Resolve(newTarget, escapementCounter); err != nil {
				return err
			}
			if escapementCounter.GetLeadingLevels() > maximumEscapementLevels {
				return fmt.Errorf("symlink %#v resolves to a path outside the repo", dPath.Append(name).GetUNIXString())
			}
			d.symlinks[name] = newTarget
		}
	}

	for name, dChild := range d.directories {
		r.pushDirectory(name, dChild)
		err := mrc.relativizeSymlinksRecursively(r, dPath.Append(name), maximumEscapementLevels+1, missingDependencies)
		r.popDirectory()
		if err != nil {
			return err
		}
	}
	return nil
}

// isCredentialHeader returns true if an HTTP header provided to
// download() carries credentials. Such headers are not sent, as they
// would otherwise end up in keys that are stored. The fetcher obtains
// credentials from the credential service instead.
func isCredentialHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Authorization", "Cookie", "Proxy-Authorization":
		return true
	default:
		return false
	}
}

// sentDownloadHeaders are the names of the HTTP headers provided to
// download() and download_and_extract() that are sent, in canonical
// form. These are the ones rules use that can't carry credentials.
// Headers are placed in keys that are stored, while any other header
// may carry credentials, such as GitLab's PRIVATE-TOKEN.
var sentDownloadHeaders = map[string]struct{}{
	"Accept":               {},
	"Accept-Encoding":      {},
	"Accept-Language":      {},
	"Cache-Control":        {},
	"If-Modified-Since":    {},
	"If-None-Match":        {},
	"Range":                {},
	"User-Agent":           {},
	"X-Github-Api-Version": {},
}

// getDownloadHeaders returns the HTTP headers provided to download()
// or download_and_extract() that are placed in the fetch target, in
// sorted order. Credential headers are left out, as they would be
// stored. getUnusedCredentialHosts() reports them. Unlike Bazel, which sends
// any header, other headers cause the call to fail, as they may carry
// credentials that would be stored.
func getDownloadHeaders(headers map[string]string) (protorecord.Built[protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]], error) {
	// Canonicalize header names, so that the spelling of names
	// doesn't affect keys.
	canonicalHeaders := make(map[string]string, len(headers))
	for name, value := range headers {
		if isCredentialHeader(name) {
			continue
		}
		canonicalName := http.CanonicalHeaderKey(name)
		if _, ok := sentDownloadHeaders[canonicalName]; !ok {
			return protorecord.Built[protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]]{}, fmt.Errorf("header %#v is not sent, as it may carry credentials that would be stored. Only %s are sent; provide credentials through --credential_host", name, strings.Join(slices.Sorted(maps.Keys(sentDownloadHeaders)), ", "))
		}
		if _, ok := canonicalHeaders[canonicalName]; ok {
			return protorecord.Built[protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]]{}, fmt.Errorf("header %#v is provided multiple times", canonicalName)
		}
		canonicalHeaders[canonicalName] = value
	}
	sortedHeaders := make([]protorecord.Built[model_fetch_pb.Target_HeaderView], 0, len(canonicalHeaders))
	for _, name := range slices.Sorted(maps.Keys(canonicalHeaders)) {
		sortedHeaders = append(sortedHeaders, (&model_fetch_pb.Target_HeaderBuilder{}).
			SetName(name).
			SetValue(canonicalHeaders[name]).Build())
	}
	return protorecord.BuildRepeatedMessage(sortedHeaders...), nil
}

// hasURLCredentials returns true if a URL provided to download()
// contains user information, such as "https://user:token@host/file".
func hasURLCredentials(rawURL string) bool {
	parsedURL, err := url.Parse(rawURL)
	return err == nil && parsedURL.User != nil
}

// stripURLCredentials removes user information from URLs provided to
// download(), as the URLs are part of keys that are stored.
func stripURLCredentials(rawURLs []string) []string {
	strippedURLs := make([]string, 0, len(rawURLs))
	for _, rawURL := range rawURLs {
		if parsedURL, err := url.Parse(rawURL); err == nil && parsedURL.User != nil {
			parsedURL.User = nil
			rawURL = parsedURL.String()
		}
		strippedURLs = append(strippedURLs, rawURL)
	}
	return strippedURLs
}

// getUnusedCredentialHosts returns the hosts of URLs for which
// Starlark code provided credentials to download() or
// download_and_extract(), through "auth", credential headers or the
// user information of URLs, in sorted order. These are not used, as
// they would end up in keys that are stored. Many rules send tokens
// that grant no access, such as anonymous tokens of registries, which
// the fetcher obtains itself. Others pass tokens that the user
// configured. Unlike Bazel, which sends these credentials, failures
// that may be caused by their absence are reported with a hint how to
// provide them, unless the build may obtain credentials for each of
// these hosts.
func getUnusedCredentialHosts(urls []string, auth map[string]map[string]string, headers map[string]string) []string {
	urlsWithCredentials := urls
	if !slices.ContainsFunc(slices.Collect(maps.Keys(headers)), isCredentialHeader) {
		urlsWithCredentials = slices.DeleteFunc(slices.Clone(urls), func(url string) bool {
			return len(auth[url]) == 0 && !hasURLCredentials(url)
		})
	}
	return slices.Sorted(getURLHosts(slices.Values(urlsWithCredentials)))
}
