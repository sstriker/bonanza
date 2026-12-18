package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateComputerDefinition(t *testing.T) {
	t.Run("Valid", func(t *testing.T) {
		require.NoError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"Package": {FrontierTier: "loading"},
				"Target":  {DependsOn: []string{"Package"}},
			},
			FrontierTiers: []frontierTierDefinition{{Name: "loading"}},
		}))
	})

	t.Run("UnknownDependency", func(t *testing.T) {
		require.EqualError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"Target": {DependsOn: []string{"Package"}},
			},
		}), "function Target depends on unknown function Package")
	})

	t.Run("UnknownFrontierTier", func(t *testing.T) {
		require.EqualError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"Package": {FrontierTier: "loading"},
			},
		}), "function Package belongs to unknown frontier tier \"loading\"")
	})

	t.Run("ImpureNeverCached", func(t *testing.T) {
		// Functions that execute commands, fetch files or read
		// anything else than the values of their dependencies
		// may yield different values when recomputed.
		require.EqualError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"RawActionResult": {Impure: "executes commands", NeverCached: true},
			},
		}), "function RawActionResult cannot be never cached, as it is not pure: executes commands")
	})

	t.Run("ImpureNotInFrontier", func(t *testing.T) {
		// Keys of impure functions must never be nested, so
		// that the cache entries of their parents are keyed by
		// their values.
		require.EqualError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"ActionResult":    {DependsOn: []string{"RawActionResult"}},
				"RawActionResult": {Impure: "executes commands"},
			},
		}), "function RawActionResult must belong to a tier of the frontier, as it is not pure: executes commands")
	})

	t.Run("ImpureNotInEveryStopSet", func(t *testing.T) {
		// The cut of a deep entry for stop set ["source"] would
		// pass through keys of ModuleExtensionRepos, meaning
		// that the entry would not be keyed by their values.
		require.EqualError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"ModuleExtensionRepos": {FrontierTier: "repo", Impure: "runs module extensions"},
			},
			FrontierTiers: []frontierTierDefinition{
				{Name: "source"},
				{Name: "repo", DeepStopSets: [][]string{{"source"}}},
			},
		}), "function ModuleExtensionRepos must belong to a tier of the frontier that is part of every non-empty deep stop set, as it is not pure (runs module extensions), while deep stop set []string{\"source\"} of tier \"repo\" does not contain tier \"repo\"")
	})

	t.Run("ImpureWithDeepEntries", func(t *testing.T) {
		// Deep entries are written such that the last value
		// written is kept. Keys of impure functions may thus
		// not have them.
		require.EqualError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"ModuleExtensionRepos": {FrontierTier: "repo", Impure: "runs module extensions"},
			},
			FrontierTiers: []frontierTierDefinition{
				{Name: "repo", DeepStopSets: [][]string{{"repo"}}},
			},
		}), "function ModuleExtensionRepos cannot belong to frontier tier \"repo\", as keys in that tier have deep entries, while it is not pure: runs module extensions")
	})

	t.Run("DependingOnEmptyStopSet", func(t *testing.T) {
		// A deep entry for the empty stop set is not keyed by
		// the values of impure functions. Other keys in the
		// same build may therefore not depend on its value.
		require.EqualError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"BuildResult": {FrontierTier: "top"},
				"TestSummary": {DependsOn: []string{"BuildResult"}},
			},
			FrontierTiers: []frontierTierDefinition{
				{Name: "top", DeepStopSets: [][]string{{}}},
			},
		}), "function TestSummary cannot depend on function BuildResult, as the latter belongs to frontier tier \"top\", which has an empty deep stop set")
	})

	t.Run("ImpureInEveryStopSet", func(t *testing.T) {
		// The empty stop set yields an entry for the build as a
		// whole, which nothing depends on. It does not need to
		// be keyed by values of impure functions.
		require.NoError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"BuildResult":     {DependsOn: []string{"RawActionResult"}, FrontierTier: "top"},
				"RawActionResult": {FrontierTier: "source", Impure: "executes commands"},
			},
			FrontierTiers: []frontierTierDefinition{
				{Name: "source"},
				{Name: "top", DeepStopSets: [][]string{{}, {"source"}}},
			},
		}))
	})
}
