package analysis

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/glob"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// globDirectory is a directory that is traversed by glob(), together
// with its path relative to the root directory of the FilesInPackage
// value. The latter is used to detect cycles.
type globDirectory[TReference any] struct {
	contents model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]
	path     *path.Trace
}

// globResolverBackend is an implementation of
// symlinkFollowingResolverBackend that resolves paths within the value
// of FilesInPackage, for the purpose of resolving the package directory
// and expanding symbolic links encountered during glob() expansion.
type globResolverBackend[TReference any] struct {
	storedDirectoryResolverBackend[TReference]
}

func (b *globResolverBackend[TReference]) lookupNode(d globDirectory[TReference], name path.Component) (symlinkFollowingResolverNode[globDirectory[TReference], struct{}], bool, error) {
	node, childDirectory, err := lookupStoredDirectoryNode(b.context, b.directoryEntriesReader, d.contents, name)
	if err != nil || !node.IsSet() {
		return symlinkFollowingResolverNode[globDirectory[TReference], struct{}]{}, false, err
	}
	switch node.Message.WhichKind() {
	case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
		return symlinkFollowingResolverNode[globDirectory[TReference], struct{}]{
			kind: symlinkFollowingResolverNodeKindDirectory,
			directory: globDirectory[TReference]{
				contents: childDirectory,
				path:     d.path.Append(name),
			},
		}, true, nil
	case model_filesystem_pb.DirectoryLeaf_Node_File_case:
		return symlinkFollowingResolverNode[globDirectory[TReference], struct{}]{
			kind: symlinkFollowingResolverNodeKindFile,
		}, true, nil
	default:
		return symlinkFollowingResolverNode[globDirectory[TReference], struct{}]{
			kind:          symlinkFollowingResolverNodeKindSymlink,
			symlinkTarget: path.UNIXFormat.NewParser(node.Message.GetSymlink().GetTarget()),
		}, true, nil
	}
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
	resolverBackend    *globResolverBackend[TReference]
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

func (w *globDirectoryWalker[TReference, TMetadata]) walkDirectory(dResolver *symlinkFollowingResolver[globDirectory[TReference], struct{}], dPath *path.Trace, dMatcher *glob.Matcher) error {
	d := dResolver.getCurrentDirectory()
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
				dResolver.pushDirectory(name, child)
				err := w.walkDirectory(dResolver, childPath, &childMatcher)
				dResolver.popDirectory()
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
				r := dResolver.clone()
				childPath := dPath.Append(name)
				if err := r.resolve(path.UNIXFormat.NewParser(node.Message.GetSymlink().GetTarget())); err != nil {
					if isDanglingSymlinkError(err) {
						// Just like Bazel, ignore
						// symbolic links whose
						// targets do not exist.
						continue MatchNodes
					}
					return fmt.Errorf("failed to resolve target of symbolic link %#v: %w", childPath.GetUNIXString(), err)
				}

				_, gotFile := r.getFile()
				if !gotFile {
					// Symbolic link resolves to a
					// directory. Just like regular
					// directories, it should be
					// ignored if it's a package.
					if isPackage, err := w.isPackage(r.getCurrentDirectory()); err != nil {
						return fmt.Errorf("failed to determine whether directory %#v is a package: %w", childPath.GetUNIXString(), err)
					} else if isPackage {
						continue MatchNodes
					}
				}

				if terminalMatch && (gotFile || w.includeDirectories) {
					// Symbolic link resolves to a
					// regular file, or we're
					// instructed to match
					// directories as well.
					w.matchedPaths = append(w.matchedPaths, childPath.GetUNIXString())
				}
				if directoryMatch && !gotFile {
					// Symbolic link resolves to a
					// directory, and there may be
					// paths inside that match the
					// pattern.
					if err := w.walkDirectory(r, childPath, &childMatcher); err != nil {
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

func (c *baseComputer[TReference, TMetadata]) ComputeGlobValue(ctx context.Context, key model_analysis_pb.Glob_KeyView, e GlobEnvironment[TReference, TMetadata]) (PatchedGlobValue[TMetadata], error) {
	canonicalPackage, err := label.NewCanonicalPackage(key.GetPackage())
	if err != nil {
		return PatchedGlobValue[TMetadata]{}, fmt.Errorf("invalid package: %w", err)
	}

	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	filesInPackageValue := e.GetFilesInPackageValue((&model_analysis_pb.FilesInPackage_KeyBuilder{}).
		SetPackage(key.GetPackage()))
	if !gotAnalysisEncoders || !gotDirectoryReaders || !filesInPackageValue.IsSet() {
		return PatchedGlobValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	nfa, err := glob.NewNFAFromBytes(key.GetPattern())
	if err != nil {
		return PatchedGlobValue[TMetadata]{}, fmt.Errorf("invalid pattern: %w", err)
	}
	var matcher glob.Matcher
	matcher.Initialize(nfa)

	w := globDirectoryWalker[TReference, TMetadata]{
		context:          ctx,
		directoryReaders: directoryReaders,
		resolverBackend: &globResolverBackend[TReference]{
			storedDirectoryResolverBackend: storedDirectoryResolverBackend[TReference]{
				context:                ctx,
				directoryEntriesReader: directoryReaders.DirectoryEntries,
			},
		},
		includeDirectories:   key.GetIncludeDirectories(),
		activeDirectoryPaths: map[string]struct{}{},
	}

	// The value of FilesInPackage is a root directory containing
	// repos. Look up the package's directory within it.
	r := newSymlinkFollowingResolver[globDirectory[TReference], struct{}](
		w.resolverBackend,
		globDirectory[TReference]{
			contents: model_core.Nested(filesInPackageValue, filesInPackageValue.Message.GetRootDirectory()),
		},
	)
	if err := r.resolve(canonicalPackage.GetExternalRelativePath()); err != nil {
		return PatchedGlobValue[TMetadata]{}, fmt.Errorf("failed to resolve package directory: %w", err)
	}
	if _, gotFile := r.getFile(); gotFile {
		return PatchedGlobValue[TMetadata]{}, errors.New("package directory is a regular file")
	}
	if err := w.walkDirectory(r, nil, &matcher); err != nil {
		return PatchedGlobValue[TMetadata]{}, err
	}

	// Bazel's implementation of glob() sorts results
	// alphabetically, with "/" being treated like an ordinary
	// character.
	sort.Strings(w.matchedPaths)

	matchedPaths, err := c.buildPathNodes(ctx, analysisEncoders, e, w.matchedPaths)
	if err != nil {
		return PatchedGlobValue[TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.Glob_ValueBuilder{}).
			SetMatchedPaths(btree.BuildAll(matchedPaths.Message)),
		matchedPaths.Patcher,
	), nil
}

// GlobMatchedPaths provides access to the matched paths contained in a
// value of Glob.
//
// A package is evaluated from the start whenever glob() is called for
// which no value is available yet. Keep the matched paths once they
// have been read, so that they aren't read from the B-tree again every
// time this happens. For the same reason, they are kept in the form of
// Starlark strings.
type GlobMatchedPaths[TReference any] struct {
	nodes model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.PathNodeView], TReference]

	lock  sync.Mutex
	paths []eval.Value // Nil if not read yet.
}

// ComputeGlobObject creates a GlobMatchedPaths for a value of Glob. The
// matched paths are only read once they are requested, as doing so may
// require objects to be read from storage.
func (*baseComputer[TReference, TMetadata]) ComputeGlobObject(value model_core.Message[model_analysis_pb.Glob_ValueView, TReference]) (*GlobMatchedPaths[TReference], error) {
	return &GlobMatchedPaths[TReference]{
		nodes: model_core.Nested(value, value.Message.GetMatchedPaths()),
	}, nil
}

// Get returns the matched paths as Starlark strings. The list is shared
// by all callers, and must not be modified.
func (p *GlobMatchedPaths[TReference]) Get(ctx context.Context, analysisReaders *Readers[TReference]) ([]eval.Value, error) {
	p.lock.Lock()
	defer p.lock.Unlock()

	if p.paths == nil {
		paths, err := readPathNodes(ctx, analysisReaders, p.nodes)
		if err != nil {
			return nil, err
		}
		p.paths = make([]eval.Value, 0, len(paths))
		for _, path := range paths {
			p.paths = append(p.paths, eval.String(path))
		}
	}
	return p.paths, nil
}

// GlobEnvironmentForTesting is used to generate mocks for testing
// ComputeGlobValue().
type GlobEnvironmentForTesting GlobEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
