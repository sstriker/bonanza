package build

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"bonanza.build/pkg/label"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// repoStrategy holds the repo platforms on which module extensions and
// repository rules are evaluated, as provided through --repo_strategy.
type repoStrategy struct {
	// The name of the repo platform on which module extensions and
	// repository rules are evaluated for which no entry is present.
	// If nil, no default is set.
	defaultRepoPlatformName *path.Component
	entries                 []repoStrategyEntry
}

type repoStrategyEntry struct {
	// The name of the module extension or repository rule.
	starlarkIdentifier label.StarlarkIdentifier
	repoPlatformName   path.Component
}

// getRepoStrategy converts the values of --repo_strategy, of shape
// [<rule>=]<platform>, to a list of entries that is sorted by name of
// the module extension or repository rule.
//
// Values are interpreted the way Bazel interprets the ones of
// --strategy: they are split at the first "=", and if a rule is
// provided multiple times, the last value wins. Rules that the build
// doesn't use are accepted, while repo platforms that are not declared
// are not.
//
// Unlike --strategy, a value without a rule sets the default, for
// which Bazel has --spawn_strategy, and a single repo platform is
// provided instead of a list. Unless a value without a rule is
// provided, there is no default.
func getRepoStrategy(flags []string, repoPlatforms []repoPlatform) (repoStrategy, error) {
	repoPlatformNames := make([]path.Component, 0, len(repoPlatforms))
	for _, repoPlatform := range repoPlatforms {
		repoPlatformNames = append(repoPlatformNames, repoPlatform.name)
	}

	var strategy repoStrategy
	repoPlatformNamesByRule := map[label.StarlarkIdentifier]path.Component{}
	for _, flag := range flags {
		// Bazel treats values starting with "=" as ones that
		// don't have a key.
		separator := max(strings.IndexByte(flag, '='), 0)
		rule, repoPlatformNameStr := flag[:separator], strings.TrimPrefix(flag[separator:], "=")
		repoPlatformName, ok := path.NewComponent(repoPlatformNameStr)
		if !ok || !slices.Contains(repoPlatformNames, repoPlatformName) {
			return repoStrategy{}, fmt.Errorf("--repo_strategy=%s: repo platform %#v is not declared through --repo_platform, which declares %q", flag, repoPlatformNameStr, repoPlatformNames)
		}
		if rule == "" {
			strategy.defaultRepoPlatformName = &repoPlatformName
			continue
		}
		starlarkIdentifier, err := label.NewStarlarkIdentifier(rule)
		if err != nil {
			return repoStrategy{}, fmt.Errorf("--repo_strategy=%s: %#v is not the name of a module extension or repository rule: %w", flag, rule, err)
		}
		repoPlatformNamesByRule[starlarkIdentifier] = repoPlatformName
	}

	for _, starlarkIdentifier := range slices.SortedFunc(
		maps.Keys(repoPlatformNamesByRule),
		func(a, b label.StarlarkIdentifier) int { return strings.Compare(a.String(), b.String()) },
	) {
		strategy.entries = append(strategy.entries, repoStrategyEntry{
			starlarkIdentifier: starlarkIdentifier,
			repoPlatformName:   repoPlatformNamesByRule[starlarkIdentifier],
		})
	}
	return strategy, nil
}
