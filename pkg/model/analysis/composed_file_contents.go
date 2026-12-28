package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"
)

const (
	// The size of the blocks in which segment lists of composed
	// files are fetched from storage, and how many are fetched
	// ahead of the one being parsed.
	composedFileSegmentsReadAheadBlockSizeBytes = 1 << 21
	composedFileSegmentsReadAheadConcurrency    = 16
)

func (*baseComputer[TReference, TMetadata]) ComputeComposedFileContentsValue(ctx context.Context, key model_core.Message[model_analysis_pb.ComposedFileContents_KeyView, TReference], e ComposedFileContentsEnvironment[TReference, TMetadata]) (PatchedComposedFileContentsValue[TMetadata], error) {
	f := model_core.Nested(key, key.Message.GetFile())
	o := f.Message.GetOwner()
	if !o.IsSet() {
		return PatchedComposedFileContentsValue[TMetadata]{}, errors.New("file is not an output file")
	}
	fileLabel, err := label.NewCanonicalLabel(f.Message.GetLabel())
	if err != nil {
		return PatchedComposedFileContentsValue[TMetadata]{}, fmt.Errorf("invalid file label: %w", err)
	}
	targetName, err := label.NewTargetName(o.GetTargetName())
	if err != nil {
		return PatchedComposedFileContentsValue[TMetadata]{}, fmt.Errorf("invalid target name: %w", err)
	}

	patchedVariant := model_core.Patch(e, model_core.Nested(f, o.GetVariant()))
	output := e.GetTargetOutputValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.TargetOutput_KeyBuilder{}).
				SetLabel(fileLabel.GetCanonicalPackage().AppendTargetName(targetName).String()).
				SetVariant(patchedVariant.Message).
				SetPackageRelativePath(fileLabel.GetTargetName().String()),
			patchedVariant.Patcher,
		),
	)
	fileCreationParameters, gotFileCreationParameters := e.GetFileCreationParametersObject(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
	if !output.IsSet() || !gotFileCreationParameters || !gotFileReader {
		return PatchedComposedFileContentsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	definition := output.Message.GetDefinition()
	if definition.WhichSource() != model_analysis_pb.TargetOutputDefinition_Compose_case {
		return PatchedComposedFileContentsValue[TMetadata]{}, errors.New("file was not declared using ctx.actions.compose()")
	}
	compose := definition.GetCompose()

	// Look up the segment list and the source files. Only the
	// contents of the segment list are read. The contents of the
	// source files are merely referenced.
	missingDependencies := false
	segmentsFileProperties, err := getStarlarkFileProperties(ctx, e, model_core.Nested(output, compose.GetSegments()))
	if err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return PatchedComposedFileContentsValue[TMetadata]{}, fmt.Errorf("failed to obtain file properties of segment list: %w", err)
		}
		missingDependencies = true
	}
	uniqueSources, err := getComposedFileSources(ctx, e, model_core.Nested(output, compose.GetUniqueSources()))
	if err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return PatchedComposedFileContentsValue[TMetadata]{}, fmt.Errorf("failed to obtain file properties of sources: %w", err)
		}
		missingDependencies = true
	}
	if missingDependencies {
		return PatchedComposedFileContentsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	sourceIndices := compose.GetSourceIndices()
	sources := make([]model_core.Message[model_filesystem_pb.FileContentsView, TReference], 0, sourceIndices.Len())
	for i, index := range sourceIndices.All() {
		if int(index) >= len(uniqueSources) {
			return PatchedComposedFileContentsValue[TMetadata]{}, fmt.Errorf("index of source %d is out of range", i)
		}
		sources = append(sources, uniqueSources[index])
	}

	segmentsContents := model_core.Nested(segmentsFileProperties, segmentsFileProperties.Message.GetContents())
	segmentsContentsEntry, err := model_filesystem.NewFileContentsEntry(segmentsContents)
	if err != nil {
		return PatchedComposedFileContentsValue[TMetadata]{}, fmt.Errorf("invalid contents of segment list: %w", err)
	}
	// Segment lists of large executables are hundreds of megabytes
	// in size. Fetch them from storage with read-ahead, as reading
	// one chunk at a time is slower than creating the Merkle tree.
	segmentsReader := model_filesystem.NewReadAheadReader(
		ctx,
		func(ctx context.Context, p []byte, offsetBytes uint64) (int, error) {
			return fileReader.FileReadAt(ctx, segmentsContentsEntry, p, offsetBytes)
		},
		segmentsContentsEntry.GetEndBytes(),
		composedFileSegmentsReadAheadBlockSizeBytes,
		composedFileSegmentsReadAheadConcurrency,
	)
	defer segmentsReader.Close()
	outputFileContents, err := model_filesystem.CreateComposedFileMerkleTree(
		ctx,
		fileCreationParameters,
		segmentsReader,
		segmentsContentsEntry.GetEndBytes(),
		segmentsContents,
		sources,
		composedFileMerkleTreeCapturer[TReference, TMetadata]{
			FileMerkleTreeCapturer: model_filesystem.NewSimpleFileMerkleTreeCapturer(e),
			ExistingObjectCapturer: e,
		},
	)
	if err != nil {
		return PatchedComposedFileContentsValue[TMetadata]{}, fmt.Errorf("failed to compose output file: %w", err)
	}
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.ComposedFileContents_ValueBuilder{}).
			SetContents(outputFileContents.Message),
		outputFileContents.Patcher,
	), nil
}

// composedFileMerkleTreeCapturer is used by
// ComputeComposedFileContentsValue() to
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

// ComposedFileContentsEnvironmentForTesting is used to generate mocks
// for unit testing BaseComputer.
type ComposedFileContentsEnvironmentForTesting ComposedFileContentsEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
