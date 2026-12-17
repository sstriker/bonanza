package build

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// repoCredentialHosts holds the hosts for which commands of module
// extensions and repository rules may obtain credentials, as provided
// through --repo_credential_hosts.
type repoCredentialHosts struct {
	defaultHosts []string
	entries      []repoCredentialHostsEntry
}

type repoCredentialHostsEntry struct {
	// Either the name or the canonical Starlark identifier of a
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
// Rules are matched like those of --repo_strategy. If a rule is
// provided multiple times, the last value wins. Lists of hosts are not
// merged, and an empty list gives a rule no hosts.
func getRepoCredentialHosts(flags []string) (repoCredentialHosts, error) {
	var credentialHosts repoCredentialHosts
	hostsByRule := map[string][]string{}
	for _, flag := range flags {
		rule, value := splitRepoRuleFlag(flag)
		hosts, err := parseCredentialHosts("repo_credential_hosts", flag, value)
		if err != nil {
			return repoCredentialHosts{}, err
		}
		if rule == "" {
			credentialHosts.defaultHosts = hosts
			continue
		}
		rule, err = normalizeRepoRule("repo_credential_hosts", flag, rule)
		if err != nil {
			return repoCredentialHosts{}, err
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
