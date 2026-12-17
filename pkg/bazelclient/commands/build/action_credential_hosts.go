package build

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

type actionCredentialHostsEntry struct {
	mnemonic string
	hosts    []string
}

// getActionCredentialHosts converts the values of
// --action_credential_hosts, of shape <mnemonic>=<host>[,<host>...],
// to a list of entries that is sorted by mnemonic. If a mnemonic is
// provided multiple times, the last value wins.
func getActionCredentialHosts(flags []string) ([]actionCredentialHostsEntry, error) {
	hostsByMnemonic := map[string][]string{}
	for _, flag := range flags {
		mnemonic, value, ok := strings.Cut(flag, "=")
		if !ok || mnemonic == "" {
			return nil, fmt.Errorf("--action_credential_hosts=%s: value is not of shape <mnemonic>=<host>[,<host>...]", flag)
		}
		hosts, err := parseCredentialHosts("action_credential_hosts", flag, value)
		if err != nil {
			return nil, err
		}
		hostsByMnemonic[mnemonic] = hosts
	}

	var entries []actionCredentialHostsEntry
	for _, mnemonic := range slices.Sorted(maps.Keys(hostsByMnemonic)) {
		entries = append(entries, actionCredentialHostsEntry{
			mnemonic: mnemonic,
			hosts:    hostsByMnemonic[mnemonic],
		})
	}
	return entries, nil
}
