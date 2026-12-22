package main

import (
	"os"
	"path/filepath"
	"testing"

	"bonanza.build/pkg/model/evaluation/graphanalysis"

	"github.com/stretchr/testify/require"
)

func TestReadTextGraph(t *testing.T) {
	kt, err := newKeyTypes()
	require.NoError(t, err)

	// The root (a) depends on b and c. b depends on c, and c on b,
	// forming a cycle. d is not reachable from the root, as it has
	// fewer dependencies than a.
	const (
		a = "aaaaaaaaaaaaaaaa00"
		b = "bbbbbbbbbbbbbbbb00"
		c = "cccccccccccccccc00"
		d = "dddddddddddddddd00"
		e = "eeeeeeeeeeeeeeee00"
	)
	path := filepath.Join(t.TempDir(), "graph.txt")
	require.NoError(t, os.WriteFile(path, []byte(
		a+" bonanza.model.analysis.BuildResult.Key 0 0 0000000000000001 "+b+","+c+"\n"+
			b+" bonanza.model.analysis.ConfiguredTarget.Key 0 0 0000000000000002 "+c+","+e+"\n"+
			c+" bonanza.model.analysis.HttpFileContents.Key 0 0 0000000000000003 "+b+"\n"+
			d+" bonanza.model.analysis.ConfiguredTarget.Key 0 0 0000000000000004 "+e+"\n"+
			e+" bonanza.model.analysis.Override.Key 0 1 0000000000000005\n",
	), 0o644))

	outcomes, err := readTextGraph(path, kt)
	require.NoError(t, err)
	typeIndex := getTypeIndex(outcomes)
	require.Equal(t, 2, typeIndex)
	require.Equal(t, map[graphanalysis.Key][]graphanalysis.Key{
		1: {2, 3},
		2: {3, 5},
		3: nil,
		5: nil,
	}, func() map[graphanalysis.Key][]graphanalysis.Key {
		dependencies := map[graphanalysis.Key][]graphanalysis.Key{}
		for key, outcome := range outcomes.Keys {
			if len(outcome.Dependencies) > 0 {
				dependencies[key] = outcome.Dependencies
			} else {
				dependencies[key] = nil
			}
		}
		return dependencies
	}())
	require.Equal(t, uint64(0xbbbbbbbbbbbbbbbb), outcomes.Keys[2].KeyReferences[0])
	require.Equal(t, uint64(2), outcomes.Keys[2].ValueReference)
	require.Equal(t, "ConfiguredTarget", kt.getName(outcomes, typeIndex, 2))
	require.Equal(t, "HTTPFileContents", kt.getName(outcomes, typeIndex, 3))
}

func TestReadKeyWeights(t *testing.T) {
	path := filepath.Join(t.TempDir(), "weights.tsv")
	require.NoError(t, os.WriteFile(path, []byte(
		"# from a profile\n"+
			"*\t0.5\n"+
			"ConfiguredTarget\t2\t# 10 keys\n",
	), 0o644))
	weights, err := readKeyWeights(path)
	require.NoError(t, err)
	require.Equal(t, 2.0, weights.get("ConfiguredTarget"))
	require.Equal(t, 0.5, weights.get("Target"))

	require.NoError(t, os.WriteFile(path, []byte("ConfiguredTarget\t-1\n"), 0o644))
	_, err = readKeyWeights(path)
	require.Error(t, err)
}
