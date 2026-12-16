package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsSourceTreeNarrowedInNonLocalRepo(t *testing.T) {
	localModules := map[string]struct{}{
		"bonanza":    {},
		"my_library": {},
	}
	for keyPath, expected := range map[string]bool{
		// Roots of repos are never passed through.
		"rules_go+":                              false,
		"gazelle++abcdef+go_deps+com_github_foo": false,
		// Directories of fetched repos.
		"rules_go+/go/private":                       true,
		"protobuf+29.0/src":                          true,
		"gazelle++abcdef+go_deps+com_github_foo/a/b": true,
		// Directories of the root module and of modules having
		// local overrides.
		"bonanza+/pkg/model": false,
		"my_library+/src":    false,
		// Files copied from repo platforms are captured.
		"copied_from_repo_platform/usr/include":       false,
		"copied_from_repo_platform.macos/usr/include": false,
		// Invalid repo names.
		"not a repo/foo": false,
	} {
		require.Equal(t, expected, isSourceTreeNarrowedInNonLocalRepo(keyPath, localModules), keyPath)
	}
}
