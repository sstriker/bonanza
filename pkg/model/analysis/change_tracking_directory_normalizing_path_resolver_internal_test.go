package analysis

import (
	"testing"

	model_core "bonanza.build/pkg/model/core"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestChangeTrackingDirectoryNormalizingPathResolver(t *testing.T) {
	type testDirectory = changeTrackingDirectory[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	// Resolve paths against an input root that is placed at
	// "/stable", containing "external/a".
	virtualRootScopeWalkerFactory := util.Must(path.NewVirtualRootScopeWalkerFactory(path.UNIXFormat.NewParser("/stable"), nil))
	resolve := func(target string) (*changeTrackingDirectoryNormalizingPathResolver[model_core.CreatedObjectTree, model_core.CreatedObjectTree], string, error) {
		r := &changeTrackingDirectoryNormalizingPathResolver[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			loadOptions: &changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{
				context: t.Context(),
			},
			directories: util.NewNonEmptyStack(&testDirectory{
				directories: map[path.Component]*testDirectory{
					path.MustNewComponent("external"): {
						directories: map[path.Component]*testDirectory{
							path.MustNewComponent("a"): {},
						},
					},
				},
			}),
		}
		normalizedPath, scopeWalker := path.EmptyBuilder.Join(virtualRootScopeWalkerFactory.New(r))
		err := path.Resolve(path.UNIXFormat.NewParser(target), scopeWalker)
		return r, normalizedPath.GetUNIXString(), err
	}

	t.Run("InsideInputRoot", func(t *testing.T) {
		for target, expectedComponents := range map[string][]path.Component{
			"/stable/external/a":             {path.MustNewComponent("external"), path.MustNewComponent("a")},
			"/stable/external/../external/a": {path.MustNewComponent("external"), path.MustNewComponent("a")},
			"/stable/external/a/../b":        {path.MustNewComponent("external"), path.MustNewComponent("b")},
		} {
			r, _, err := resolve(target)
			require.NoError(t, err, target)
			require.True(t, r.gotScope, target)
			require.Equal(t, expectedComponents, r.components, target)
		}
	})

	t.Run("OutsideInputRoot", func(t *testing.T) {
		// Paths outside the input root are not resolved by the
		// resolver. ".." components following other components
		// should be preserved, as these may be symbolic links.
		r, normalizedPath, err := resolve("/usr/lib/../bin/java")
		require.NoError(t, err)
		require.False(t, r.gotScope)
		require.Equal(t, "/usr/lib/../bin/java", normalizedPath)
	})

	t.Run("AboveInputRoot", func(t *testing.T) {
		// Going above the root of the input root should fail
		// gracefully.
		_, _, err := resolve("/stable/../usr/bin")
		require.EqualError(t, err, "path resolves to a location above the root directory")
	})
}
