package analysis

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/search"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/unpack"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
)

type repositoryContext[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	moduleOrRepositoryContext *moduleOrRepositoryContext[TReference, TMetadata]
	canonicalRepo             label.CanonicalRepo
	originalName              label.ApparentRepo
	rootRepoComponent         path.Component
	attrs                     eval.Value
	buildEnvironment          repositoryContextBuildEnvironment[TReference, TMetadata]
}

// repositoryContextBuildEnvironment contains the functions that
// repository_ctx.build() depends on. Unlike the ones that are part of
// moduleOrRepositoryContextEnvironment, these are not available to
// module extensions. Analyzing targets requires that all module
// extensions have been evaluated.
type repositoryContextBuildEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	getFileRootDirectoryEnvironment[TReference, TMetadata]
	getProviderFromVisibleConfiguredTargetEnvironment[TReference, TMetadata]
	StarlarkValueEncodersObjectGetter[TReference, TMetadata]
}

var (
	_ eval.Value    = (*repositoryContext[object.LocalReference, model_core.ReferenceMetadata])(nil)
	_ eval.HasAttrs = (*repositoryContext[object.LocalReference, model_core.ReferenceMetadata])(nil)
)

// Repr writes the representation of the value.
func (repositoryContext[TReference, TMetadata]) Repr(_ *eval.Thread, p *eval.Printer) error {
	p.WriteString("<repository_ctx>")
	return nil
}

func (repositoryContext[TReference, TMetadata]) Type() string {
	return "repository_ctx"
}

func (repositoryContext[TReference, TMetadata]) Truth(*eval.Thread) (bool, error) {
	return true, nil
}

func (rc *repositoryContext[TReference, TMetadata]) Attr(thread *eval.Thread, name string) (eval.Value, error) {
	mrc := rc.moduleOrRepositoryContext
	switch name {
	// Fields shared with module_ctx.
	case "download":
		return eval.NewBuiltin("repository_ctx.download", mrc.doDownload), nil
	case "download_and_extract":
		return eval.NewBuiltin("repository_ctx.download_and_extract", mrc.doDownloadAndExtract), nil
	case "execute":
		return eval.NewBuiltin("repository_ctx.execute", mrc.doExecute), nil
	case "extract":
		return eval.NewBuiltin("repository_ctx.extract", mrc.doExtract), nil
	case "file":
		return eval.NewBuiltin("repository_ctx.file", mrc.doFile), nil
	case "getenv":
		return eval.NewBuiltin("repository_ctx.getenv", mrc.doGetenv), nil
	case "os":
		return &repositoryOS[TReference, TMetadata]{moduleOrRepositoryContext: mrc}, nil
	case "path":
		return eval.NewBuiltin("repository_ctx.path", mrc.doPath), nil
	case "read":
		return eval.NewBuiltin("repository_ctx.read", mrc.doRead), nil
	case "report_progress":
		return eval.NewBuiltin("repository_ctx.report_progress", mrc.doReportProgress), nil
	case "watch":
		return eval.NewBuiltin("repository_ctx.watch", mrc.doWatch), nil
	case "which":
		return eval.NewBuiltin("repository_ctx.which", mrc.doWhich), nil

	// Fields specific to repository_ctx.
	case "attr":
		return rc.attrs, nil
	case "build":
		return eval.NewBuiltin("repository_ctx.build", rc.doBuild), nil
	case "delete":
		return eval.NewBuiltin("repository_ctx.delete", rc.doDelete), nil
	case "name":
		return eval.String(rc.canonicalRepo.String()), nil
	case "original_name":
		return eval.String(rc.originalName.String()), nil
	case "patch":
		return eval.NewBuiltin("repository_ctx.patch", rc.doPatch), nil
	case "rename":
		return eval.NewBuiltin("repository_ctx.rename", rc.doRename), nil
	case "repo_metadata":
		return eval.NewBuiltin("repository_ctx.repo_metadata", rc.doRepoMetadata), nil
	case "symlink":
		return eval.NewBuiltin("repository_ctx.symlink", rc.doSymlink), nil
	case "template":
		return eval.NewBuiltin("repository_ctx.template", rc.doTemplate), nil
	case "watch_tree":
		return eval.NewBuiltin("repository_ctx.watch_tree", mrc.doWatch), nil
	case "workspace_root":
		if err := mrc.maybeGetStableInputRootPath(); err != nil {
			return nil, err
		}
		if err := mrc.maybeAddExternalRepo(rc.rootRepoComponent); err != nil {
			return nil, err
		}
		return model_starlark.NewPath(mrc.externalPath.Append(rc.rootRepoComponent), mrc), nil
	}
	return nil, eval.NoSuchAttrError{Value: rc, Name: name}
}

func (repositoryContext[TReference, TMetadata]) AttrNames(*eval.Thread) ([]string, error) {
	return []string{
		"attr",
		"build",
		"delete",
		"download_and_extract",
		"download",
		"execute",
		"extract",
		"file",
		"getenv",
		"name",
		"original_name",
		"os",
		"patch",
		"path",
		"read",
		"rename",
		"repo_metadata",
		"report_progress",
		"symlink",
		"template",
		"watch",
		"watch_tree",
		"which",
		"workspace_root",
	}, nil
}

// doBuild implements repository_ctx.build(), which is an extension that
// is not provided by Bazel. It builds targets, and makes the files
// contained in DefaultInfo.files available to the repository rule. A
// dict is returned that maps the labels of the targets to the paths of
// these files.
//
// Bazel cannot provide this, as it fetches all repos that a build needs
// before executing any actions. Repository rules that depend on software
// that needs to be built (e.g., to run its own configure scripts) need
// to build it themselves, or require that it is provided by the host.
//
// Repository rules don't have a configuration. Targets are therefore
// built using an empty one, meaning that all build settings have their
// default values.
func (rc *repositoryContext[TReference, TMetadata]) doBuild(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc := rc.moduleOrRepositoryContext
	currentPackage, err := model_starlark.CurrentFilePackage(thread)
	if err != nil {
		return nil, err
	}
	var targets []label.ResolvedLabel
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"targets", unpack.Bind(&targets, unpack.List(model_starlark.NewLabelOrStringUnpackerInto[TReference, TMetadata](currentPackage))),
	); err != nil {
		return nil, err
	}

	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	valueReaders, gotValueReaders := getStarlarkValueReaders(rc.buildEnvironment)
	if mrc.directoryLoadOptions == nil || !gotValueReaders {
		return nil, evaluation.ErrMissingDependency
	}

	// Build all targets in parallel, by only reporting missing
	// dependencies at the very end.
	missingDependencies := false
	result := eval.NewDict()
	for _, target := range targets {
		canonicalLabel, err := target.AsCanonical()
		if err != nil {
			return nil, err
		}
		paths, err := rc.buildTarget(canonicalLabel, valueReaders)
		if err != nil {
			if !errors.Is(err, evaluation.ErrMissingDependency) {
				return nil, fmt.Errorf("target %#v: %w", canonicalLabel.String(), err)
			}
			missingDependencies = true
			continue
		}
		if err := result.SetKey(thread, model_starlark.NewLabel[TReference, TMetadata](target), eval.NewList(paths)); err != nil {
			return nil, err
		}
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}
	return result, nil
}

// buildTarget builds a single target, adds the files contained in
// DefaultInfo.files to the input root, and returns their paths.
func (rc *repositoryContext[TReference, TMetadata]) buildTarget(target label.CanonicalLabel, valueReaders *model_starlark.ValueReaders[TReference]) ([]eval.Value, error) {
	mrc := rc.moduleOrRepositoryContext
	e := rc.buildEnvironment

	// Like for any other files that repository rules access, the
	// visibility of the target is not considered.
	defaultInfoFields, _, err := getProviderFromVisibleConfiguredTarget(
		e,
		target.GetCanonicalPackage().String(),
		target.String(),
		model_core.NewSimpleMessage[TReference](model_core_pb.DecodableReferenceView{}),
		defaultInfoProviderIdentifier,
	)
	if err != nil {
		return nil, err
	}
	files, err := model_starlark.GetStructFieldValue(mrc.context, valueReaders.ListView, defaultInfoFields, "files")
	if err != nil {
		return nil, fmt.Errorf("field \"files\" of DefaultInfo: %w", err)
	}
	depset := files.Message.GetDepset()
	if !depset.IsSet() {
		return nil, errors.New("field \"files\" of DefaultInfo is not a depset")
	}

	missingDependencies := false
	var paths []eval.Value
	var errIter error
	for element := range model_starlark.AllListLeafElementsSkippingDuplicateParents(
		mrc.context,
		valueReaders.ListView,
		model_core.Nested(files, depset.GetElements()),
		map[model_core.Decodable[object.LocalReference]]struct{}{},
		&errIter,
	) {
		file := element.Message.GetFile()
		if !file.IsSet() {
			return nil, errors.New("field \"files\" of DefaultInfo contains an element that is not a File")
		}
		d, err := getFileRootDirectory(
			mrc.context,
			e,
			mrc.directoryReaders.DirectoryEntries,
			model_core.Nested(element, file),
			model_analysis_pb.DirectoryLayout_INPUT_ROOT,
		)
		if err != nil {
			if !errors.Is(err, evaluation.ErrMissingDependency) {
				return nil, err
			}
			missingDependencies = true
			continue
		}
		filePath, err := mrc.mergeFileRootDirectory(&d)
		if err != nil {
			return nil, err
		}
		paths = append(paths, model_starlark.NewPath(filePath, mrc))
	}
	if errIter != nil {
		return nil, errIter
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}
	return paths, nil
}

func (rc *repositoryContext[TReference, TMetadata]) doRename(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc := rc.moduleOrRepositoryContext
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}

	var src, dst *model_starlark.BarePath
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"src", unpack.Bind(&src, mrc.pathUnpackerInto),
		"dst", unpack.Bind(&dst, mrc.pathUnpackerInto),
	); err != nil {
		return nil, err
	}
	if err := mrc.checkWritablePath(src); err != nil {
		return nil, err
	}
	if err := mrc.checkWritablePath(dst); err != nil {
		return nil, err
	}

	// Look up the file, directory or symbolic link to rename.
	srcResolver := &changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(src, mrc.virtualRootScopeWalkerFactory.New(srcResolver)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", src.GetUNIXString(), err)
	}
	if !srcResolver.gotScope || srcResolver.TerminalName == nil {
		return nil, fmt.Errorf("%#v does not resolve to a location inside the repository", src.GetUNIXString())
	}
	srcDirectory, srcName := srcResolver.stack.Peek(), *srcResolver.TerminalName
	if err := srcDirectory.maybeLoadChild(mrc.directoryLoadOptions, srcName); err != nil {
		return nil, err
	}
	srcChildDirectory, isDirectory := srcDirectory.directories[srcName]
	srcFile, isFile := srcDirectory.files[srcName]
	srcSymlink, isSymlink := srcDirectory.symlinks[srcName]
	if !isDirectory && !isFile && !isSymlink {
		return nil, fmt.Errorf("%#v does not exist", src.GetUNIXString())
	}

	// Remove it from its original location before resolving the
	// destination, so that parent directories of the destination
	// that are created don't end up inside of it.
	delete(srcDirectory.directories, srcName)
	delete(srcDirectory.files, srcName)
	delete(srcDirectory.symlinks, srcName)

	dstResolver := &changeTrackingDirectoryNewFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(dst, mrc.virtualRootScopeWalkerFactory.New(dstResolver)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", dst.GetUNIXString(), err)
	}
	if dstResolver.TerminalName == nil {
		return nil, fmt.Errorf("%#v does not resolve to a file", dst.GetUNIXString())
	}
	dstDirectory, dstName := dstResolver.stack.Peek(), *dstResolver.TerminalName
	if err := dstDirectory.maybeLoadChild(mrc.directoryLoadOptions, dstName); err != nil {
		return nil, err
	}
	if _, ok := dstDirectory.directories[dstName]; ok {
		return nil, fmt.Errorf("%#v already exists", dst.GetUNIXString())
	}
	if _, ok := dstDirectory.files[dstName]; ok {
		return nil, fmt.Errorf("%#v already exists", dst.GetUNIXString())
	}
	if _, ok := dstDirectory.symlinks[dstName]; ok {
		return nil, fmt.Errorf("%#v already exists", dst.GetUNIXString())
	}

	switch {
	case isDirectory:
		dstDirectory.setDirectorySimple(dstName, srcChildDirectory)
	case isFile:
		dstDirectory.setFileSimple(dstName, srcFile)
	default:
		dstDirectory.setSymlinkSimple(dstName, srcSymlink)
	}
	return eval.None, nil
}

func (*repositoryContext[TReference, TMetadata]) doRepoMetadata(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	reproducible := false
	var attrsForReproducibility eval.Value = eval.None
	if len(args.Positional) > 0 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want 0", b.Name(), len(args.Positional))
	}
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"reproducible?", unpack.Bind(&reproducible, unpack.Bool),
		"attrs_for_reproducibility?", unpack.Bind(&attrsForReproducibility, unpack.Any),
	); err != nil {
		return nil, err
	}

	// Bazel uses this metadata to determine whether the contents
	// of repos may be cached across workspaces, and to amend
	// attributes to make them reproducible. In Bonanza the
	// contents of repos are always cached, and the value returned
	// by the implementation function is ignored.
	return eval.None, nil
}

func (rc *repositoryContext[TReference, TMetadata]) doDelete(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc := rc.moduleOrRepositoryContext
	mrc.maybeGetDirectoryCreationParameters()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}

	var filePath *model_starlark.BarePath
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
	); err != nil {
		return nil, err
	}
	if err := mrc.checkWritablePath(filePath); err != nil {
		return nil, err
	}

	r := &changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(filePath, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		if errors.Is(err, errDirectoryDoesNotExist) {
			return eval.Bool(false), nil
		}
		return nil, fmt.Errorf("cannot resolve %#v: %w", filePath.GetUNIXString(), err)
	}
	if r.TerminalName == nil {
		return nil, fmt.Errorf("%#v does not resolve to a file", filePath.GetUNIXString())
	}

	d := r.stack.Peek()
	if err := d.maybeLoadChild(mrc.directoryLoadOptions, *r.TerminalName); err != nil {
		return nil, err
	}

	if _, ok := d.directories[*r.TerminalName]; ok {
		delete(d.directories, *r.TerminalName)
		return eval.Bool(true), nil
	}
	if _, ok := d.files[*r.TerminalName]; ok {
		delete(d.files, *r.TerminalName)
		return eval.Bool(true), nil
	}
	if _, ok := d.symlinks[*r.TerminalName]; ok {
		delete(d.symlinks, *r.TerminalName)
		return eval.Bool(true), nil
	}
	return eval.Bool(false), nil
}

func (rc *repositoryContext[TReference, TMetadata]) doPatch(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc := rc.moduleOrRepositoryContext
	mrc.maybeGetDirectoryCreationParameters()
	mrc.maybeGetFileReader()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if err := mrc.maybeInitializePatchedFiles(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil || mrc.fileReader == nil {
		return nil, evaluation.ErrMissingDependency
	}

	var patchFile *model_starlark.BarePath
	var strip int
	var watchPatch string = "auto"
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"patch_file", unpack.Bind(&patchFile, mrc.pathUnpackerInto),
		"strip?", unpack.Bind(&strip, unpack.Int[int]()),
		"watch_patch?", unpack.Bind(&watchPatch, unpack.String),
	); err != nil {
		return nil, err
	}

	// Resolve patch file from the stable root directory.
	if err := mrc.maybePreloadPath(patchFile); err != nil {
		return nil, err
	}
	trackedPatchFile, _, err := mrc.resolveExistingFile(patchFile)
	if err != nil {
		return nil, err
	}
	if trackedPatchFile == nil {
		return nil, fmt.Errorf("patch file %#v is not located in the input root", patchFile.GetUNIXString())
	}

	// Resolve patch module directory as the "root" directory.
	repoDirectory, err := mrc.resolveRepoDirectory()
	if err != nil {
		return nil, err
	}

	// Apply the patch to the current repository.
	err = applyPatch(
		mrc.context,
		repoDirectory,
		mrc.directoryLoadOptions,
		strip,
		mrc.fileReader,
		func() (io.Reader, error) {
			return trackedPatchFile.contents.openRead(mrc.context, mrc.fileReader, mrc.patchedFiles)
		},
		mrc.patchedFiles,
		mrc.patchedFilesWriter,
		/* ignoreModuleFile = */ false,
	)
	if err != nil {
		return nil, fmt.Errorf("cannot apply patch %q: %w", patchFile.GetUNIXString(), err)
	}
	return eval.None, nil
}

func (rc *repositoryContext[TReference, TMetadata]) doSymlink(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc := rc.moduleOrRepositoryContext
	mrc.maybeGetDirectoryCreationParameters()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}

	var target *model_starlark.BarePath
	var linkName *model_starlark.BarePath
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"target", unpack.Bind(&target, mrc.pathUnpackerInto),
		"link_name", unpack.Bind(&linkName, mrc.pathUnpackerInto),
	); err != nil {
		return nil, err
	}
	if err := mrc.checkWritablePath(linkName); err != nil {
		return nil, err
	}

	// The target of the symbolic link is accessed when the
	// contents of the repo are captured. Preload it, so that only
	// the target is loaded, as opposed to the full contents of the
	// directories that need to be traversed to reach it.
	if err := mrc.maybePreloadPath(target); err != nil {
		return nil, err
	}

	// Resolve path at which symlink needs
	// to be created.
	r := &changeTrackingDirectoryNewFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(linkName, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", linkName.GetUNIXString(), err)
	}
	if r.TerminalName == nil {
		return nil, fmt.Errorf("%#v does not resolve to a file", linkName.GetUNIXString())
	}

	// Create symbolic link node.
	d := r.stack.Peek()
	if err := d.setSymlink(mrc.directoryLoadOptions, *r.TerminalName, target); err != nil {
		return nil, err
	}
	return eval.None, nil
}

func (rc *repositoryContext[TReference, TMetadata]) doTemplate(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc := rc.moduleOrRepositoryContext
	mrc.maybeGetDirectoryCreationParameters()
	mrc.maybeGetFileReader()
	stableInputRootPathError := mrc.maybeGetStableInputRootPath()
	if mrc.directoryCreationParameters == nil || mrc.fileReader == nil {
		return nil, evaluation.ErrMissingDependency
	}
	if stableInputRootPathError != nil {
		return nil, stableInputRootPathError
	}

	if len(args.Positional) > 4 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 4", b.Name(), len(args.Positional))
	}
	var filePath *model_starlark.BarePath
	var templatePath *model_starlark.BarePath
	var substitutions map[string][]byte
	executable := true
	var watchTemplate string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
		"template", unpack.Bind(&templatePath, mrc.pathUnpackerInto),
		"substitutions?", unpack.Bind(&substitutions, unpack.Dict(unpack.String, unpack.Bytes)),
		"executable?", unpack.Bind(&executable, unpack.Bool),
		"watch_template?", unpack.Bind(&watchTemplate, unpack.String),
	); err != nil {
		return nil, err
	}
	if err := mrc.checkWritablePath(filePath); err != nil {
		return nil, err
	}

	needles := make([][]byte, 0, len(substitutions))
	replacements := make([][]byte, 0, len(substitutions))
	for _, needle := range slices.Sorted(maps.Keys(substitutions)) {
		needles = append(needles, []byte(needle))
		replacements = append(replacements, substitutions[needle])
	}
	searchAndReplacer, err := search.NewMultiSearchAndReplacer(needles)
	if err != nil {
		return nil, fmt.Errorf("invalid substitution keys: %w", err)
	}

	// Load the template file.
	if err := mrc.maybePreloadPath(templatePath); err != nil {
		return nil, err
	}
	f, _, err := mrc.resolveExistingFile(templatePath)
	if err != nil {
		return nil, fmt.Errorf("cannot load template: %w", err)
	}
	if f == nil {
		return nil, fmt.Errorf("template %#v is not located in the input root", templatePath.GetUNIXString())
	}
	templateFile, err := f.contents.openRead(
		mrc.context,
		mrc.fileReader,
		mrc.patchedFiles,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to open template %#v: %w", templatePath.GetUNIXString(), err)
	}

	outputFileResolver := &changeTrackingDirectoryNewFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(filePath, mrc.virtualRootScopeWalkerFactory.New(outputFileResolver)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", filePath.GetUNIXString(), err)
	}
	if outputFileResolver.TerminalName == nil {
		return nil, fmt.Errorf("%#v does not resolve to a file", filePath.GetUNIXString())
	}

	if err := mrc.maybeInitializePatchedFiles(); err != nil {
		return nil, err
	}

	// Perform substitutions.
	patchedFileOffsetBytes := mrc.patchedFilesWriter.GetOffsetBytes()
	if err := searchAndReplacer.SearchAndReplace(mrc.patchedFilesWriter, bufio.NewReader(templateFile), replacements); err != nil {
		return nil, fmt.Errorf("failed to write to file at %#v: %w", filePath.GetUNIXString(), err)
	}

	if err := outputFileResolver.stack.Peek().setFile(
		mrc.directoryLoadOptions,
		*outputFileResolver.TerminalName,
		&changeTrackingFile[TReference, TMetadata]{
			isExecutable: executable,
			contents: patchedFileContents[TReference, TMetadata]{
				offsetBytes: patchedFileOffsetBytes,
				sizeBytes:   mrc.patchedFilesWriter.GetOffsetBytes() - patchedFileOffsetBytes,
			},
		},
	); err != nil {
		return nil, err
	}

	return eval.None, nil
}
