package build

import (
	"fmt"
	"slices"

	"bonanza.build/pkg/label"
)

// getRepoHostAccessForbiddenRepositoryRuleIdentifiers converts the
// values of --repo_forbid_host_access to a sorted list of canonical
// Starlark identifiers of repository rules without duplicates. The
// identifiers are normalized, so that they match the ones of
// repository rules that are evaluated by the build.
func getRepoHostAccessForbiddenRepositoryRuleIdentifiers(flags []string) ([]string, error) {
	identifiers := make([]string, 0, len(flags))
	for _, flag := range flags {
		identifier, err := label.NewCanonicalStarlarkIdentifier(flag)
		if err != nil {
			return nil, fmt.Errorf("identifier %#v: %w", flag, err)
		}
		identifiers = append(identifiers, identifier.String())
	}
	slices.Sort(identifiers)
	return slices.Compact(identifiers), nil
}
