package keytypes_test

import (
	"slices"
	"strings"
	"testing"

	"bonanza.build/pkg/model/analysis/keytypes"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"
)

func TestKeyTypes(t *testing.T) {
	i := slices.IndexFunc(keytypes.KeyTypes, func(kt keytypes.KeyType) bool { return kt.Name == "HTTPFileContents" })
	require.NotEqual(t, -1, i)
	require.Equal(t, (model_analysis_pb.HttpFileContents_KeyView{}).Type(), keytypes.KeyTypes[i].Type)

	isLookup := map[string]keytypes.IsLookup{}
	for _, kt := range keytypes.KeyTypes {
		isLookup[kt.Name] = kt.IsLookup
	}
	require.Equal(t, keytypes.Lookup, isLookup["ActionResult"])
	require.Equal(t, keytypes.NotLookup, isLookup["RawActionResult"])
	require.Equal(t, keytypes.LookupPerKey, isLookup["SourceTree"])
	require.True(t, slices.IsSortedFunc(keytypes.KeyTypes, func(a, b keytypes.KeyType) int {
		return strings.Compare(a.Name, b.Name)
	}))
}
