package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/dotbazel"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

// filesInPackageDirectory is an in-memory directory hierarchy that is
// constructed by ComputeFilesInPackageValue(). It contains the subset
// of the SourceTree of a package that glob() may access. It implements
// CapturableDirectory, so that it can be converted to a Merkle tree.
// The contents of all files are stripped.
type filesInPackageDirectory[TMetadata model_core.ReferenceMetadata] struct {
	directories map[path.Component]*filesInPackageDirectory[TMetadata]
	files       map[path.Component]bool
	symlinks    map[path.Component]string

	// Whether the contents of the directory have been copied. If
	// not set, the directory only contains the entries that are
	// needed to resolve symbolic links.
	copied bool
}

func (d *filesInPackageDirectory[TMetadata]) getOrCreateDirectory(name path.Component) *filesInPackageDirectory[TMetadata] {
	if dChild, ok := d.directories[name]; ok {
		return dChild
	}
	if d.directories == nil {
		d.directories = map[path.Component]*filesInPackageDirectory[TMetadata]{}
	}
	dChild := &filesInPackageDirectory[TMetadata]{}
	d.directories[name] = dChild
	return dChild
}

func (d *filesInPackageDirectory[TMetadata]) setFile(name path.Component, isExecutable bool) {
	if d.files == nil {
		d.files = map[path.Component]bool{}
	}
	d.files[name] = isExecutable
}

func (d *filesInPackageDirectory[TMetadata]) setSymlink(name path.Component, target string) {
	if d.symlinks == nil {
		d.symlinks = map[path.Component]string{}
	}
	d.symlinks[name] = target
}

func (filesInPackageDirectory[TMetadata]) Close() error {
	return nil
}

func (d *filesInPackageDirectory[TMetadata]) ReadDir() ([]filesystem.FileInfo, error) {
	fileInfos := make([]filesystem.FileInfo, 0, len(d.directories)+len(d.files)+len(d.symlinks))
	for name := range d.directories {
		fileInfos = append(fileInfos, filesystem.NewFileInfo(name, filesystem.FileTypeDirectory, false))
	}
	for name, isExecutable := range d.files {
		fileInfos = append(fileInfos, filesystem.NewFileInfo(name, filesystem.FileTypeRegularFile, isExecutable))
	}
	for name := range d.symlinks {
		fileInfos = append(fileInfos, filesystem.NewFileInfo(name, filesystem.FileTypeSymlink, false))
	}
	return fileInfos, nil
}

func (d *filesInPackageDirectory[TMetadata]) Readlink(name path.Component) (path.Parser, error) {
	target, ok := d.symlinks[name]
	if !ok {
		panic("attempted to read a symbolic link that was not reported by ReadDir()")
	}
	return path.UNIXFormat.NewParser(target), nil
}

func (d *filesInPackageDirectory[TMetadata]) EnterCapturableDirectory(name path.Component) (*model_filesystem.CreatedDirectory[TMetadata], model_filesystem.CapturableDirectory[TMetadata, TMetadata], error) {
	dChild, ok := d.directories[name]
	if !ok {
		panic("attempted to enter a directory that was not reported by ReadDir()")
	}
	return nil, dChild, nil
}

func (filesInPackageDirectory[TMetadata]) OpenForFileMerkleTreeCreation(name path.Component) (model_filesystem.CapturableFile[TMetadata], error) {
	return emptyCapturableFile[TMetadata]{}, nil
}

type emptyCapturableFile[TMetadata model_core.ReferenceMetadata] struct{}

func (emptyCapturableFile[TMetadata]) CreateFileMerkleTree(ctx context.Context) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error) {
	return model_core.NewSimplePatchedMessage[TMetadata](protorecord.Built[model_filesystem_pb.FileContentsView]{}), nil
}
func (emptyCapturableFile[TMetadata]) Discard() {}

// filesInPackageStackEntry is an entry in the stack of directories
// maintained by filesInPackageCopier, pairing a directory in the
// SourceTree with the directory in the hierarchy that is being
// constructed.
type filesInPackageStackEntry[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	source model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]
	target *filesInPackageDirectory[TMetadata]
}

// filesInPackageCopier copies the parts of a SourceTree that glob()
// may access into a filesInPackageDirectory.
type filesInPackageCopier[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	context                context.Context
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]]
}

// copyDirectory copies the contents of a directory into the target
// hierarchy. If the directory is a package other than the one for
// which FilesInPackage is computed, only its BUILD files are copied.
// This is sufficient for glob() to determine that it should not
// descend into it.
func (c *filesInPackageCopier[TReference, TMetadata]) copyDirectory(stack util.NonEmptyStack[filesInPackageStackEntry[TReference, TMetadata]], isPackageDirectory bool) error {
	d := stack.Peek()
	if d.target.copied {
		return nil
	}
	d.target.copied = true

	if !isPackageDirectory {
		isPackage, err := directoryIsPackage(c.context, c.directoryEntriesReader, d.source)
		if err != nil {
			return err
		}
		if isPackage {
			for _, name := range dotbazel.BuildComponents {
				node, _, err := model_filesystem.DirectoryLookupNode(c.context, c.directoryEntriesReader, d.source, name)
				if err != nil {
					return err
				}
				if file := node.Message.GetFile(); file.IsSet() {
					d.target.setFile(name, file.GetIsExecutable())
				}
			}
			return nil
		}
	}

	var errIter error
	directoryIndex := uint64(0)
	for node := range model_filesystem.DirectoryAllNodes(c.context, c.directoryEntriesReader, d.source, &errIter) {
		name, ok := path.NewComponent(node.Message.GetName())
		if !ok {
			return fmt.Errorf("invalid name for node %#v", node.Message.GetName())
		}
		switch node.Message.WhichKind() {
		case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
			childDirectory, err := model_filesystem.DirectoryGetChild(c.context, c.directoryEntriesReader, d.source, directoryIndex)
			if err != nil {
				return err
			}
			directoryIndex++
			stack.Push(filesInPackageStackEntry[TReference, TMetadata]{
				source: childDirectory,
				target: d.target.getOrCreateDirectory(name),
			})
			err = c.copyDirectory(stack, false)
			stack.PopSingle()
			if err != nil {
				return err
			}
		case model_filesystem_pb.DirectoryLeaf_Node_File_case:
			d.target.setFile(name, node.Message.GetFile().GetIsExecutable())
		case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
			// Copy the symbolic link, and whatever it points
			// to. Symbolic links that cannot be resolved are
			// left dangling. glob() reports an error if it
			// needs to follow them.
			target := node.Message.GetSymlink().GetTarget()
			d.target.setSymlink(name, target)
			r := filesInPackageResolver[TReference, TMetadata]{
				copier: c,
				stack:  stack.Copy(),
			}
			if err := path.Resolve(
				path.UNIXFormat.NewParser(target),
				path.NewLoopDetectingScopeWalker(path.NewRelativeScopeWalker(&r)),
			); err != nil {
				if isDanglingSymlinkError(err) {
					continue
				}
				return err
			}
			if !r.gotFile {
				if err := c.copyDirectory(r.stack, false); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("node %#v has an unknown type", node.Message.GetName())
		}
	}
	return errIter
}

// filesInPackageResolver is an implementation of path.ComponentWalker
// that resolves paths within a SourceTree, while copying all
// directories and symbolic links that are traversed into the target
// hierarchy.
type filesInPackageResolver[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	copier  *filesInPackageCopier[TReference, TMetadata]
	stack   util.NonEmptyStack[filesInPackageStackEntry[TReference, TMetadata]]
	gotFile bool
}

func (r *filesInPackageResolver[TReference, TMetadata]) onComponent(name path.Component, isTerminal bool) (*path.GotSymlink, error) {
	c := r.copier
	d := r.stack.Peek()
	node, directoryIndex, err := model_filesystem.DirectoryLookupNode(c.context, c.directoryEntriesReader, d.source, name)
	if err != nil {
		return nil, err
	}
	if !node.IsSet() {
		return nil, errChangeTrackingDirectorySymlinkFollowingResolverFileNotFound
	}
	switch node.Message.WhichKind() {
	case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
		childDirectory, err := model_filesystem.DirectoryGetChild(c.context, c.directoryEntriesReader, d.source, directoryIndex)
		if err != nil {
			return nil, err
		}
		r.stack.Push(filesInPackageStackEntry[TReference, TMetadata]{
			source: childDirectory,
			target: d.target.getOrCreateDirectory(name),
		})
		return nil, nil
	case model_filesystem_pb.DirectoryLeaf_Node_File_case:
		d.target.setFile(name, node.Message.GetFile().GetIsExecutable())
		if !isTerminal {
			return nil, errChangeTrackingDirectorySymlinkFollowingResolverNotADirectory
		}
		r.gotFile = true
		return nil, nil
	case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
		target := node.Message.GetSymlink().GetTarget()
		d.target.setSymlink(name, target)
		return &path.GotSymlink{
			Parent: path.NewRelativeScopeWalker(r),
			Target: path.UNIXFormat.NewParser(target),
		}, nil
	default:
		return nil, fmt.Errorf("node %#v has an unknown type", node.Message.GetName())
	}
}

func (r *filesInPackageResolver[TReference, TMetadata]) OnDirectory(name path.Component) (path.GotDirectoryOrSymlink, error) {
	gotSymlink, err := r.onComponent(name, false)
	if err != nil {
		return nil, err
	}
	if gotSymlink != nil {
		return *gotSymlink, nil
	}
	return path.GotDirectory{
		Child:        r,
		IsReversible: true,
	}, nil
}

func (r *filesInPackageResolver[TReference, TMetadata]) OnTerminal(name path.Component) (*path.GotSymlink, error) {
	return r.onComponent(name, true)
}

func (r *filesInPackageResolver[TReference, TMetadata]) OnUp() (path.ComponentWalker, error) {
	if _, ok := r.stack.PopSingle(); !ok {
		return nil, errChangeTrackingDirectorySymlinkFollowingResolverAboveRootDirectory
	}
	return r, nil
}

func (*baseComputer[TReference, TMetadata]) ComputeFilesInPackageValue(ctx context.Context, key model_analysis_pb.FilesInPackage_KeyView, e FilesInPackageEnvironment[TReference, TMetadata]) (PatchedFilesInPackageValue[TMetadata], error) {
	canonicalPackage, err := label.NewCanonicalPackage(key.GetPackage())
	if err != nil {
		return PatchedFilesInPackageValue[TMetadata]{}, fmt.Errorf("invalid package: %w", err)
	}
	packagePath := canonicalPackage.GetExternalRelativePath()

	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	sourceTree := e.GetSourceTreeValue((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(packagePath))
	if !gotDirectoryCreationParameters || !gotDirectoryReaders || !sourceTree.IsSet() {
		return PatchedFilesInPackageValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Resolve the package directory within the SourceTree, and copy
	// everything that is reachable from it.
	copier := filesInPackageCopier[TReference, TMetadata]{
		context:                ctx,
		directoryEntriesReader: directoryReaders.DirectoryEntries,
	}
	var rootDirectory filesInPackageDirectory[TMetadata]
	r := filesInPackageResolver[TReference, TMetadata]{
		copier: &copier,
		stack: util.NewNonEmptyStack(filesInPackageStackEntry[TReference, TMetadata]{
			source: model_core.Nested(sourceTree, sourceTree.Message.GetRootDirectory()),
			target: &rootDirectory,
		}),
	}
	if err := path.Resolve(
		path.UNIXFormat.NewParser(packagePath),
		path.NewLoopDetectingScopeWalker(path.NewRelativeScopeWalker(&r)),
	); err != nil {
		if isDanglingSymlinkError(err) {
			return PatchedFilesInPackageValue[TMetadata]{}, errors.New("package directory does not exist")
		}
		return PatchedFilesInPackageValue[TMetadata]{}, fmt.Errorf("failed to resolve package directory: %w", err)
	}
	if r.gotFile {
		return PatchedFilesInPackageValue[TMetadata]{}, errors.New("package directory does not exist")
	}
	if err := copier.copyDirectory(r.stack, true); err != nil {
		return PatchedFilesInPackageValue[TMetadata]{}, err
	}

	var createdRootDirectory model_filesystem.CreatedDirectory[TMetadata]
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		return model_filesystem.CreateDirectoryMerkleTree[TMetadata, TMetadata](
			groupCtx,
			semaphore.NewWeighted(1),
			group,
			directoryCreationParameters,
			&rootDirectory,
			model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
			&createdRootDirectory,
		)
	})
	if err := group.Wait(); err != nil {
		return PatchedFilesInPackageValue[TMetadata]{}, err
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	value := &model_analysis_pb.FilesInPackage_ValueBuilder{}
	model_filesystem.SetCreatedDirectoryEntries(&createdRootDirectory, patcher, value.SetRootDirectory)
	return model_core.NewPatchedMessage(value, patcher), nil
}

// FilesInPackageEnvironmentForTesting is used to generate mocks for
// testing ComputeFilesInPackageValue().
type FilesInPackageEnvironmentForTesting FilesInPackageEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
