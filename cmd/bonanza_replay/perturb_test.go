package main

import (
	"math/rand/v2"
	"testing"

	"bonanza.build/pkg/model/evaluation/graphanalysis"

	"github.com/stretchr/testify/require"
)

func TestPerturb(t *testing.T) {
	kt, err := newKeyTypes()
	require.NoError(t, err)
	keys := []typedKey{
		/* 1 */ {"RawActionResult", nil},
		/* 2 */ {"RawActionResult", nil},
		/* 3 */ {"RawActionResult", nil},
		/* 4 */ {"RawActionResult", nil},
		/* 5 */ {"ActionResult", []graphanalysis.Key{1}},
	}
	previousOutcomes := newTypedOutcomes(t, kt, keys)
	outcomes := newTypedOutcomes(t, kt, append(keys, typedKey{"RawActionResult", nil}))
	isRawActionResult, err := kt.newTypeMatcher([]string{"RawActionResult"})
	require.NoError(t, err)

	// Key 6 is not part of the previous build, and key 5 has
	// another type. Half of keys 1 to 4 are chosen.
	rng := rand.New(rand.NewPCG(1, 2))
	candidatesCount, chosen := choosePerturbedKeys(rng, previousOutcomes, outcomes, isRawActionResult, 0.5)
	require.Equal(t, 4, candidatesCount)
	require.Len(t, chosen, 2)

	perturbedOutcomes := perturbOutcomes(rng, previousOutcomes, outcomes, chosen)
	for key, outcome := range outcomes.Keys {
		perturbedOutcome := perturbedOutcomes.Keys[key]
		require.Equal(t, outcome.Dependencies, perturbedOutcome.Dependencies)
		if key == chosen[0] || key == chosen[1] {
			require.NotEqual(t, outcome.ValueReference, perturbedOutcome.ValueReference)
		} else {
			require.Equal(t, outcome.ValueReference, perturbedOutcome.ValueReference)
		}
	}
	// The original outcomes are left untouched.
	require.Equal(t, newTypedOutcomes(t, kt, append(keys, typedKey{"RawActionResult", nil})), outcomes)
}
