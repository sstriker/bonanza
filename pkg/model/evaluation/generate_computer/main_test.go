package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateComputerDefinition(t *testing.T) {
	t.Run("PureNeverCached", func(t *testing.T) {
		require.NoError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"RawActionResult": {Impure: "executes commands"},
				"Target":          {NeverCached: true, DependsOn: []string{"RawActionResult"}},
			},
		}))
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

	t.Run("UnknownDependency", func(t *testing.T) {
		require.EqualError(t, validateComputerDefinition(&computerDefinition{
			Functions: map[string]functionDefinition{
				"Target": {DependsOn: []string{"Package"}},
			},
		}), "function Target depends on unknown function Package")
	})
}
