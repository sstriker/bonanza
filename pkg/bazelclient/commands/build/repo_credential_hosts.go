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
	rule  string
	hosts []string
}

// parseCredentialHosts converts a comma separated list of host names
// to a list that is in lower case, sorted and unique.
func parseCredentialHosts(flagName, flag, value string) ([]string, error) {
	hosts := map[string]struct{}{}
	for _, host := range strings.Split(value, ",") {
		if host == "" {
			continue
		}
		if strings.ContainsAny(host, "/:@=") {
			return nil, fmt.Errorf("--%s=%s: %#v is not a host name", flagName, flag, host)
		}
		hosts[strings.ToLower(host)] = struct{}{}
	}
	return slices.Sorted(maps.Keys(hosts)), nil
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
	hostsByRule := map[string][]string{}
	for _, flag := range flags {
		// Hosts can't contain "=", so any "=" follows a rule.
		separator := max(strings.IndexByte(flag, '='), 0)
		rule, value := flag[:separator], strings.TrimPrefix(flag[separator:], "=")
		hosts, err := parseCredentialHosts("repo_credential_hosts", flag, value)
		if err != nil {
			return repoCredentialHosts{}, err
		}
		if rule == "" {
			credentialHosts.defaultHosts = hosts
			continue
		}
		if _, err := label.NewStarlarkIdentifier(rule); err != nil {
			// Normalize canonical Starlark identifiers, so
			// that they match the ones used by the build.
			canonicalStarlarkIdentifier, err := label.NewCanonicalStarlarkIdentifier(rule)
			if err != nil {
				return repoCredentialHosts{}, fmt.Errorf("--repo_credential_hosts=%s: %#v is neither the name nor the canonical Starlark identifier of a module extension or repository rule", flag, rule)
			}
			rule = canonicalStarlarkIdentifier.String()
		}
		hostsByRule[rule] = hosts
	}

	for _, rule := range slices.Sorted(maps.Keys(hostsByRule)) {
		credentialHosts.entries = append(credentialHosts.entries, repoCredentialHostsEntry{
			rule:  rule,
			hosts: hostsByRule[rule],
		})
	}
	return credentialHosts, nil
}
