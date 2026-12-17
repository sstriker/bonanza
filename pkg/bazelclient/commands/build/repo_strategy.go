package build

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"bonanza.build/pkg/label"
)

// noneRepoPlatformName is the name of the built-in repo platform that
// has no workers and no operating system.
const noneRepoPlatformName = "none"

var bareRuleNameRegexp = regexp.MustCompile(`^[a-zA-Z_]\w*$`)

// repoStrategy holds the repo platforms on which module extensions and
// repository rules are evaluated, as provided through --repo_strategy.
type repoStrategy struct {
	defaultRepoPlatformName string
	entries                 []repoStrategyEntry
}

type repoStrategyEntry struct {
	// Either the name or the canonical Starlark identifier of a
	// module extension or repository rule.
	rule             string
	repoPlatformName string
}

// splitRepoRuleFlag splits the value of a flag of shape
// [<rule>=]<value> into the rule and the value. Values are split the
// way Bazel splits the ones of --strategy: at the first "=". Values
// starting with "=" don't have a rule.
func splitRepoRuleFlag(flag string) (string, string) {
	separator := max(strings.IndexByte(flag, '='), 0)
	return flag[:separator], strings.TrimPrefix(flag[separator:], "=")
}

// normalizeRepoRule checks that a rule provided to a flag of shape
// [<rule>=]<value> is either the name or the canonical Starlark
// identifier of a module extension or repository rule. Identifiers are
// normalized, so that they match the ones of module extensions and
// repository rules that are evaluated by the build.
func normalizeRepoRule(flagName, flag, rule string) (string, error) {
	if bareRuleNameRegexp.MatchString(rule) {
		return rule, nil
	}
	identifier, err := label.NewCanonicalStarlarkIdentifier(rule)
	if err != nil {
		return "", fmt.Errorf("--%s=%s: %#v is neither the name nor the canonical Starlark identifier of a module extension or repository rule", flagName, flag, rule)
	}
	return identifier.String(), nil
}

// getRepoStrategy converts the values of --repo_strategy, of shape
// [<rule>=]<platform>, to a list of entries that is sorted by rule.
//
// Values are interpreted the way Bazel interprets the ones of
// --strategy: they are split at the first "=", and if a rule is
// provided multiple times, the last value wins. Rules that the build
// doesn't use are accepted, while repo platforms that don't exist are
// not.
//
// Unlike --strategy, a value without a rule sets the default, for
// which Bazel has --spawn_strategy, and a single repo platform is
// provided instead of a list.
func getRepoStrategy(flags []string, repoPlatforms []repoPlatform) (repoStrategy, error) {
	repoPlatformNames := make([]string, 0, len(repoPlatforms)+1)
	for _, repoPlatform := range repoPlatforms {
		repoPlatformNames = append(repoPlatformNames, repoPlatform.name)
	}
	repoPlatformNames = append(repoPlatformNames, noneRepoPlatformName)
	slices.Sort(repoPlatformNames)

	strategy := repoStrategy{defaultRepoPlatformName: defaultRepoPlatformName}
	repoPlatformNamesByRule := map[string]string{}
	for _, flag := range flags {
		rule, repoPlatformName := splitRepoRuleFlag(flag)
		if !slices.Contains(repoPlatformNames, repoPlatformName) {
			return repoStrategy{}, fmt.Errorf("--repo_strategy=%s: %#v is not a repo platform, valid values are: %s", flag, repoPlatformName, strings.Join(repoPlatformNames, ", "))
		}
		if rule == "" {
			strategy.defaultRepoPlatformName = repoPlatformName
			continue
		}
		rule, err := normalizeRepoRule("repo_strategy", flag, rule)
		if err != nil {
			return repoStrategy{}, err
		}
		repoPlatformNamesByRule[rule] = repoPlatformName
	}

	for rule, repoPlatformName := range repoPlatformNamesByRule {
		strategy.entries = append(strategy.entries, repoStrategyEntry{
			rule:             rule,
			repoPlatformName: repoPlatformName,
		})
	}
	slices.SortFunc(strategy.entries, func(a, b repoStrategyEntry) int {
		return strings.Compare(a.rule, b.rule)
	})
	return strategy, nil
}
