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
	keyTypes := map[string]keytypes.KeyType{}
	for _, kt := range keytypes.KeyTypes {
		keyTypes[kt.Name] = kt
	}
	require.Equal(t, (model_analysis_pb.HttpFileContents_KeyView{}).Type(), keyTypes["HTTPFileContents"].Type)
	require.Equal(t, (model_analysis_pb.SourceTree_KeyView{}).Type(), keyTypes["SourceTree"].Type)
	require.True(t, keyTypes["SourceTree"].IsTree)
	require.False(t, keyTypes["SourceTree"].IsFootprintLeaf)
	require.True(t, keyTypes["FilesInPackage"].IsFootprintLeaf)
	require.False(t, keyTypes["Package"].IsFootprintLeaf)
	require.Equal(t, keytypes.Lookup, keyTypes["ActionResult"].LookupKind)
	require.Equal(t, keytypes.NotLookup, keyTypes["RawActionResult"].LookupKind)
	require.Equal(t, keytypes.LookupPerKey, keyTypes["SourceTree"].LookupKind)
	require.True(t, keyTypes["RawActionResult"].IsImpure)
	require.False(t, keyTypes["ActionResult"].IsImpure)
	require.True(t, slices.IsSortedFunc(keytypes.KeyTypes, func(a, b keytypes.KeyType) int {
		return strings.Compare(a.Name, b.Name)
	}))
}
