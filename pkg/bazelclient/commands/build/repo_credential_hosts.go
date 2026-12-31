package build

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"bonanza.build/pkg/label"
)

// repoCredentialHosts holds the hosts for which commands of module
// extensions and repository rules may obtain credentials, as provided
// through --repo_credential_hosts.
type repoCredentialHosts struct {
	defaultHosts []string
	entries      []repoCredentialHostsEntry
}

type repoCredentialHostsEntry struct {
	// Either the name or the canonical Starlark identifier of the
	// module extension or repository rule.
	rule                          string
	isCanonicalStarlarkIdentifier bool
	hosts                         []string
}

// getRepoCredentialHosts converts the values of
// --repo_credential_hosts, of shape [<rule>=]<host>[,<host>...], to a
// list of entries that is sorted by rule.
//
// Rules are either names, which any module may declare, or canonical
// Starlark identifiers, which refer to a single module extension or
// repository rule. Values starting with "=" don't have a rule. If a
// rule is provided multiple times, the last value wins. Lists of hosts
// are not merged, and an empty list gives a rule no hosts.
func getRepoCredentialHosts(flags []string) (repoCredentialHosts, error) {
	var credentialHosts repoCredentialHosts
	entriesByRule := map[string]repoCredentialHostsEntry{}
	for _, flag := range flags {
		// Hosts can't contain "=", while labels can, so the
		// last "=" follows the rule.
		separator := max(strings.LastIndexByte(flag, '='), 0)
		rule, value := flag[:separator], strings.TrimPrefix(flag[separator:], "=")
		hosts, err := parseCredentialHosts("repo_credential_hosts", flag, value)
		if err != nil {
			return repoCredentialHosts{}, err
		}
		if rule == "" {
			credentialHosts.defaultHosts = hosts
			continue
		}
		entry := repoCredentialHostsEntry{rule: rule, hosts: hosts}
		if _, err := label.NewStarlarkIdentifier(rule); err != nil {
			// Normalize canonical Starlark identifiers, so
			// that they match the ones used by the build.
			canonicalStarlarkIdentifier, err := label.NewCanonicalStarlarkIdentifier(rule)
			if err != nil {
				return repoCredentialHosts{}, fmt.Errorf("--repo_credential_hosts=%s: %#v is neither the name nor the canonical Starlark identifier of a module extension or repository rule", flag, rule)
			}
			entry.rule = canonicalStarlarkIdentifier.String()
			entry.isCanonicalStarlarkIdentifier = true
		}
		entriesByRule[entry.rule] = entry
	}

	for _, rule := range slices.Sorted(maps.Keys(entriesByRule)) {
		credentialHosts.entries = append(credentialHosts.entries, entriesByRule[rule])
	}
	return credentialHosts, nil
}
