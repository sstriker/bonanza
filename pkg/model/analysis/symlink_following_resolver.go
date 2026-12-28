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

// symlinkFollowingResolverDirectory is an entry in the stack of
// directories maintained by symlinkFollowingResolver.
type symlinkFollowingResolverDirectory[TDirectory any] struct {
	// The name of the directory within its parent. Not set for the
	// root directory.
	name      path.Component
	directory TDirectory
}

// symlinkFollowingResolver is an implementation of path.ScopeWalker
// that resolves paths within a directory hierarchy, following any
// symbolic links that are encountered along the way. Resolution is
// confined to the directory hierarchy: paths that resolve to locations
// above the root directory cause resolution to fail.
//
// Upon successful resolution, the resolver either refers to a file or
// a directory. The stack of directories that were traversed to reach
// this location is retained, so that resolution can be continued (e.g.,
// for resolving the targets of symbolic links contained in it), and so
// that the real path of the location can be obtained.
type symlinkFollowingResolver[TDirectory, TFile any] struct {
	backend symlinkFollowingResolverBackend[TDirectory, TFile]

	// If set, absolute paths are resolved relative to the root
	// directory. If not set, they cause resolution to fail.
	allowAbsolutePaths bool

	// If set, symbolic links in the final component of the path
	// are not followed, and the final component is not looked up
	// at all. This is similar to how lstat() works, except that
	// the final component is also permitted to not exist.
	noFollowTerminal bool

	// If set, ".." components in the root directory resolve to
	// the root directory itself, as opposed to causing resolution
	// to fail. This is how "/.." is resolved by operating systems.
	clampAboveRoot bool

	// If set, the real paths of the symbolic links that are
	// followed during resolution are appended to it.
	followedSymlinks *[]path.ComponentPath

	// Mutable fields.
	stack         []symlinkFollowingResolverDirectory[TDirectory]
	terminalName  *path.Component
	trailingSlash bool
	file          TFile
	gotFile       bool
	inRoot        bool
}

var _ path.ScopeWalker = (*symlinkFollowingResolver[any, any])(nil)

// newSymlinkFollowingResolver creates a symlinkFollowingResolver that
// starts resolution in a given directory, which is also the root
// directory of the hierarchy.
func newSymlinkFollowingResolver[TDirectory, TFile any](backend symlinkFollowingResolverBackend[TDirectory, TFile], rootDirectory TDirectory) *symlinkFollowingResolver[TDirectory, TFile] {
	return &symlinkFollowingResolver[TDirectory, TFile]{
		backend: backend,
		stack: []symlinkFollowingResolverDirectory[TDirectory]{{
			directory: rootDirectory,
		}},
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
		backend:            r.backend,
		allowAbsolutePaths: r.allowAbsolutePaths,
		noFollowTerminal:   r.noFollowTerminal,
		clampAboveRoot:     r.clampAboveRoot,
		stack:              append([]symlinkFollowingResolverDirectory[TDirectory](nil), r.stack...),
	}
}

// getCurrentDirectory returns the directory to which the resolved path
// refers. If the path refers to a file, the directory containing the
// file is returned.
func (r *symlinkFollowingResolver[TDirectory, TFile]) getCurrentDirectory() TDirectory {
	return r.stack[len(r.stack)-1].directory
}

// getRealPath returns the path to which the resolved path refers,
// relative to the root directory, with all symbolic links expanded. The
// resulting path has a trailing slash if resolution did not end with a
// filename (e.g., "a/b/" or "a/b/..").
func (r *symlinkFollowingResolver[TDirectory, TFile]) getRealPath() path.ForwardPath {
	components := make(path.ComponentPath, 0, len(r.stack))
	for _, d := range r.stack[1:] {
		components = append(components, d.name)
	}
	if r.terminalName != nil {
		components = append(components, *r.terminalName)
	}
	p := components.ToForwardPath()
	if r.trailingSlash {
		// Joining without resolving anything yields a path
		// having a trailing slash.
		pWithTrailingSlash, _ := p.Join(path.VoidComponentWalker)
		return *pWithTrailingSlash
	}
	return p
}

// isInRoot returns true if resolution of an absolute or relative path
// was started, and no symbolic links were followed afterwards that
// caused resolution to leave the root directory. This can be used in
// combination with path.VirtualRootScopeWalkerFactory to determine
// whether a path resolves to a location inside the directory
// hierarchy.
func (r *symlinkFollowingResolver[TDirectory, TFile]) isInRoot() bool {
	return r.inRoot
}

// terminalExists returns true if the final component of the resolved
// path exists. This can be used in combination with noFollowTerminal,
// which causes the final component not to be looked up during
// resolution. If the final component is a symbolic link, it is not
// followed.
func (r *symlinkFollowingResolver[TDirectory, TFile]) terminalExists() (bool, error) {
	if r.terminalName == nil {
		// Path resolved to a directory.
		return true, nil
	}
	_, ok, err := r.backend.lookupNode(r.getCurrentDirectory(), *r.terminalName)
	return ok, err
}

// pushDirectory descends into a child of the current directory. This
// can be used to perform a manual traversal of the directory hierarchy.
func (r *symlinkFollowingResolver[TDirectory, TFile]) pushDirectory(name path.Component, d TDirectory) {
	r.stack = append(r.stack, symlinkFollowingResolverDirectory[TDirectory]{
		name:      name,
		directory: d,
	})
}

// popDirectory undoes a call to pushDirectory().
func (r *symlinkFollowingResolver[TDirectory, TFile]) popDirectory() {
	if len(r.stack) == 1 {
		panic("attempted to pop the root directory")
	}
	r.stack = r.stack[:len(r.stack)-1]
}

// getFile returns the file to which the resolved path refers. If the
// path refers to a directory, false is returned.
func (r *symlinkFollowingResolver[TDirectory, TFile]) getFile() (TFile, bool) {
	return r.file, r.gotFile
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) OnAbsolute() (path.ComponentWalker, error) {
	if !r.allowAbsolutePaths {
		return path.NewRelativeScopeWalker(r).OnAbsolute()
	}
	r.stack = r.stack[:1]
	r.inRoot = true
	return r, nil
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) OnRelative() (path.ComponentWalker, error) {
	r.inRoot = true
	return r, nil
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) OnDriveLetter(driveLetter rune) (path.ComponentWalker, error) {
	return path.NewRelativeScopeWalker(r).OnDriveLetter(driveLetter)
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) OnShare(server, share string) (path.ComponentWalker, error) {
	return path.NewRelativeScopeWalker(r).OnShare(server, share)
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) onComponent(name path.Component, isTerminal bool) (*path.GotSymlink, error) {
	node, ok, err := r.backend.lookupNode(r.getCurrentDirectory(), name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errSymlinkFollowingResolverFileNotFound
	}
	switch node.kind {
	case symlinkFollowingResolverNodeKindDirectory:
		r.pushDirectory(name, node.directory)
		return nil, nil
	case symlinkFollowingResolverNodeKindFile:
		if !isTerminal {
			return nil, errSymlinkFollowingResolverNotADirectory
		}
		r.terminalName = &name
		r.file = node.file
		r.gotFile = true
		return nil, nil
	case symlinkFollowingResolverNodeKindSymlink:
		if r.followedSymlinks != nil {
			symlinkPath := make(path.ComponentPath, 0, len(r.stack))
			for _, d := range r.stack[1:] {
				symlinkPath = append(symlinkPath, d.name)
			}
			*r.followedSymlinks = append(*r.followedSymlinks, append(symlinkPath, name))
		}

		// Resolution of the symbolic link's target calls into
		// OnAbsolute() or OnRelative() if it continues within
		// the directory hierarchy.
		r.inRoot = false
		return &path.GotSymlink{
			Parent: r,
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
	r.trailingSlash = true
	return path.GotDirectory{
		Child:        r,
		IsReversible: true,
	}, nil
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) OnTerminal(name path.Component) (*path.GotSymlink, error) {
	r.trailingSlash = false
	if r.noFollowTerminal {
		r.terminalName = &name
		return nil, nil
	}
	return r.onComponent(name, true)
}

func (r *symlinkFollowingResolver[TDirectory, TFile]) OnUp() (path.ComponentWalker, error) {
	if len(r.stack) == 1 {
		if !r.clampAboveRoot {
			return nil, errSymlinkFollowingResolverAboveRootDirectory
		}
		r.trailingSlash = true
		return r, nil
	}
	r.popDirectory()
	r.trailingSlash = true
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
	if err := d.maybeLoadChild(b.loadOptions, name); err != nil {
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
