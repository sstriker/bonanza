package analysis_test

import (
	"testing"

	"bonanza.build/pkg/model/analysis"
	"bonanza.build/pkg/model/evaluation"

	"github.com/stretchr/testify/require"
)

func TestNeverCachedKeyTypes(t *testing.T) {
	t.Run("DeclaredKeyTypesArePure", func(t *testing.T) {
		require.NotEmpty(t, analysis.NeverCachedKeyTypes)
		for _, placement := range []evaluation.NeverCachedPlacement{evaluation.NeverCachedHoisted, evaluation.NeverCachedNested} {
			neverCached, err := evaluation.NewNeverCachedKeyTypes(analysis.NeverCachedKeyTypes, analysis.ImpureKeyTypes, placement)
			require.NoError(t, err)
			require.ElementsMatch(t, analysis.NeverCachedKeyTypes, neverCached.GetKeyTypes())
		}
	})

	t.Run("ImpureKeyTypes", func(t *testing.T) {
		// Functions that execute commands, fetch files, or
		// obtain repos must be declared impure.
		for _, keyType := range []string{
			"bonanza.model.analysis.RawActionResult.Key",
			"bonanza.model.analysis.HttpFileContents.Key",
			"bonanza.model.analysis.HttpArchiveContents.Key",
			"bonanza.model.analysis.SourceTree.Key",
			"bonanza.model.analysis.ModuleExtensionRepos.Key",
		} {
			require.Contains(t, analysis.ImpureKeyTypes, keyType)
		}

		// None of them may be never cached.
		for keyType, reason := range analysis.ImpureKeyTypes {
			_, err := evaluation.NewNeverCachedKeyTypes(
				append([]string{keyType}, analysis.NeverCachedKeyTypes...),
				analysis.ImpureKeyTypes,
				evaluation.NeverCachedHoisted,
			)
			require.EqualError(t, err, "key type "+keyType+" cannot be never cached, as its function is not pure: "+reason)
		}
	})

	t.Run("DisjointFromFrontier", func(t *testing.T) {
		// Keys that are never cached cannot have deep entries.
		// The executor removes them from the frontier.
		frontier := analysis.Frontier.WithoutKeyTypes(analysis.NeverCachedKeyTypes)
		require.NotEqual(t, analysis.Frontier.GetNeverNestedKeyTypesHash(), frontier.GetNeverNestedKeyTypesHash())
		require.Equal(t, frontier, frontier.WithoutKeyTypes(analysis.NeverCachedKeyTypes))
	})
}
