package filesystem_test

import (
	"testing"

	model_filesystem "bonanza.build/pkg/model/filesystem"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestEscapementCountingScopeWalker(t *testing.T) {
	for _, testCase := range []struct {
		path          string
		levels        *uint32
		leadingLevels uint32
	}{
		{".", new(uint32(0)), 0},
		{"a/b", new(uint32(0)), 0},
		{"../..", new(uint32(2)), 2},
		{"../../a/b", new(uint32(2)), 2},
		{"/a", nil, 0},
		{"a/../b", nil, 0},
		{"../a/../b", nil, 1},
	} {
		escapementCounter := model_filesystem.NewEscapementCountingScopeWalker()
		require.NoError(t, path.Resolve(path.UNIXFormat.NewParser(testCase.path), escapementCounter))
		require.Equal(t, testCase.levels, escapementCounter.GetLevels(), testCase.path)
		require.Equal(t, testCase.leadingLevels, escapementCounter.GetLeadingLevels(), testCase.path)
	}
}
