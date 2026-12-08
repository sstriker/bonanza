package analysis

import (
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// getRelativeSymlinkTarget computes the target of a symbolic link
// placed in directory symlinkDirectory, such that it refers to the
// location that target resolves to when resolution starts in directory
// baseDirectory. Both directories are relative to the root of the
// directory hierarchy.
//
// Resolution takes place as if the root of the directory hierarchy is
// the root directory of the file system, meaning that absolute targets
// are made relative, and that ".." components that are applied against
// the root directory are discarded. ".." components following other
// components of target are retained, as the preceding components may
// be symbolic links.
//
// The components of baseDirectory and symlinkDirectory are assumed to
// be directories, meaning ".." components can be applied against them.
func getRelativeSymlinkTarget(baseDirectory path.ForwardPath, target path.Parser, symlinkDirectory path.ForwardPath) (*path.Builder, error) {
	// Resolve the base directory with a trailing slash, so that
	// all of its components are reversible.
	baseDirectoryWithTrailingSlash, _ := baseDirectory.Join(path.VoidComponentWalker)
	newTarget, scopeWalker := path.RootBuilder.Join(path.NewRelativeScopeWalker(path.ReversibleVoidComponentWalker))
	if err := path.Resolve(*baseDirectoryWithTrailingSlash, scopeWalker); err != nil {
		return nil, err
	}
	newTarget, scopeWalker = newTarget.Join(path.VoidScopeWalker)
	if err := path.Resolve(target, scopeWalker); err != nil {
		return nil, err
	}
	return newTarget.RelativeToReversible(symlinkDirectory), nil
}
