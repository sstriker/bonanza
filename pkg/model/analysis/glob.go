package analysis

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/glob"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
)

// globDirectory is a directory that is traversed by glob(), together
// with its path relative to the root directory of the FilesInPackage
// value. The latter is used to detect cycles.
type globDirectory[TReference any] struct {
	contents model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]
	path     *path.Trace
}

// errGlobPathDoesNotExist is returned by globPathResolver if a path
// does not exist. glob() ignores symbolic links whose targets do not
// exist, just like Bazel does.
var errGlobPathDoesNotExist = errors.New("path does not exist")

// globPathResolver is an implementation of path.ComponentWalker that
// resolves paths within the value of FilesInPackage, for the purpose
// of resolving the package directory and expanding symbolic links
// encountered during glob() expansion.
type globPathResolver[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	walker  *globDirectoryWalker[TReference, TMetadata]
	stack   util.NonEmptyStack[globDirectory[TReference]]
	gotFile bool
}

// lookupNode looks up a node in the current directory. If the node is
// a directory, its contents are pushed onto the stack.
func (r *globPathResolver[TReference, TMetadata]) lookupNode(name path.Component) (model_filesystem_pb.DirectoryLeaf_NodeView, error) {
	w := r.walker
	d := r.stack.Peek()
	node, directoryIndex, err := model_filesystem.DirectoryLookupNode(w.context, w.directoryReaders.DirectoryEntries, d.contents, name)
	if err != nil {
		return model_filesystem_pb.DirectoryLeaf_NodeView{}, err
	}
	if !node.IsSet() {
		return model_filesystem_pb.DirectoryLeaf_NodeView{}, errGlobPathDoesNotExist
	}
	if node.Message.GetDirectory().IsSet() {
		childDirectory, err := model_filesystem.DirectoryGetChild(w.context, w.directoryReaders.DirectoryEntries, d.contents, directoryIndex)
		if err != nil {
			return model_filesystem_pb.DirectoryLeaf_NodeView{}, err
		}
		r.stack.Push(globDirectory[TReference]{
			contents: childDirectory,
			path:     d.path.Append(name),
		})
	}
	return node.Message, nil
}

func (r *globPathResolver[TReference, TMetadata]) OnDirectory(name path.Component) (path.GotDirectoryOrSymlink, error) {
	node, err := r.lookupNode(name)
	if err != nil {
		return nil, err
	}
	switch node.WhichKind() {
	case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
		return path.GotDirectory{
			Child:        r,
			IsReversible: true,
		}, nil
	case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
		return path.GotSymlink{
			Parent: path.NewRelativeScopeWalker(r),
			Target: path.UNIXFormat.NewParser(node.GetSymlink().GetTarget()),
		}, nil
	default:
		return nil, errors.New("path resolves to a regular file, while a directory was expected")
	}
}

func (r *globPathResolver[TReference, TMetadata]) OnTerminal(name path.Component) (*path.GotSymlink, error) {
	node, err := r.lookupNode(name)
	if err != nil {
		return nil, err
	}
	switch node.WhichKind() {
	case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
		return nil, nil
	case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
		return &path.GotSymlink{
			Parent: path.NewRelativeScopeWalker(r),
			Target: path.UNIXFormat.NewParser(node.GetSymlink().GetTarget()),
		}, nil
	default:
		r.gotFile = true
		return nil, nil
	}
}

func (r *globPathResolver[TReference, TMetadata]) OnUp() (path.ComponentWalker, error) {
	if _, ok := r.stack.PopSingle(); !ok {
		return nil, errors.New("path resolves to a location above the root directory")
	}
	return r, nil
}

// globMatcherWriteString writes all characters of a string into a
// glob matcher. It returns false if the matcher can no longer match.
func globMatcherWriteString(m *glob.Matcher, s string) bool {
	for _, r := range s {
		if !m.WriteRune(r) {
			return false
		}
	}
	return true
}

type globDirectoryWalker[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	context            context.Context
	directoryReaders   *DirectoryReaders[TReference]
	includeDirectories bool
	matchedPaths       []string

	// Paths of the directories that are currently being traversed,
	// relative to the root directory of the FilesInPackage value.
	// Used to detect cycles caused by symbolic links.
	activeDirectoryPaths map[string]struct{}
}

// isPackage returns true if a directory is a package. glob() does not
// match or descend into directories that belong to other packages.
func (w *globDirectoryWalker[TReference, TMetadata]) isPackage(d globDirectory[TReference]) (bool, error) {
	return directoryIsPackage(w.context, w.directoryReaders.DirectoryEntries, d.contents)
}

func (w *globDirectoryWalker[TReference, TMetadata]) walkDirectory(dStack util.NonEmptyStack[globDirectory[TReference]], dPath *path.Trace, dMatcher *glob.Matcher) error {
	d := dStack.Peek()
	activeDirectoryPath := d.path.GetUNIXString()
	if _, ok := w.activeDirectoryPaths[activeDirectoryPath]; ok {
		return fmt.Errorf("directory %#v resolves to one of its parent directories, causing infinite symbolic link expansion", dPath.GetUNIXString())
	}
	w.activeDirectoryPaths[activeDirectoryPath] = struct{}{}
	defer delete(w.activeDirectoryPaths, activeDirectoryPath)

	var childMatcher glob.Matcher
	var errIter error
	directoryIndex := uint64(0)
MatchNodes:
	for node := range model_filesystem.DirectoryAllNodes(w.context, w.directoryReaders.DirectoryEntries, d.contents, &errIter) {
		name, ok := path.NewComponent(node.Message.GetName())
		if !ok {
			return fmt.Errorf("invalid name for node %#v in directory %#v", node.Message.GetName(), dPath.GetUNIXString())
		}
		childMatcher.CopyFrom(dMatcher)
		childMatches := globMatcherWriteString(&childMatcher, name.String())
		switch node.Message.WhichKind() {
		case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
			childDirectoryIndex := directoryIndex
			directoryIndex++
			if !childMatches {
				continue MatchNodes
			}

			childPath := dPath.Append(name)
			childDirectory, err := model_filesystem.DirectoryGetChild(
				w.context,
				w.directoryReaders.DirectoryEntries,
				d.contents,
				childDirectoryIndex,
			)
			if err != nil {
				return fmt.Errorf("failed to get directory %#v: %w", childPath.GetUNIXString(), err)
			}
			child := globDirectory[TReference]{
				contents: childDirectory,
				path:     d.path.Append(name),
			}
			if isPackage, err := w.isPackage(child); err != nil {
				return fmt.Errorf("failed to determine whether directory %#v is a package: %w", childPath.GetUNIXString(), err)
			} else if isPackage {
				continue MatchNodes
			}

			// Check whether the directory itself is a match.
			if w.includeDirectories && childMatcher.IsMatch() {
				w.matchedPaths = append(w.matchedPaths, childPath.GetUNIXString())
			}

			// Traverse into the directory if the still
			// reachable part of the NFA contains positive
			// end states.
			if childMatcher.WriteRune('/') {
				dStack.Push(child)
				err := w.walkDirectory(dStack, childPath, &childMatcher)
				dStack.PopSingle()
				if err != nil {
					return err
				}
			}

		case model_filesystem_pb.DirectoryLeaf_Node_File_case:
			if childMatches && childMatcher.IsMatch() {
				w.matchedPaths = append(w.matchedPaths, dPath.Append(name).GetUNIXString())
			}

		case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
			if !childMatches {
				continue MatchNodes
			}
			terminalMatch := childMatcher.IsMatch()
			directoryMatch := childMatcher.WriteRune('/')
			if terminalMatch || directoryMatch {
				// Symbolic link either matches the
				// provided pattern, or there may be
				// paths below the symbolic link that
				// match. Resolve the target of the
				// symbolic link and continue traversal.
				// Symbolic links may point to locations
				// outside the package.
				r := globPathResolver[TReference, TMetadata]{
					walker: w,
					stack:  dStack.Copy(),
				}
				childPath := dPath.Append(name)
				if err := path.Resolve(
					path.UNIXFormat.NewParser(node.Message.GetSymlink().GetTarget()),
					path.NewLoopDetectingScopeWalker(path.NewRelativeScopeWalker(&r)),
				); err != nil {
					if errors.Is(err, errGlobPathDoesNotExist) {
						continue MatchNodes
					}
					return fmt.Errorf("failed to resolve target of symbolic link %#v: %w", childPath.GetUNIXString(), err)
				}

				if !r.gotFile {
					// Symbolic link resolves to a
					// directory. Just like regular
					// directories, it should be
					// ignored if it's a package.
					if isPackage, err := w.isPackage(r.stack.Peek()); err != nil {
						return fmt.Errorf("failed to determine whether directory %#v is a package: %w", childPath.GetUNIXString(), err)
					} else if isPackage {
						continue MatchNodes
					}
				}

				if terminalMatch && (r.gotFile || w.includeDirectories) {
					// Symbolic link resolves to a
					// regular file, or we're
					// instructed to match
					// directories as well.
					w.matchedPaths = append(w.matchedPaths, childPath.GetUNIXString())
				}
				if directoryMatch && !r.gotFile {
					// Symbolic link resolves to a
					// directory, and there may be
					// paths inside that match the
					// pattern.
					if err := w.walkDirectory(r.stack, childPath, &childMatcher); err != nil {
						return err
					}
				}
			}
		}
	}
	if errIter != nil {
		return fmt.Errorf("failed to iterate directory %#v: %w", dPath.GetUNIXString(), errIter)
	}
	return nil
}

func (*baseComputer[TReference, TMetadata]) ComputeGlobValue(ctx context.Context, key model_analysis_pb.Glob_KeyView, e GlobEnvironment[TReference, TMetadata]) (PatchedGlobValue[TMetadata], error) {
	canonicalPackage, err := label.NewCanonicalPackage(key.GetPackage())
	if err != nil {
		return PatchedGlobValue[TMetadata]{}, fmt.Errorf("invalid package: %w", err)
	}

	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	filesInPackageValue := e.GetFilesInPackageValue((&model_analysis_pb.FilesInPackage_KeyBuilder{}).
		SetPackage(key.GetPackage()))
	if !gotDirectoryReaders || !filesInPackageValue.IsSet() {
		return PatchedGlobValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	nfa, err := glob.NewNFAFromBytes(key.GetPattern())
	if err != nil {
		return PatchedGlobValue[TMetadata]{}, fmt.Errorf("invalid pattern: %w", err)
	}
	var matcher glob.Matcher
	matcher.Initialize(nfa)

	w := globDirectoryWalker[TReference, TMetadata]{
		context:              ctx,
		directoryReaders:     directoryReaders,
		includeDirectories:   key.GetIncludeDirectories(),
		activeDirectoryPaths: map[string]struct{}{},
	}

	// The value of FilesInPackage is a root directory containing
	// repos. Look up the package's directory within it.
	r := globPathResolver[TReference, TMetadata]{
		walker: &w,
		stack: util.NewNonEmptyStack(globDirectory[TReference]{
			contents: model_core.Nested(filesInPackageValue, filesInPackageValue.Message.GetRootDirectory()),
		}),
	}
	if err := path.Resolve(
		path.UNIXFormat.NewParser(canonicalPackage.GetExternalRelativePath()),
		path.NewLoopDetectingScopeWalker(path.NewRelativeScopeWalker(&r)),
	); err != nil {
		return PatchedGlobValue[TMetadata]{}, fmt.Errorf("failed to resolve package directory: %w", err)
	}
	if r.gotFile {
		return PatchedGlobValue[TMetadata]{}, errors.New("package directory is a regular file")
	}
	if err := w.walkDirectory(r.stack, nil, &matcher); err != nil {
		return PatchedGlobValue[TMetadata]{}, err
	}

	// Bazel's implementation of glob() sorts results
	// alphabetically, with "/" being treated like an ordinary
	// character.
	sort.Strings(w.matchedPaths)

	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.Glob_ValueBuilder{}).
			SetMatchedPaths(protorecord.BuildRepeatedString(w.matchedPaths...)),
	), nil
}

// GlobEnvironmentForTesting is used to generate mocks for testing
// ComputeGlobValue().
type GlobEnvironmentForTesting GlobEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
