package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	errSymlinkFollowingResolverFileNotFound       = errors.New("path does not exist")
	errSymlinkFollowingResolverNotADirectory      = errors.New("path resolves to a file, while a directory was expected")
	errSymlinkFollowingResolverAboveRootDirectory = errors.New("path resolves to a location above the root directory")
)

// isDanglingSymlinkError returns true if an error returned by
// symlinkFollowingResolver indicates that a path cannot be resolved,
// because it refers to a location that does not exist.
//
// Absolute symbolic link targets and symbolic link loops are reported
// by the path package using codes.InvalidArgument. These are also
// considered to be dangling.
func isDanglingSymlinkError(err error) bool {
	return errors.Is(err, errSymlinkFollowingResolverFileNotFound) ||
		errors.Is(err, errSymlinkFollowingResolverNotADirectory) ||
		errors.Is(err, errSymlinkFollowingResolverAboveRootDirectory) ||
		status.Code(err) == codes.InvalidArgument
}

// symlinkFollowingResolverNodeKind indicates the type of a node that
// is returned by symlinkFollowingResolverBackend.
type symlinkFollowingResolverNodeKind int

const (
	symlinkFollowingResolverNodeKindDirectory symlinkFollowingResolverNodeKind = iota
	symlinkFollowingResolverNodeKindFile
	symlinkFollowingResolverNodeKindSymlink
)

// symlinkFollowingResolverNode is a file, directory or symbolic link
// that is returned by symlinkFollowingResolverBackend. Depending on
// the kind of node, only one of the other fields is set.
type symlinkFollowingResolverNode[TDirectory, TFile any] struct {
	kind          symlinkFollowingResolverNodeKind
	directory     TDirectory
	file          TFile
	symlinkTarget path.Parser
}

// symlinkFollowingResolverBackend is used by symlinkFollowingResolver
// to look up nodes in directories. This allows symlinkFollowingResolver
// to resolve paths in different kinds of directory hierarchies.
//
// Implementations may also use this to observe which parts of a
// directory hierarchy are traversed, e.g. to copy them.
type symlinkFollowingResolverBackend[TDirectory, TFile any] interface {
	// lookupNode looks up a node in a directory. If no node with
	// the provided name exists, false is returned.
	lookupNode(directory TDirectory, name path.Component) (symlinkFollowingResolverNode[TDirectory, TFile], bool, error)
}

// symlinkFollowingResolver is an implementation of path.ComponentWalker
// that resolves paths within a directory hierarchy, following any
// symbolic links that are encountered along the way. Resolution is
// confined to the directory hierarchy: paths that resolve to locations
// above the root directory cause resolution to fail.
//
// Upon successful resolution, the resolver either refers to a file or
// a directory. The stack of directories that were traversed to reach
// this location is retained, so that resolution can be continued (e.g.,
// for resolving the targets of symbolic links contained in it).
type symlinkFollowingResolver[TDirectory, TFile any] struct {
	backend symlinkFollowingResolverBackend[TDirectory, TFile]
	stack   util.NonEmptyStack[TDirectory]
	file    TFile
	gotFile bool
}

var _ path.ComponentWalker = (*symlinkFollowingResolver[any, any])(nil)

// newSymlinkFollowingResolver creates a symlinkFollowingResolver that
// starts resolution in a given directory, which is also the root
// directory of the hierarchy.
func newSymlinkFollowingResolver[TDirectory, TFile any](backend symlinkFollowingResolverBackend[TDirectory, TFile], rootDirectory TDirectory) *symlinkFollowingResolver[TDirectory, TFile] {
	return &symlinkFollowingResolver[TDirectory, TFile]{
		backend: backend,
		stack:   util.NewNonEmptyStack(rootDirectory),
	}
}

// resolve a relative path, starting at the current directory. Absolute
// paths are rejected.
func (r *symlinkFollowingResolver[TDirectory, TFile]) resolve(p path.Parser) error {
	return path.Resolve(p, path.NewLoopDetectingScopeWalker(path.NewRelativeScopeWalker(r)))
}

// clone the resolver, so that resolution of another path may start in
// the current directory, without affecting the original resolver.
func (r *symlinkFollowingResolver[TDirectory, TFile]) clone() *symlinkFollowingResolver[TDirectory, TFile] {
	return &symlinkFollowingResolver[TDirectory, TFile]{
		backend: r.backend,
		stack:   r.stack.Copy(),
	}
}

// getCurrentDirectory returns the directory to which the resolved path
// refers. If the path refers to a file, the directory containing the
// file is returned.
func (r *symlinkFollowingResolver[TDirectory, TFile]) getCurrentDirectory() TDirectory {
	return r.stack.Peek()
}

// pushDirectory descends into a child of the current directory. This
// can be used to perform a manual traversal of the directory hierarchy.
func (r *symlinkFollowingResolver[TDirectory, TFile]) pushDirectory(d TDirectory) {
	r.stack.Push(d)
}

// popDirectory undoes a call to pushDirectory().
func (r *symlinkFollowingResolver[TDirectory, TFile]) popDirectory() {
	if _, ok := r.stack.PopSingle(); !ok {
		panic("attempted to pop the root directory")
	}
}

// getFile returns the file to which the resolved path refers. If the
// path refers to a directory, false is returned.
func (r *symlinkFollowingResolver[TDirectory, TFile]) getFile() (TFile, bool) {
	return r.file, r.gotFile
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) onComponent(name path.Component, isTerminal bool) (*path.GotSymlink, error) {
	node, ok, err := r.backend.lookupNode(r.stack.Peek(), name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errSymlinkFollowingResolverFileNotFound
	}
	switch node.kind {
	case symlinkFollowingResolverNodeKindDirectory:
		r.stack.Push(node.directory)
		return nil, nil
	case symlinkFollowingResolverNodeKindFile:
		if !isTerminal {
			return nil, errSymlinkFollowingResolverNotADirectory
		}
		r.file = node.file
		r.gotFile = true
		return nil, nil
	case symlinkFollowingResolverNodeKindSymlink:
		return &path.GotSymlink{
			Parent: path.NewRelativeScopeWalker(r),
			Target: node.symlinkTarget,
		}, nil
	default:
		panic("unknown node kind")
	}
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) OnDirectory(name path.Component) (path.GotDirectoryOrSymlink, error) {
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

func (r *symlinkFollowingResolver[TDirectory, TFile]) OnTerminal(name path.Component) (*path.GotSymlink, error) {
	return r.onComponent(name, true)
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) OnUp() (path.ComponentWalker, error) {
	if _, ok := r.stack.PopSingle(); !ok {
		return nil, errSymlinkFollowingResolverAboveRootDirectory
	}
	return r, nil
}

// storedDirectory is the contents of a directory that has been written
// to storage.
type storedDirectory[TReference any] = model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]

// storedFile contains the properties of a file that is contained in a
// directory that has been written to storage.
type storedFile[TReference any] = model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]

// lookupStoredDirectoryNode looks up a node in a directory that has
// been written to storage. If the node is a directory, its contents are
// returned as well.
func lookupStoredDirectoryNode[TReference any](
	ctx context.Context,
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	directory storedDirectory[TReference],
	name path.Component,
) (model_core.Message[model_filesystem_pb.DirectoryLeaf_NodeView, TReference], storedDirectory[TReference], error) {
	node, directoryIndex, err := model_filesystem.DirectoryLookupNode(ctx, directoryEntriesReader, directory, name)
	if err != nil || !node.IsSet() {
		return node, storedDirectory[TReference]{}, err
	}
	switch node.Message.WhichKind() {
	case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
		childDirectory, err := model_filesystem.DirectoryGetChild(ctx, directoryEntriesReader, directory, directoryIndex)
		return node, childDirectory, err
	case model_filesystem_pb.DirectoryLeaf_Node_File_case, model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
		return node, storedDirectory[TReference]{}, nil
	default:
		return node, storedDirectory[TReference]{}, fmt.Errorf("node %#v has an unknown type", name.String())
	}
}

// storedDirectoryResolverBackend is an implementation of
// symlinkFollowingResolverBackend that looks up nodes in directories
// that have been written to storage.
type storedDirectoryResolverBackend[TReference any] struct {
	context                context.Context
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]]
}

// newStoredDirectoryResolver creates a symlinkFollowingResolver that
// resolves paths within a directory that has been written to storage.
func newStoredDirectoryResolver[TReference any](
	ctx context.Context,
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	rootDirectory storedDirectory[TReference],
) *symlinkFollowingResolver[storedDirectory[TReference], storedFile[TReference]] {
	return newSymlinkFollowingResolver[storedDirectory[TReference], storedFile[TReference]](
		&storedDirectoryResolverBackend[TReference]{
			context:                ctx,
			directoryEntriesReader: directoryEntriesReader,
		},
		rootDirectory,
	)
}

func (b *storedDirectoryResolverBackend[TReference]) lookupNode(directory storedDirectory[TReference], name path.Component) (symlinkFollowingResolverNode[storedDirectory[TReference], storedFile[TReference]], bool, error) {
	node, childDirectory, err := lookupStoredDirectoryNode(b.context, b.directoryEntriesReader, directory, name)
	if err != nil || !node.IsSet() {
		return symlinkFollowingResolverNode[storedDirectory[TReference], storedFile[TReference]]{}, false, err
	}
	return newStoredDirectoryResolverNode(node, childDirectory), true, nil
}

// newStoredDirectoryResolverNode converts a node contained in a
// directory that has been written to storage to a
// symlinkFollowingResolverNode.
func newStoredDirectoryResolverNode[TReference any](
	node model_core.Message[model_filesystem_pb.DirectoryLeaf_NodeView, TReference],
	childDirectory storedDirectory[TReference],
) symlinkFollowingResolverNode[storedDirectory[TReference], storedFile[TReference]] {
	switch node.Message.WhichKind() {
	case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
		return symlinkFollowingResolverNode[storedDirectory[TReference], storedFile[TReference]]{
			kind:      symlinkFollowingResolverNodeKindDirectory,
			directory: childDirectory,
		}
	case model_filesystem_pb.DirectoryLeaf_Node_File_case:
		return symlinkFollowingResolverNode[storedDirectory[TReference], storedFile[TReference]]{
			kind: symlinkFollowingResolverNodeKindFile,
			file: model_core.Nested(node, node.Message.GetFile()),
		}
	default:
		return symlinkFollowingResolverNode[storedDirectory[TReference], storedFile[TReference]]{
			kind:          symlinkFollowingResolverNodeKindSymlink,
			symlinkTarget: path.UNIXFormat.NewParser(node.Message.GetSymlink().GetTarget()),
		}
	}
}

// changeTrackingDirectoryResolverBackend is an implementation of
// symlinkFollowingResolverBackend that looks up nodes in in-memory
// directory hierarchies that track changes.
type changeTrackingDirectoryResolverBackend[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	loadOptions *changeTrackingDirectoryLoadOptions[TReference]
}

// newChangeTrackingDirectoryResolver creates a symlinkFollowingResolver
// that resolves paths within an in-memory directory hierarchy that
// tracks changes.
func newChangeTrackingDirectoryResolver[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	rootDirectory *changeTrackingDirectory[TReference, TMetadata],
) *symlinkFollowingResolver[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]] {
	return newSymlinkFollowingResolver[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]](
		&changeTrackingDirectoryResolverBackend[TReference, TMetadata]{
			loadOptions: loadOptions,
		},
		rootDirectory,
	)
}

func (b *changeTrackingDirectoryResolverBackend[TReference, TMetadata]) lookupNode(d *changeTrackingDirectory[TReference, TMetadata], name path.Component) (symlinkFollowingResolverNode[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]], bool, error) {
	if err := d.maybeLoadContents(b.loadOptions); err != nil {
		return symlinkFollowingResolverNode[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{}, false, err
	}
	if dChild, ok := d.directories[name]; ok {
		return symlinkFollowingResolverNode[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{
			kind:      symlinkFollowingResolverNodeKindDirectory,
			directory: dChild,
		}, true, nil
	}
	if f, ok := d.files[name]; ok {
		return symlinkFollowingResolverNode[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{
			kind: symlinkFollowingResolverNodeKindFile,
			file: f,
		}, true, nil
	}
	if target, ok := d.symlinks[name]; ok {
		return symlinkFollowingResolverNode[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{
			kind:          symlinkFollowingResolverNodeKindSymlink,
			symlinkTarget: target,
		}, true, nil
	}
	return symlinkFollowingResolverNode[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{}, false, nil
}
