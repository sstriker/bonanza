package analysis

import (
	"testing"

	model_core "bonanza.build/pkg/model/core"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestSymlinkFollowingResolverVirtualRoot(t *testing.T) {
	// Resolve paths against an input root that is placed at
	// "/stable", in the same way relativizeSymlinks() does.
	virtualRootScopeWalkerFactory := util.Must(path.NewVirtualRootScopeWalkerFactory(path.UNIXFormat.NewParser("/stable"), nil))
	resolve := func(target string) (*symlinkFollowingResolver[*testChangeTrackingDirectory, *changeTrackingFile[model_core.CreatedObjectTree, model_core.CreatedObjectTree]], string, error) {
		r := newChangeTrackingDirectoryResolver(
			&changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{
				context: t.Context(),
			},
			&testChangeTrackingDirectory{
				directories: map[path.Component]*testChangeTrackingDirectory{
					path.MustNewComponent("external"): {
						directories: map[path.Component]*testChangeTrackingDirectory{
							path.MustNewComponent("a"): {
								symlinks: map[path.Component]path.Parser{
									path.MustNewComponent("to_b"):      path.UNIXFormat.NewParser("../b"),
									path.MustNewComponent("to_host"):   path.UNIXFormat.NewParser("/usr/lib"),
									path.MustNewComponent("to_stable"): path.UNIXFormat.NewParser("/stable/external/b"),
								},
							},
							path.MustNewComponent("b"): {},
						},
					},
				},
			},
		)
		r.allowAbsolutePaths = true
		r.noFollowTerminal = true
		normalizedPath, scopeWalker := path.EmptyBuilder.Join(virtualRootScopeWalkerFactory.New(r))
		err := path.Resolve(path.UNIXFormat.NewParser(target), path.NewLoopDetectingScopeWalker(scopeWalker))
		return r, normalizedPath.GetUNIXString(), err
	}

	t.Run("InsideInputRoot", func(t *testing.T) {
		for target, expectedRealPath := range map[string]string{
			"/stable/external/a":             "external/a",
			"/stable/external/../external/a": "external/a",
			"/stable/external/a/../b":        "external/b",
			"/stable/external/a/missing":     "external/a/missing",
			// Symlinks are only followed if they are not
			// the final component.
			"/stable/external/a/to_b":           "external/a/to_b",
			"/stable/external/a/to_b/file":      "external/b/file",
			"/stable/external/a/to_stable/file": "external/b/file",
			// Paths not ending with a filename should yield
			// a trailing slash.
			"/stable/external/a/":       "external/a/",
			"/stable/external/a/..":     "external/",
			"/stable/external/a/to_b/":  "external/b/",
			"/stable/external/a/to_b/.": "external/b/",
		} {
			r, _, err := resolve(target)
			require.NoError(t, err, target)
			require.True(t, r.isInRoot(), target)
			require.Equal(t, expectedRealPath, r.getRealPath().GetUNIXString(), target)
		}
	})

	t.Run("OutsideInputRoot", func(t *testing.T) {
		// Paths outside the input root are not resolved by the
		// resolver. ".." components following other components
		// should be preserved, as these may be symbolic links.
		r, normalizedPath, err := resolve("/usr/lib/../bin/java")
		require.NoError(t, err)
		require.False(t, r.isInRoot())
		require.Equal(t, "/usr/lib/../bin/java", normalizedPath)
	})

	t.Run("SymlinkToOutsideInputRoot", func(t *testing.T) {
		// Symbolic links inside the input root may point to
		// locations outside of it.
		r, normalizedPath, err := resolve("/stable/external/a/to_host/libfoo.so")
		require.NoError(t, err)
		require.False(t, r.isInRoot())
		require.Equal(t, "/usr/lib/libfoo.so", normalizedPath)
	})

	t.Run("AboveInputRoot", func(t *testing.T) {
		// Going above the root of the input root should fail
		// gracefully.
		_, _, err := resolve("/stable/../usr/bin")
		require.Equal(t, errSymlinkFollowingResolverAboveRootDirectory, err)
	})
}

func TestSymlinkFollowingResolverRelativePathTargets(t *testing.T) {
	// relativizeSymlinks() stores the targets of symbolic links it
	// rewrites as path.RelativePath. Resolving such a target must
	// work if its final component is a symbolic link as well. The
	// same holds for targets stored as *path.Builder.
	builtTarget, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
	require.NoError(t, path.Resolve(path.UNIXFormat.NewParser("to_dir"), scopeWalker))
	newResolver := func() *symlinkFollowingResolver[*testChangeTrackingDirectory, *changeTrackingFile[model_core.CreatedObjectTree, model_core.CreatedObjectTree]] {
		return newChangeTrackingDirectoryResolver(
			&changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{
				context: t.Context(),
			},
			&testChangeTrackingDirectory{
				directories: map[path.Component]*testChangeTrackingDirectory{
					path.MustNewComponent("dir"): {},
				},
				symlinks: map[path.Component]path.Parser{
					path.MustNewComponent("rewritten"): path.NewRelativePath(0, path.NewForwardPath(path.MustNewComponent("to_dir"))),
					path.MustNewComponent("built"):     builtTarget,
					path.MustNewComponent("to_dir"):    path.UNIXFormat.NewParser("dir"),
				},
			},
		)
	}
	for _, name := range []string{"rewritten", "built"} {
		r := newResolver()
		require.NoError(t, r.resolve(path.UNIXFormat.NewParser(name)), name)
		require.Equal(t, "dir", r.getRealPath().GetUNIXString(), name)
	}
}
