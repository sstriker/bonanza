package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRewriteRepoPlatformSymlinkTarget(t *testing.T) {
	for _, testCase := range []struct {
		target    string
		depth     uint32
		newTarget string
		changed   bool
	}{
		// Relative targets that don't escape the root directory
		// should be left alone.
		{"foo", 0, "foo", false},
		{"../foo", 1, "../foo", false},
		{"../../bin/foo", 3, "../../bin/foo", false},
		{"a/../../b", 1, "a/../../b", false},

		// Absolute targets should be made relative to the root
		// directory.
		{"/etc/alternatives/java", 0, "etc/alternatives/java", true},
		{"/etc/alternatives/java", 3, "../../../etc/alternatives/java", true},
		{"/", 0, ".", true},
		{"/", 2, "../..", true},

		// As "/.." resolves to "/", leading ".." components
		// escaping the root directory should be dropped.
		{"../../foo", 1, "../foo", true},
		{"../..", 0, ".", true},
		{"/../foo", 2, "../../foo", true},
	} {
		newTarget, changed := rewriteRepoPlatformSymlinkTarget(testCase.target, testCase.depth)
		require.Equal(t, testCase.newTarget, newTarget, testCase)
		require.Equal(t, testCase.changed, changed, testCase)
	}
}
