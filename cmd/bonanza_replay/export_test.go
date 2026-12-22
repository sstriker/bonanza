package main

import (
	"strings"
	"testing"

	"bonanza.build/pkg/model/evaluation/graphanalysis"

	"github.com/stretchr/testify/require"
)

func TestWriteGraph(t *testing.T) {
	kt, err := newKeyTypes()
	require.NoError(t, err)
	outcomes := newTypedOutcomes(t, kt, []typedKey{
		{"RawActionResult", nil},
		{"ActionResult", []graphanalysis.Key{1}},
		{"TargetActionResult", []graphanalysis.Key{1, 2}},
	})
	var b strings.Builder
	require.NoError(t, writeGraph(&b, kt, outcomes))
	require.Equal(t, ""+
		"0000000000000001 RawActionResult 0 \n"+
		"0000000000000002 ActionResult 1 0000000000000001\n"+
		"0000000000000003 TargetActionResult 2 0000000000000001,0000000000000002\n",
		b.String())
}
