package analysis

import (
	"testing"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestParseForwardPath(t *testing.T) {
	t.Run("Relative", func(t *testing.T) {
		p, err := parseForwardPath("a/./b//c/", path.NewRelativeScopeWalker)
		require.NoError(t, err)
		require.Equal(t, "a/b/c/", p.GetUNIXString())

		_, err = parseForwardPath("/a", path.NewRelativeScopeWalker)
		require.Error(t, err)
		_, err = parseForwardPath("a/../b", path.NewRelativeScopeWalker)
		require.Error(t, err)
	})

	t.Run("Absolute", func(t *testing.T) {
		p, err := parseForwardPath("/usr/lib/jvm", path.NewAbsoluteScopeWalker)
		require.NoError(t, err)
		require.Equal(t, path.NewForwardPath(path.MustNewComponent("usr"), path.MustNewComponent("lib"), path.MustNewComponent("jvm")), p)

		p, err = parseForwardPath("/", path.NewAbsoluteScopeWalker)
		require.NoError(t, err)
		require.Equal(t, path.ForwardPath{}, p)

		_, err = parseForwardPath("usr/lib", path.NewAbsoluteScopeWalker)
		require.Error(t, err)
		_, err = parseForwardPath("/usr/../lib", path.NewAbsoluteScopeWalker)
		require.Error(t, err)
	})
}
