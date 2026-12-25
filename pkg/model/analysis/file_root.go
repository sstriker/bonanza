package analysis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/search"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

type getStarlarkFilePropertiesEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	getFileRootDirectoryEnvironment[TReference, TMetadata]

	DirectoryAccessParametersObjectGetter[TReference]
}

// getStarlarkFileProperties returns the properties of a file that is
// either a source file or an output file.
func getStarlarkFileProperties[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ctx context.Context, e getStarlarkFilePropertiesEnvironment[TReference, TMetadata], f model_core.Message[model_starlark_pb.FileView, TReference]) (model_core.Message[model_filesystem_pb.FilePropertiesView, TReference], error) {
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	if !gotDirectoryReaders {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, evaluation.ErrMissingDependency
	}
	d, err := getFileRootDirectory(ctx, e, directoryReaders.DirectoryEntries, f, model_analysis_pb.DirectoryLayout_INPUT_ROOT)
	if err != nil {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, err
	}
	fileProperties, isFile, err := d.resolveFile(ctx, directoryReaders.DirectoryEntries)
	if err != nil {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, err
	}
	if !isFile {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, fmt.Errorf("path %#v resolves to a directory, while a file was expected", d.filePath.GetUNIXString())
	}
	return fileProperties, nil
}

// getPackageOutputDirectoryPath returns the path of the directory in
// which output files of a package are placed, relative to the root
// directory of the input root or runfiles directory.
func getPackageOutputDirectoryPath[TReference object.BasicReference](configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference], canonicalPackage label.CanonicalPackage, directoryLayout model_analysis_pb.DirectoryLayout) (path.ComponentPath, error) {
	externalRelativePath := canonicalPackage.GetExternalRelativePath()
	switch directoryLayout {
	case model_analysis_pb.DirectoryLayout_INPUT_ROOT:
		configurationComponent, err := model_starlark.ConfigurationReferenceToComponent(configurationReference)
		if err != nil {
			return nil, err
		}
		return append(
			path.ComponentPath{
				model_starlark.ComponentBazelOut,
				configurationComponent,
				model_starlark.ComponentBin,
				model_starlark.ComponentExternal,
			},
			externalRelativePath...,
		), nil
	case model_analysis_pb.DirectoryLayout_RUNFILES:
		return externalRelativePath, nil
	default:
		return nil, errors.New("unknown directory layout")
	}
}

func fileGetPathInDirectoryLayout[TReference object.BasicReference](f model_core.Message[model_starlark_pb.FileView, TReference], directoryLayout model_analysis_pb.DirectoryLayout) (path.ComponentPath, error) {
	switch directoryLayout {
	case model_analysis_pb.DirectoryLayout_INPUT_ROOT:
		return model_starlark.FileGetInputRootPath(f, nil)
	case model_analysis_pb.DirectoryLayout_RUNFILES:
		return model_starlark.FileGetRunfilesPath(f)
	default:
		return nil, errors.New("unknown directory layout")
	}
}

// fileAndDependenciesCopierDirectory is a pair of directories that is
// tracked by fileAndDependenciesCopier: a directory in the source
// hierarchy, and the corresponding directory in the hierarchy that is
// being constructed.
type fileAndDependenciesCopierDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	source *changeTrackingDirectory[TReference, TMetadata]
	target *changeTrackingDirectory[TReference, TMetadata]
}

// fileAndDependenciesCopierResolver resolves paths within the source
// hierarchy of fileAndDependenciesCopier, while copying all directories,
// files and symbolic links that are traversed into the target
// hierarchy.
type fileAndDependenciesCopierResolver[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] = symlinkFollowingResolver[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]

// fileAndDependenciesCopier is responsible for copying files out of
// repos or the output root directories of target action results to a
// new directory hierarchy. This is used to extract individual files
// out of repos or target action results (e.g., just "foo.o", even
// though a target action also yields a "foo.d").
type fileAndDependenciesCopier[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	loadOptions        *changeTrackingDirectoryLoadOptions[TReference]
	directoriesScanned map[*changeTrackingDirectory[TReference, TMetadata]]struct{}

	// If set, symbolic links contained in copied directories whose
	// targets do not exist are left dangling, as opposed to causing
	// copying to fail.
	allowDanglingSymlinks bool
}

func newFileAndDependenciesCopier[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
) *fileAndDependenciesCopier[TReference, TMetadata] {
	return &fileAndDependenciesCopier[TReference, TMetadata]{
		loadOptions:        loadOptions,
		directoriesScanned: map[*changeTrackingDirectory[TReference, TMetadata]]struct{}{},
	}
}

// newResolver creates a resolver that can be passed to
// copyFileAndDependencies(), which copies from one root directory to
// another.
func (c *fileAndDependenciesCopier[TReference, TMetadata]) newResolver(sourceRootDirectory, targetRootDirectory *changeTrackingDirectory[TReference, TMetadata]) *fileAndDependenciesCopierResolver[TReference, TMetadata] {
	return newSymlinkFollowingResolver[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]](
		c,
		fileAndDependenciesCopierDirectory[TReference, TMetadata]{
			source: sourceRootDirectory,
			target: targetRootDirectory,
		},
	)
}

// lookupNode is called by fileAndDependenciesCopierResolver to look up
// a node in the source hierarchy. The node is copied into the target
// hierarchy, so that symbolic links can also be resolved there.
func (c *fileAndDependenciesCopier[TReference, TMetadata]) lookupNode(d fileAndDependenciesCopierDirectory[TReference, TMetadata], name path.Component) (symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]], bool, error) {
	var badNode symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]
	sourceNode, ok, err := (&changeTrackingDirectoryResolverBackend[TReference, TMetadata]{
		loadOptions: c.loadOptions,
	}).lookupNode(d.source, name)
	if err != nil || !ok {
		return badNode, ok, err
	}
	switch sourceNode.kind {
	case symlinkFollowingResolverNodeKindDirectory:
		targetChild, err := d.target.getOrCreateDirectory(name)
		if err != nil {
			return badNode, false, err
		}
		return symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{
			kind: symlinkFollowingResolverNodeKindDirectory,
			directory: fileAndDependenciesCopierDirectory[TReference, TMetadata]{
				source: sourceNode.directory,
				target: targetChild,
			},
		}, true, nil
	case symlinkFollowingResolverNodeKindFile:
		if err := d.target.setFile(c.loadOptions, name, sourceNode.file); err != nil {
			return badNode, false, err
		}
		return symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{
			kind: symlinkFollowingResolverNodeKindFile,
			file: sourceNode.file,
		}, true, nil
	default:
		if err := d.target.setSymlink(c.loadOptions, name, sourceNode.symlinkTarget); err != nil {
			return badNode, false, err
		}
		return symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{
			kind:          symlinkFollowingResolverNodeKindSymlink,
			symlinkTarget: sourceNode.symlinkTarget,
		}, true, nil
	}
}

// copyFileAndDependencies extracts a single file or directory from the
// source hierarchy and places it in the target hierarchy, starting
// resolution at the current directory of the provided resolver. Any
// symbolic links that need to be traversed are copied as well, and so
// is anything that symbolic links contained in a copied directory can
// reach.
func (c *fileAndDependenciesCopier[TReference, TMetadata]) copyFileAndDependencies(
	r *fileAndDependenciesCopierResolver[TReference, TMetadata],
	filePath path.Parser,
	fileType *model_starlark_pb.File_Owner_Type,
) error {
	if err := r.resolve(filePath); err != nil {
		return fmt.Errorf("failed to resolve path: %w", err)
	}

	if _, isFile := r.getFile(); isFile {
		// The file itself has already been copied by lookupNode().
		if fileType != nil && *fileType != model_starlark_pb.File_Owner_FILE {
			return fmt.Errorf("path %#v resolves to a file, while a directory was expected", filePath)
		}
		return nil
	}

	if fileType != nil && *fileType != model_starlark_pb.File_Owner_DIRECTORY {
		return fmt.Errorf("path %#v resolves to a directory, while a file was expected", filePath)
	}
	// The directory is copied in its entirety, meaning that it
	// needs to be loaded completely if it's only partially present.
	d := r.getCurrentDirectory()
	if err := d.source.maybeMakeComplete(c.loadOptions); err != nil {
		return err
	}
	if err := d.target.mergeDirectory(d.source, c.loadOptions); err != nil {
		return err
	}
	return c.scanDirectoryDependencies(r, 0)
}

// scanDirectoryDependencies visits all symbolic links in a directory
// hierarchy and ensures their targets are copied over into the newly
// created directory hierarchy as well.
func (c *fileAndDependenciesCopier[TReference, TMetadata]) scanDirectoryDependencies(
	r *fileAndDependenciesCopierResolver[TReference, TMetadata],
	maximumEscapementLevels uint32,
) error {
	// Prevent cyclic scanning of directories.
	d := r.getCurrentDirectory()
	if _, ok := c.directoriesScanned[d.target]; ok {
		return nil
	}
	c.directoriesScanned[d.target] = struct{}{}

	if d.target.maximumSymlinkEscapementLevelsAtMost(maximumEscapementLevels) {
		// This directory does not contain any symlinks that
		// escape the directory that was copied. This means that
		// there is no need to traverse it.
		return nil
	}

	if err := d.target.maybeLoadContents(c.loadOptions); err != nil {
		return err
	}
	if err := d.source.maybeLoadContents(c.loadOptions); err != nil {
		return err
	}

	for name, targetChild := range d.target.directories {
		r.pushDirectory(name, fileAndDependenciesCopierDirectory[TReference, TMetadata]{
			source: d.source.directories[name],
			target: targetChild,
		})
		err := c.scanDirectoryDependencies(r, maximumEscapementLevels+1)
		r.popDirectory()
		if err != nil {
			return err
		}
	}

	for _, target := range d.target.symlinks {
		if err := c.copyFileAndDependencies(
			r.clone(),
			target,
			/* fileType = */ nil,
		); err != nil && (!c.allowDanglingSymlinks || !isDanglingSymlinkError(err)) {
			return err
		}
	}
	return nil
}

const (
	// The size of the blocks in which segment lists of composed
	// files are fetched from storage, and how many are fetched
	// ahead of the one being parsed.
	composedFileSegmentsReadAheadBlockSizeBytes = 1 << 21
	composedFileSegmentsReadAheadConcurrency    = 16
)

func (c *baseComputer[TReference, TMetadata]) ComputeFileRootValue(ctx context.Context, key model_core.Message[model_analysis_pb.FileRoot_KeyView, TReference], e FileRootEnvironment[TReference, TMetadata]) (PatchedFileRootValue[TMetadata], error) {
	f := model_core.Nested(key, key.Message.GetFile())
	if !f.Message.IsSet() {
		return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("no file provided")
	}
	fileLabel, err := label.NewCanonicalLabel(f.Message.GetLabel())
	if err != nil {
		return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("invalid file label: %w", err)
	}

	if o := f.Message.GetOwner(); o.IsSet() {
		targetName, err := label.NewTargetName(o.GetTargetName())
		if err != nil {
			return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("invalid target name: %w", err)
		}

		variant := model_core.Nested(f, o.GetVariant())
		targetLabel := fileLabel.GetCanonicalPackage().AppendTargetName(targetName)
		patchedVariant := model_core.Patch(e, variant)
		output := e.GetTargetOutputValue(
			model_core.NewPatchedMessage(
				(&model_analysis_pb.TargetOutput_KeyBuilder{}).
					SetLabel(targetLabel.String()).
					SetVariant(patchedVariant.Message).
					SetPackageRelativePath(fileLabel.GetTargetName().String()),
				patchedVariant.Patcher,
			),
		)
		if !output.IsSet() {
			return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
		}

		// TODO: Process output definitions using views.
		source := output.Message.GetDefinition()
		switch source.WhichSource() {
		case model_analysis_pb.TargetOutputDefinition_ActionId_case:
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
			patchedVariant := model_core.Patch(e, variant)
			targetActionResult := e.GetTargetActionResultValue(
				model_core.NewPatchedMessage(
					(&model_analysis_pb.TargetActionResult_KeyBuilder{}).
						SetId((&model_analysis_pb.TargetActionIdBuilder{}).
							SetLabel(targetLabel.String()).
							SetVariant(patchedVariant.Message).
							SetActionId(source.GetActionId()).Build()),
					patchedVariant.Patcher,
				),
			)
			if !gotDirectoryCreationParameters || !gotDirectoryReaders || !targetActionResult.IsSet() {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}

			// Target actions may emit multiple outputs, but
			// we should return a file root that only
			// contains a single output. Create a new
			// directory hierarchy that only contains a copy
			// of the file that was requested (and any
			// symlink targets).
			originalOutputRootDirectory := changeTrackingDirectory[TReference, TMetadata]{
				unmodifiedDirectory: newUnmodifiedDirectoryFromContents(model_core.Nested(targetActionResult, targetActionResult.Message.GetOutputRoot())),
			}
			filePath, err := model_starlark.FileGetInputRootPath(f, nil)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			loadOptions := &changeTrackingDirectoryLoadOptions[TReference]{
				context:                ctx,
				directoryEntriesReader: directoryReaders.DirectoryEntries,
			}
			trimmedOutputRootDirectory := &changeTrackingDirectory[TReference, TMetadata]{}
			copier := newFileAndDependenciesCopier[TReference, TMetadata](loadOptions)
			if err := copier.copyFileAndDependencies(
				copier.newResolver(&originalOutputRootDirectory, trimmedOutputRootDirectory),
				filePath,
				ptrTo(o.GetType()),
			); err != nil {
				if !errors.Is(err, errSymlinkFollowingResolverFileNotFound) {
					return PatchedFileRootValue[TMetadata]{}, err
				}

				// Target action outputs contain one or
				// more symbolic links pointing to files
				// that were provided as inputs. Merge
				// the input root of the action with the
				// outputs and retry.
				//
				// We only try to do this when needed,
				// as it's only rarely the case that
				// such dependencies exist.
				patchedVariant := model_core.Patch(e, variant)
				targetActionInputRoot := e.GetTargetActionInputRootValue(
					model_core.NewPatchedMessage(
						(&model_analysis_pb.TargetActionInputRoot_KeyBuilder{}).
							SetId((&model_analysis_pb.TargetActionIdBuilder{}).
								SetLabel(targetLabel.String()).
								SetVariant(patchedVariant.Message).
								SetActionId(source.GetActionId()).Build()),
						patchedVariant.Patcher,
					),
				)
				if !targetActionInputRoot.IsSet() {
					return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
				}
				if err := originalOutputRootDirectory.mergeDirectoryMessage(
					newUnmodifiedDirectoryFromReference(model_core.Nested(targetActionInputRoot, targetActionInputRoot.Message.GetInputRootReference())),
					loadOptions,
				); err != nil {
					return PatchedFileRootValue[TMetadata]{}, err
				}

				copier := newFileAndDependenciesCopier[TReference, TMetadata](loadOptions)
				trimmedOutputRootDirectory = &changeTrackingDirectory[TReference, TMetadata]{}
				if err = copier.copyFileAndDependencies(
					copier.newResolver(&originalOutputRootDirectory, trimmedOutputRootDirectory),
					filePath,
					ptrTo(o.GetType()),
				); err != nil {
					return PatchedFileRootValue[TMetadata]{}, err
				}
			}

			switch key.Message.GetDirectoryLayout() {
			case model_analysis_pb.DirectoryLayout_INPUT_ROOT:
				return createFileRootFromChangeTrackingDirectory(
					ctx,
					e,
					directoryReaders.DirectoryEntries,
					directoryCreationParameters,
					trimmedOutputRootDirectory,
				)
			case model_analysis_pb.DirectoryLayout_RUNFILES:
				// Merge the bazel-out/*/bin/external/*
				// directories into external/*.
				externalDirectory, err := trimmedOutputRootDirectory.getOrCreateDirectory(model_starlark.ComponentExternal)
				if err != nil {
					return PatchedFileRootValue[TMetadata]{}, err
				}
				if bazelOutDirectory, ok := trimmedOutputRootDirectory.directories[model_starlark.ComponentBazelOut]; ok {
					for configurationName, configurationDirectory := range bazelOutDirectory.directories {
						if binDirectory, ok := configurationDirectory.directories[model_starlark.ComponentBin]; ok {
							if configurationExternalDirectory, ok := binDirectory.directories[model_starlark.ComponentExternal]; ok {
								if err := externalDirectory.mergeDirectory(configurationExternalDirectory, loadOptions); err != nil {
									return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to merge outputs of configuration %#v: %w", configurationName.String(), err)
								}
							}
						}
					}
				}

				// TODO: We still need to repair
				// symbolic links that point to source
				// files or files belonging to different
				// configurations.

				return createFileRootFromChangeTrackingDirectory(
					ctx,
					e,
					directoryReaders.DirectoryEntries,
					directoryCreationParameters,
					externalDirectory,
				)
			default:
				return PatchedFileRootValue[TMetadata]{}, errors.New("unknown directory layout")
			}

		case model_analysis_pb.TargetOutputDefinition_ExpandTemplate_case:
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			fileCreationParameters, gotFileCreationParameters := e.GetFileCreationParametersObject(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
			fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
			if !gotDirectoryCreationParameters || !gotFileCreationParameters || !gotFileReader {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}

			// Look up template file.
			templateFileProperties, err := getStarlarkFileProperties(ctx, e, model_core.Nested(output, source.GetExpandTemplate().GetTemplate()))
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to file properties of template: %w", err)
			}
			templateContentsEntry, err := model_filesystem.NewFileContentsEntry(model_core.Nested(templateFileProperties, templateFileProperties.Message.GetContents()))
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			// Create search and replacer for performing substitutions.
			substitutions := source.GetExpandTemplate().GetSubstitutions()
			needles := make([][]byte, 0, substitutions.Len())
			replacements := make([][]byte, 0, substitutions.Len())
			builtins := e.GetBuiltinsModuleNamesValue(&model_analysis_pb.BuiltinsModuleNames_KeyBuilder{})
			encoders, gotEncoders := getStarlarkValueEncoders(e)
			if !builtins.IsSet() || !gotEncoders {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}
			thread, err := c.newStarlarkThread(ctx, e, encoders, builtins.Message.GetBuiltinsModuleNames().ToSlice())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			for substitution := range substitutions.Values() {
				before := len(replacements)
				if err := expandFormattedValues[TReference, TMetadata](nil, thread, model_core.Nested(output, substitution.GetValues()), func(value string) error {
					replacements = append(replacements, []byte(value))
					return nil
				}); err != nil {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to compute substitution %q: %w", substitution.GetNeedle(), err)
				}
				if len(replacements) != before+1 {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("expected exactly one replacement for %q", substitution.GetNeedle())
				}
				needles = append(needles, substitution.GetNeedle())
			}
			searchAndReplacer, err := search.NewMultiSearchAndReplacer(needles)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("invalid substitution keys: %w", err)
			}

			// Perform substitutions and create a new Merkle tree
			// for the resulting output file.
			pipeReader, pipeWriter := io.Pipe()
			var outputFileContents model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]
			group, groupCtx := errgroup.WithContext(ctx)
			group.Go(func() error {
				err := searchAndReplacer.SearchAndReplace(
					pipeWriter,
					bufio.NewReader(fileReader.FileOpenRead(groupCtx, templateContentsEntry, 0)),
					replacements,
				)
				pipeWriter.CloseWithError(err)
				return err
			})
			group.Go(func() error {
				var err error
				outputFileContents, err = model_filesystem.CreateFileMerkleTree(
					groupCtx,
					fileCreationParameters,
					fileCreationParameters.NewChunkingReader(pipeReader),
					model_filesystem.NewSimpleFileMerkleTreeCapturer(e),
				)
				pipeReader.CloseWithError(err)
				return err
			})
			if err := group.Wait(); err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			outputDirectoryPath, err := getPackageOutputDirectoryPath(model_core.Nested(variant, variant.Message.GetConfigurationReference()), fileLabel.GetCanonicalPackage(), key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			// Place the output file in a directory structure.
			var createdDirectory model_filesystem.CreatedDirectory[TMetadata]
			group, groupCtx = errgroup.WithContext(ctx)
			group.Go(func() error {
				return model_filesystem.CreateDirectoryMerkleTree(
					groupCtx,
					semaphore.NewWeighted(1),
					group,
					directoryCreationParameters,
					&singleFileDirectory[TMetadata, TMetadata]{
						components:   append(outputDirectoryPath, fileLabel.GetTargetName().ToComponentPath()...),
						isExecutable: source.GetExpandTemplate().GetIsExecutable(),
						file:         model_filesystem.NewSimpleCapturableFile(outputFileContents),
					},
					model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
					&createdDirectory,
				)
			})
			if err := group.Wait(); err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			patcher := model_core.NewReferencePatcher[TMetadata]()
			value := &model_analysis_pb.FileRoot_ValueBuilder{}
			model_filesystem.SetCreatedDirectoryEntries(&createdDirectory, patcher, value.SetRootDirectory)
			return model_core.NewPatchedMessage(value, patcher), nil
		case model_analysis_pb.TargetOutputDefinition_Compose_case:
			compose := source.GetCompose()
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			fileCreationParameters, gotFileCreationParameters := e.GetFileCreationParametersObject(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
			fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
			missingDependencies := !gotDirectoryCreationParameters || !gotFileCreationParameters || !gotFileReader

			// Look up the segment list and the source files.
			// Only the contents of the segment list are read.
			// The contents of the source files are merely
			// referenced.
			segmentsFileProperties, err := getStarlarkFileProperties(ctx, e, model_core.Nested(output, compose.GetSegments()))
			if err != nil {
				if !errors.Is(err, evaluation.ErrMissingDependency) {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to obtain file properties of segment list: %w", err)
				}
				missingDependencies = true
			}
			uniqueSources, err := getComposedFileSources(ctx, e, model_core.Nested(output, compose.GetUniqueSources()))
			if err != nil {
				if !errors.Is(err, evaluation.ErrMissingDependency) {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to obtain file properties of sources: %w", err)
				}
				missingDependencies = true
			}
			if missingDependencies {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}

			sourceIndices := compose.GetSourceIndices()
			sources := make([]model_core.Message[model_filesystem_pb.FileContentsView, TReference], 0, sourceIndices.Len())
			for i, index := range sourceIndices.All() {
				if int(index) >= len(uniqueSources) {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("index of source %d is out of range", i)
				}
				sources = append(sources, uniqueSources[index])
			}

			segmentsContentsEntry, err := model_filesystem.NewFileContentsEntry(model_core.Nested(segmentsFileProperties, segmentsFileProperties.Message.GetContents()))
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("invalid contents of segment list: %w", err)
			}
			// Segment lists of large executables are hundreds
			// of megabytes in size. Fetch them from storage
			// with read-ahead, as reading one chunk at a time
			// is slower than creating the Merkle tree.
			segmentsReader := model_filesystem.NewReadAheadReader(
				ctx,
				fileReader.FileOpenReadAt(ctx, segmentsContentsEntry),
				segmentsContentsEntry.GetEndBytes(),
				composedFileSegmentsReadAheadBlockSizeBytes,
				composedFileSegmentsReadAheadConcurrency,
			)
			defer segmentsReader.Close()
			segments, err := model_filesystem.NewSegmentListReader(segmentsReader)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			outputFileContents, err := model_filesystem.CreateComposedFileMerkleTree(
				ctx,
				fileCreationParameters,
				segments,
				model_core.Nested(segmentsFileProperties, segmentsFileProperties.Message.GetContents()),
				sources,
				composedFileMerkleTreeCapturer[TReference, TMetadata]{
					FileMerkleTreeCapturer: model_filesystem.NewSimpleFileMerkleTreeCapturer(e),
					ExistingObjectCapturer: e,
				},
			)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to compose output file: %w", err)
			}

			outputDirectoryPath, err := getPackageOutputDirectoryPath(model_core.Nested(variant, variant.Message.GetConfigurationReference()), fileLabel.GetCanonicalPackage(), key.Message.GetDirectoryLayout())
			if err != nil {
				outputFileContents.Discard()
				return PatchedFileRootValue[TMetadata]{}, err
			}

			// Place the output file in a directory structure.
			var createdDirectory model_filesystem.CreatedDirectory[TMetadata]
			group, groupCtx := errgroup.WithContext(ctx)
			group.Go(func() error {
				return model_filesystem.CreateDirectoryMerkleTree(
					groupCtx,
					semaphore.NewWeighted(1),
					group,
					directoryCreationParameters,
					&singleFileDirectory[TMetadata, TMetadata]{
						components:   append(outputDirectoryPath, fileLabel.GetTargetName().ToComponentPath()...),
						isExecutable: compose.GetIsExecutable(),
						file:         model_filesystem.NewSimpleCapturableFile(outputFileContents),
					},
					model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
					&createdDirectory,
				)
			})
			if err := group.Wait(); err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			patcher := model_core.NewReferencePatcher[TMetadata]()
			value := &model_analysis_pb.FileRoot_ValueBuilder{}
			model_filesystem.SetCreatedDirectoryEntries(&createdDirectory, patcher, value.SetRootDirectory)
			return model_core.NewPatchedMessage(value, patcher), nil
		case model_analysis_pb.TargetOutputDefinition_StaticPackageDirectory_case:
			// Output file was already computed during configuration.
			// For example by calling ctx.actions.write() or
			// ctx.actions.symlink(target_path=...).
			//
			// Wrap the package directory to make it an input root.
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			if !gotDirectoryCreationParameters {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}

			outputDirectoryPath, err := getPackageOutputDirectoryPath(model_core.Nested(variant, variant.Message.GetConfigurationReference()), fileLabel.GetCanonicalPackage(), key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			staticDirectory, err := model_filesystem.NewCreatedDirectoryFromView(model_core.Nested(output, source.GetStaticPackageDirectory().GetElements()), e)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			var createdDirectory model_filesystem.CreatedDirectory[TMetadata]
			group, groupCtx := errgroup.WithContext(ctx)
			group.Go(func() error {
				return model_filesystem.CreateDirectoryMerkleTree(
					groupCtx,
					semaphore.NewWeighted(1),
					group,
					directoryCreationParameters,
					&pathPrependingDirectory[TMetadata, TMetadata]{
						components: outputDirectoryPath,
						directory:  staticDirectory,
					},
					model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
					&createdDirectory,
				)
			})
			if err := group.Wait(); err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			patcher := model_core.NewReferencePatcher[TMetadata]()
			value := &model_analysis_pb.FileRoot_ValueBuilder{}
			model_filesystem.SetCreatedDirectoryEntries(&createdDirectory, patcher, value.SetRootDirectory)
			return model_core.NewPatchedMessage(value, patcher), nil
		case model_analysis_pb.TargetOutputDefinition_Symlink_case:
			// Symlink to another file. Obtain the root of
			// the target and add a symlink to it.
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
			if !gotDirectoryCreationParameters || !gotDirectoryReaders {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}
			symlinkTargetFile := model_core.Nested(output, source.GetSymlink().GetTarget())
			targetRootDirectory, err := getFileRootDirectory(ctx, e, directoryReaders.DirectoryEntries, symlinkTargetFile, key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			symlinkPath, err := fileGetPathInDirectoryLayout(f, key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			// Validate the type and properties of the target file.
			targetPath, err := fileGetPathInDirectoryLayout(symlinkTargetFile, key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			targetFileProperties, targetIsFile, err := targetRootDirectory.resolveFile(ctx, directoryReaders.DirectoryEntries)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			switch o.GetType() {
			case model_starlark_pb.File_Owner_FILE:
				if !targetIsFile {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("path %#v resolves to a directory, while a file was expected", targetPath.GetUNIXString())
				}
				if source.GetSymlink().GetIsExecutable() && !targetFileProperties.Message.GetIsExecutable() {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("file at path %#v is not executable, even though it should be", targetPath.GetUNIXString())
				}
			case model_starlark_pb.File_Owner_DIRECTORY:
				if targetIsFile {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("path %#v resolves to a file, while a directory was expected", targetPath.GetUNIXString())
				}
			default:
				return PatchedFileRootValue[TMetadata]{}, errors.New("unknown file type")
			}

			// Return a file root containing both the target
			// and the symlink.
			var rootDirectory model_filesystem.MergedDirectory[TReference]
			targetRootDirectory.mergeInto(&rootDirectory)
			symlinkDirectoryPath := symlinkPath[:len(symlinkPath)-1]
			symlinkDirectory := &rootDirectory
			for _, component := range symlinkDirectoryPath {
				symlinkDirectory = symlinkDirectory.GetOrCreateDirectory(component)
			}

			// Make the target of the symlink relative to
			// the directory in which it is contained.
			if err := symlinkDirectory.AddSymlink(
				symlinkPath[len(symlinkPath)-1],
				targetPath.RelativeToReversible(symlinkDirectoryPath),
			); err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to create symlink at %#v: %w", symlinkPath.GetUNIXString(), err)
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
				return PatchedFileRootValue[TMetadata]{}, err
			}
			patcher := model_core.NewReferencePatcher[TMetadata]()
			value := &model_analysis_pb.FileRoot_ValueBuilder{}
			model_filesystem.SetCreatedDirectoryEntries(&createdRootDirectory, patcher, value.SetRootDirectory)
			return model_core.NewPatchedMessage(value, patcher), nil
		default:
			return PatchedFileRootValue[TMetadata]{}, errors.New("unknown output source type")
		}
	}

	// Source files are not processed by FileRoot, as their file
	// roots can be obtained from SourceTree directly.
	return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("file %#v is a source file, which should be obtained through SourceTree", fileLabel.String())
}

func createFileRootFromChangeTrackingDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	e FileRootEnvironment[TReference, TMetadata],
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	directoryCreationParameters *model_filesystem.DirectoryCreationParameters,
	rootDirectory *changeTrackingDirectory[TReference, TMetadata],
) (PatchedFileRootValue[TMetadata], error) {
	group, groupCtx := errgroup.WithContext(ctx)
	var createdRootDirectory model_filesystem.CreatedDirectory[TMetadata]
	group.Go(func() error {
		return model_filesystem.CreateDirectoryMerkleTree[TMetadata, TMetadata](
			groupCtx,
			semaphore.NewWeighted(1),
			group,
			directoryCreationParameters,
			&capturableChangeTrackingDirectory[TReference, TMetadata]{
				options: &capturableChangeTrackingDirectoryOptions[TReference, TMetadata]{
					context:                ctx,
					directoryEntriesReader: directoryEntriesReader,
					objectCapturer:         e,
				},
				directory: rootDirectory,
			},
			model_filesystem.NewSimpleDirectoryMerkleTreeCapturer[TMetadata](e),
			&createdRootDirectory,
		)
	})
	if err := group.Wait(); err != nil {
		return PatchedFileRootValue[TMetadata]{}, err
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	value := &model_analysis_pb.FileRoot_ValueBuilder{}
	model_filesystem.SetCreatedDirectoryEntries(&createdRootDirectory, patcher, value.SetRootDirectory)
	return model_core.NewPatchedMessage(value, patcher), nil
}

type pathPrependingDirectory[TDirectory, TFile model_core.ReferenceMetadata] struct {
	components path.ComponentPath
	directory  *model_filesystem.CreatedDirectory[TDirectory]
}

func (pathPrependingDirectory[TDirectory, TFile]) Close() error {
	return nil
}

func (d *pathPrependingDirectory[TDirectory, TFile]) ReadDir() ([]filesystem.FileInfo, error) {
	return []filesystem.FileInfo{
		filesystem.NewFileInfo(d.components[0], filesystem.FileTypeDirectory, false),
	}, nil
}

func (pathPrependingDirectory[TDirectory, TFile]) Readlink(name path.Component) (path.Parser, error) {
	panic("path prepending directory never contains symlinks")
}

func (d *pathPrependingDirectory[TDirectory, TFile]) EnterCapturableDirectory(name path.Component) (*model_filesystem.CreatedDirectory[TDirectory], model_filesystem.CapturableDirectory[TDirectory, TFile], error) {
	if len(d.components) > 1 {
		return nil, &pathPrependingDirectory[TDirectory, TFile]{
			components: d.components[1:],
			directory:  d.directory,
		}, nil
	}
	return d.directory, nil, nil
}

func (pathPrependingDirectory[TDirectory, TFile]) OpenForFileMerkleTreeCreation(name path.Component) (model_filesystem.CapturableFile[TFile], error) {
	panic("path prepending directory never contains regular files")
}

// FileRootEnvironmentForTesting is used to generate mocks for unit
// testing BaseComputer.
type FileRootEnvironmentForTesting FileRootEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

// composedFileMerkleTreeCapturer is used by ComputeFileRootValue() to
// capture the objects that are created by
// model_filesystem.CreateComposedFileMerkleTree(), and to reference the
// objects of the source files.
type composedFileMerkleTreeCapturer[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	model_filesystem.FileMerkleTreeCapturer[TMetadata]
	model_core.ExistingObjectCapturer[TReference, TMetadata]
}

type getComposedFileSourcesEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	getStarlarkFilePropertiesEnvironment[TReference, TMetadata]
	FilesRootValueGetter[TReference, TMetadata]
	StarlarkValueEncodersObjectGetter[TReference, TMetadata]
}

// getComposedFileSources returns the contents of the source files of a
// file created using ctx.actions.compose(). The root directories of the
// files are obtained by requesting FilesRoot for each of the parent
// nodes in the list, so that the output file does not depend on the
// FileRoot of each source file directly. Composed files may have
// thousands of source files, and having that many direct dependencies
// makes it expensive to store the evaluation of the output file.
func getComposedFileSources[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ctx context.Context, e getComposedFileSourcesEnvironment[TReference, TMetadata], uniqueSources model_core.Message[protorecord.RepeatedMessage[model_starlark_pb.ValueListView], TReference]) ([]model_core.Message[model_filesystem_pb.FileContentsView, TReference], error) {
	valueReaders, gotValueReaders := getStarlarkValueReaders(e)
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	missingDependencies := !gotValueReaders || !gotDirectoryReaders

	// Request the root directories of all files.
	rootDirectories := make([]model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference], uniqueSources.Message.Len())
	leafFileProperties := make([]model_core.Message[model_filesystem_pb.FilePropertiesView, TReference], uniqueSources.Message.Len())
	for i, element := range uniqueSources.Message.All() {
		switch element.WhichLevel() {
		case model_core_btree_pb.Node_Parent_case:
			patchedReference := model_core.Patch(e, model_core.Nested(uniqueSources, element.GetParent().GetReference()))
			filesRoot := e.GetFilesRootValue(
				model_core.NewPatchedMessage(
					(&model_analysis_pb.FilesRoot_KeyBuilder{}).
						SetListReference(patchedReference.Message).
						SetDirectoryLayout(model_analysis_pb.DirectoryLayout_INPUT_ROOT),
					patchedReference.Patcher,
				),
			)
			if !filesRoot.IsSet() {
				missingDependencies = true
				continue
			}
			rootDirectories[i] = model_core.Nested(filesRoot, filesRoot.Message.GetRootDirectory())
		case model_core_btree_pb.Node_Leaf_case:
			leaf := element.GetLeaf()
			if leaf.WhichKind() != model_starlark_pb.Value_File_case {
				return nil, fmt.Errorf("element at index %d is not a file", i)
			}
			fileProperties, err := getStarlarkFileProperties(ctx, e, model_core.Nested(uniqueSources, leaf.GetFile()))
			if err != nil {
				if errors.Is(err, evaluation.ErrMissingDependency) {
					missingDependencies = true
					continue
				}
				return nil, fmt.Errorf("element at index %d: %w", i, err)
			}
			leafFileProperties[i] = fileProperties
		default:
			return nil, errors.New("invalid list level type")
		}
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}

	// Look up the files in the root directories.
	var sources []model_core.Message[model_filesystem_pb.FileContentsView, TReference]
	for i, element := range uniqueSources.Message.All() {
		if element.WhichLevel() == model_core_btree_pb.Node_Leaf_case {
			sources = append(sources, model_core.Nested(leafFileProperties[i], leafFileProperties[i].Message.GetContents()))
			continue
		}

		children, err := model_parser.DereferenceList(
			ctx,
			valueReaders.ListView,
			model_core.Nested(uniqueSources, element.GetParent().GetReference()),
			/* requireNonEmpty = */ true,
		)
		if err != nil {
			return nil, err
		}
		var errIter error
		for leaf := range btree.AllLeaves(ctx, valueReaders.ListView, children, &errIter) {
			if leaf.Message.WhichKind() != model_starlark_pb.Value_File_case {
				return nil, fmt.Errorf("element at index %d is not a file", len(sources))
			}
			filePath, err := fileGetPathInDirectoryLayout(model_core.Nested(leaf, leaf.Message.GetFile()), model_analysis_pb.DirectoryLayout_INPUT_ROOT)
			if err != nil {
				return nil, fmt.Errorf("file at index %d: %w", len(sources), err)
			}
			d := fileRootDirectory[TReference]{contents: rootDirectories[i], filePath: filePath}
			fileProperties, isFile, err := d.resolveFile(ctx, directoryReaders.DirectoryEntries)
			if err != nil {
				return nil, fmt.Errorf("file at index %d: %w", len(sources), err)
			}
			if !isFile {
				return nil, fmt.Errorf("file at index %d: path %#v resolves to a directory, while a file was expected", len(sources), filePath.GetUNIXString())
			}
			sources = append(sources, model_core.Nested(fileProperties, fileProperties.Message.GetContents()))
		}
		if errIter != nil {
			return nil, errIter
		}
	}
	return sources, nil
}
