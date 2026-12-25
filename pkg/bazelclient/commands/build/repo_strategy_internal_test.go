package build

import (
	"testing"

	"bonanza.build/pkg/label"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestGetRepoStrategy(t *testing.T) {
	repoPlatforms := []repoPlatform{{name: path.MustNewComponent("linux")}, {name: path.MustNewComponent("macos")}, {name: path.MustNewComponent("windows host")}}
	macOS := path.MustNewComponent("macos")
	newEntry := func(rule, repoPlatformName string) repoStrategyEntry {
		return repoStrategyEntry{
			starlarkIdentifier: util.Must(label.NewStarlarkIdentifier(rule)),
			repoPlatformName:   path.MustNewComponent(repoPlatformName),
		}
	}

	t.Run("NoFlags", func(t *testing.T) {
		// There is no default, not even if a repo platform
		// named "default" is declared.
		for _, repoPlatforms := range [][]repoPlatform{nil, repoPlatforms, {{name: path.MustNewComponent("default")}}} {
			strategy, err := getRepoStrategy(nil, repoPlatforms)
			require.NoError(t, err)
			require.Equal(t, repoStrategy{}, strategy)
		}
	})

	t.Run("Default", func(t *testing.T) {
		// Values without a rule set the default. Like Bazel,
		// values starting with "=" don't have a rule either.
		for _, flags := range [][]string{
			{"macos"},
			{"linux", "macos"},
			{"=macos"},
		} {
			strategy, err := getRepoStrategy(flags, repoPlatforms)
			require.NoError(t, err)
			require.Equal(t, repoStrategy{defaultRepoPlatformName: &macOS}, strategy)
		}
	})

	t.Run("Rules", func(t *testing.T) {
		// Entries are sorted by rule.
		strategy, err := getRepoStrategy([]string{
			"macos",
			"http_archive=windows host",
			"git_repository=linux",
			"_impl=macos",
		}, repoPlatforms)
		require.NoError(t, err)
		require.Equal(t, repoStrategy{
			defaultRepoPlatformName: &macOS,
			entries: []repoStrategyEntry{
				newEntry("_impl", "macos"),
				newEntry("git_repository", "linux"),
				newEntry("http_archive", "windows host"),
			},
		}, strategy)
	})

	t.Run("LastWins", func(t *testing.T) {
		// Like Bazel's --strategy, the last value that is
		// provided for a rule wins.
		strategy, err := getRepoStrategy([]string{
			"git_repository=linux",
			"http_archive=linux",
			"git_repository=windows host",
			"git_repository=macos",
		}, repoPlatforms)
		require.NoError(t, err)
		require.Equal(t, repoStrategy{
			entries: []repoStrategyEntry{
				newEntry("git_repository", "macos"),
				newEntry("http_archive", "linux"),
			},
		}, strategy)
	})

	t.Run("RepoPlatformNotDeclared", func(t *testing.T) {
		// Like Bazel, which rejects unknown strategies. "default"
		// has no special meaning either.
		for _, testCase := range []struct {
			flag          string
			repoPlatforms []repoPlatform
			err           string
		}{
			{"git_repository=freebsd", repoPlatforms, "--repo_strategy=git_repository=freebsd: repo platform \"freebsd\" is not declared through --repo_platform, which declares [\"linux\" \"macos\" \"windows host\"]"},
			{"freebsd", repoPlatforms, "--repo_strategy=freebsd: repo platform \"freebsd\" is not declared through --repo_platform, which declares [\"linux\" \"macos\" \"windows host\"]"},
			{"default", nil, "--repo_strategy=default: repo platform \"default\" is not declared through --repo_platform, which declares []"},
			// Like Bazel, values are split at the first "=".
			{"git_repository=linux=macos", repoPlatforms, "--repo_strategy=git_repository=linux=macos: repo platform \"linux=macos\" is not declared through --repo_platform, which declares [\"linux\" \"macos\" \"windows host\"]"},
			// Unlike Bazel, a single repo platform is provided.
			{"git_repository=linux,macos", repoPlatforms, "--repo_strategy=git_repository=linux,macos: repo platform \"linux,macos\" is not declared through --repo_platform, which declares [\"linux\" \"macos\" \"windows host\"]"},
			// Names that are not pathname components can't
			// be declared.
			{"git_repository=", repoPlatforms, "--repo_strategy=git_repository=: repo platform \"\" is not declared through --repo_platform, which declares [\"linux\" \"macos\" \"windows host\"]"},
		} {
			_, err := getRepoStrategy([]string{testCase.flag}, testCase.repoPlatforms)
			require.EqualError(t, err, testCase.err)
		}
	})

	t.Run("InvalidRule", func(t *testing.T) {
		// Only names are accepted, as there are no guarantees
		// on how repos are named.
		for _, rule := range []string{
			"git-repository",
			"//tools/build_defs/repo:git.bzl%git_repository",
			"@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository",
		} {
			_, err := getRepoStrategy([]string{rule + "=linux"}, repoPlatforms)
			require.ErrorContains(t, err, "is not the name of a module extension or repository rule", rule)
		}
	})
}
