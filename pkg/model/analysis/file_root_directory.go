package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// fileRootDirectory is a directory hierarchy containing a single file,
// together with everything that is needed to resolve it. It is
// returned by getFileRootDirectory().
type fileRootDirectory[TReference object.BasicReference] struct {
	// Pathname components of the directory at which the contents
	// need to be placed, relative to the root directory of the
	// input root or runfiles directory.
	prefix []path.Component

	// The contents of the directory at which the file is placed.
	contents model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]

	// The path of the file, relative to the contents.
	filePath string
}

// mergeInto merges the directory hierarchy containing the file into a
// MergedDirectory.
func (d *fileRootDirectory[TReference]) mergeInto(out *model_filesystem.MergedDirectory[TReference]) {
	for _, component := range d.prefix {
		out = out.GetOrCreateDirectory(component)
	}
	out.MergeDirectoryContents(d.contents)
}

// resolveFile resolves the path of the file within the directory
// hierarchy, following any symbolic links. Upon success, a
// DirectoryComponentWalker is returned that refers to the file.
func (d *fileRootDirectory[TReference]) resolveFile(
	ctx context.Context,
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
) (*model_filesystem.DirectoryComponentWalker[TReference], error) {
	componentWalker := model_filesystem.NewDirectoryComponentWalker[TReference](
		ctx,
		directoryEntriesReader,
		func() (path.ComponentWalker, error) {
			return nil, errors.New("path escapes the root directory")
		},
		model_core.Message[model_filesystem_pb.DirectoryReferenceView, TReference]{},
		[]model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]{d.contents},
	)
	if err := path.Resolve(
		path.UNIXFormat.NewParser(d.filePath),
		path.NewLoopDetectingScopeWalker(path.NewRelativeScopeWalker(componentWalker)),
	); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", d.filePath, err)
	}
	return componentWalker, nil
}

// getFileRootDirectoryEnvironment contains the functions that
// getFileRootDirectory() depends on.
type getFileRootDirectoryEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ExistingObjectCapturer[TReference, TMetadata]

	FileRootValueGetter[TReference, TMetadata]
	SourceTreeValueGetter[TReference]
}

// getFileRootDirectory obtains a directory hierarchy containing a
// single file, using the provided directory layout. For output files
// (i.e., files that have an owner), it is obtained through FileRoot.
// For source files, it is obtained through SourceTree. Source files
// that cannot be resolved cause an error to be returned.
func getFileRootDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	e getFileRootDirectoryEnvironment[TReference, TMetadata],
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	file model_core.Message[model_starlark_pb.FileView, TReference],
	directoryLayout model_analysis_pb.DirectoryLayout,
) (fileRootDirectory[TReference], error) {
	if !file.Message.IsSet() {
		return fileRootDirectory[TReference]{}, errors.New("file not set")
	}

	if file.Message.GetOwner().IsSet() {
		// Output file.
		filePath, err := fileGetPathInDirectoryLayout(file, directoryLayout)
		if err != nil {
			return fileRootDirectory[TReference]{}, err
		}
		patchedFile := model_core.Patch(e, file)
		fileRoot := e.GetFileRootValue(
			model_core.NewPatchedMessage(
				(&model_analysis_pb.FileRoot_KeyBuilder{}).
					SetFile(patchedFile.Message).
					SetDirectoryLayout(directoryLayout),
				patchedFile.Patcher,
			),
		)
		if !fileRoot.IsSet() {
			return fileRootDirectory[TReference]{}, evaluation.ErrMissingDependency
		}
		return fileRootDirectory[TReference]{
			contents: model_core.Nested(fileRoot, fileRoot.Message.GetRootDirectory()),
			filePath: filePath,
		}, nil
	}

	// Source file. The root directory of SourceTree contains repos
	// as siblings. In input roots these are placed under "external".
	var prefix []path.Component
	switch directoryLayout {
	case model_analysis_pb.DirectoryLayout_INPUT_ROOT:
		prefix = []path.Component{model_starlark.ComponentExternal}
	case model_analysis_pb.DirectoryLayout_RUNFILES:
	default:
		return fileRootDirectory[TReference]{}, errors.New("unknown directory layout")
	}
	fileLabel, err := label.NewCanonicalLabel(file.Message.GetLabel())
	if err != nil {
		return fileRootDirectory[TReference]{}, fmt.Errorf("invalid file label: %w", err)
	}
	filePath := fileLabel.GetExternalRelativePath()
	sourceTree := e.GetSourceTreeValue((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(filePath))
	if !sourceTree.IsSet() {
		return fileRootDirectory[TReference]{}, evaluation.ErrMissingDependency
	}
	d := fileRootDirectory[TReference]{
		prefix:   prefix,
		contents: model_core.Nested(sourceTree, sourceTree.Message.GetRootDirectory()),
		filePath: filePath,
	}

	// SourceTree yields an empty directory for source files that
	// don't exist. Ensure that the source file can be resolved, so
	// that missing source files are reported early.
	if _, err := d.resolveFile(ctx, directoryEntriesReader); err != nil {
		return fileRootDirectory[TReference]{}, fmt.Errorf("source file %#v: %w", fileLabel.String(), err)
	}
	return d, nil
}
