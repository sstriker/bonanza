package analysis

import (
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// parseForwardPath converts a UNIX pathname string to a
// path.ForwardPath. newScopeWalker determines whether the pathname
// needs to be relative or absolute, and is typically either
// path.NewRelativeScopeWalker or path.NewAbsoluteScopeWalker. Pathnames
// containing ".." components are rejected.
func parseForwardPath(p string, newScopeWalker func(path.ComponentWalker) path.ScopeWalker) (path.ForwardPath, error) {
	forwardPath, componentWalker := path.ForwardPath{}.Join(path.VoidComponentWalker)
	if err := path.Resolve(path.UNIXFormat.NewParser(p), newScopeWalker(componentWalker)); err != nil {
		return path.ForwardPath{}, err
	}
	return *forwardPath, nil
}
