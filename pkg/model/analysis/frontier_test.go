package analysis_test

import (
	"testing"

	"bonanza.build/pkg/model/analysis"
	"bonanza.build/pkg/model/evaluation"

	"github.com/stretchr/testify/require"
)

func TestFrontierTiers(t *testing.T) {
	// The tiers declared in computer.json must yield a valid
	// frontier containing the key types of the functions that
	// belong to them.
	frontier, err := evaluation.NewFrontier(analysis.FrontierTiers)
	require.NoError(t, err)
	require.NotNil(t, frontier)

	tiers := map[string][]string{}
	for _, tier := range analysis.FrontierTiers {
		tiers[tier.Name] = tier.KeyTypes
	}
	require.Contains(t, tiers["source"], "bonanza.model.analysis.RawActionResult.Key")
	require.Contains(t, tiers["loading"], "bonanza.model.analysis.Package.Key")
	require.Contains(t, tiers["analysis"], "bonanza.model.analysis.ConfiguredTarget.Key")
	require.Contains(t, tiers["execution"], "bonanza.model.analysis.TargetActionResult.Key")
	require.Contains(t, tiers["top"], "bonanza.model.analysis.BuildResult.Key")
}
