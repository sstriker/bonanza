package build

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetRepoHostAccessForbiddenRepositoryRuleIdentifiers(t *testing.T) {
	t.Run("Empty", func(t *testing.T) {
		identifiers, err := getRepoHostAccessForbiddenRepositoryRuleIdentifiers(nil)
		require.NoError(t, err)
		require.Empty(t, identifiers)
	})

	t.Run("SortedAndUnique", func(t *testing.T) {
		// The build specification requires identifiers to be
		// sorted and unique, so that they can be looked up
		// using a binary search.
		identifiers, err := getRepoHostAccessForbiddenRepositoryRuleIdentifiers([]string{
			"@@bazel_tools+//tools/build_defs/repo:http.bzl%http_file",
			"@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository",
			"@@bazel_tools+//tools/build_defs/repo:http.bzl%http_archive",
			"@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository",
		})
		require.NoError(t, err)
		require.Equal(t, []string{
			"@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository",
			"@@bazel_tools+//tools/build_defs/repo:http.bzl%http_archive",
			"@@bazel_tools+//tools/build_defs/repo:http.bzl%http_file",
		}, identifiers)
	})

	t.Run("Normalized", func(t *testing.T) {
		// Identifiers should be stored in the same form as the
		// ones of the repository rules they need to match,
		// meaning redundant target names are removed. Spelling
		// them differently should not yield duplicates.
		identifiers, err := getRepoHostAccessForbiddenRepositoryRuleIdentifiers([]string{
			"@@rules_foo+//foo.bzl:foo.bzl%foo_repository",
			"@@rules_foo+//foo.bzl%foo_repository",
		})
		require.NoError(t, err)
		require.Equal(t, []string{
			"@@rules_foo+//foo.bzl%foo_repository",
		}, identifiers)
	})

	t.Run("ApparentLabel", func(t *testing.T) {
		// Identifiers must be canonical, as the client cannot
		// resolve apparent repo names.
		_, err := getRepoHostAccessForbiddenRepositoryRuleIdentifiers([]string{
			"@rules_java//x.bzl%y",
		})
		require.ErrorContains(t, err, "identifier \"@rules_java//x.bzl%y\": canonical Starlark identifier must match ")
	})

	t.Run("MissingIdentifier", func(t *testing.T) {
		_, err := getRepoHostAccessForbiddenRepositoryRuleIdentifiers([]string{
			"@@bazel_tools+//tools/build_defs/repo:http.bzl%http_archive",
			"@@bazel_tools+//tools/build_defs/repo:http.bzl",
		})
		require.ErrorContains(t, err, "identifier \"@@bazel_tools+//tools/build_defs/repo:http.bzl\": canonical Starlark identifier must match ")
	})
}
