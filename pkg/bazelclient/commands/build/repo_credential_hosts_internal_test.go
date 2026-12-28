package build

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetRepoCredentialHosts(t *testing.T) {
	t.Run("NoFlags", func(t *testing.T) {
		// Without flags, commands may not obtain credentials
		// for any host.
		credentialHosts, err := getRepoCredentialHosts(nil)
		require.NoError(t, err)
		require.Equal(t, repoCredentialHosts{}, credentialHosts)
	})

	t.Run("Rules", func(t *testing.T) {
		// Hosts are converted to lower case, sorted and made
		// unique. Entries are sorted by rule, and identifiers
		// are normalized. The last value for a rule wins, and
		// an empty list gives a rule no hosts.
		credentialHosts, err := getRepoCredentialHosts([]string{
			"github.com",
			"git_repository=GitHub.com,git.example.org,github.com",
			"@@rules_foo+//pkg:pkg%oci_pull=registry.example.org",
			"http_archive=pkg.example.org",
			"http_archive=",
			"=Example.com",
		})
		require.NoError(t, err)
		require.Equal(t, repoCredentialHosts{
			defaultHosts: []string{"example.com"},
			entries: []repoCredentialHostsEntry{
				{rule: "@@rules_foo+//pkg%oci_pull", isCanonicalStarlarkIdentifier: true, hosts: []string{"registry.example.org"}},
				{rule: "git_repository", hosts: []string{"git.example.org", "github.com"}},
				{rule: "http_archive"},
			},
		}, credentialHosts)
	})

	t.Run("RuleContainingEquals", func(t *testing.T) {
		// Labels may contain "=", while hosts can't.
		credentialHosts, err := getRepoCredentialHosts([]string{
			"@@rules_foo+//:a=b.bzl%oci_pull=registry.example.org",
		})
		require.NoError(t, err)
		require.Equal(t, repoCredentialHosts{
			entries: []repoCredentialHostsEntry{
				{rule: "@@rules_foo+//:a=b.bzl%oci_pull", isCanonicalStarlarkIdentifier: true, hosts: []string{"registry.example.org"}},
			},
		}, credentialHosts)
	})

	t.Run("InvalidRule", func(t *testing.T) {
		_, err := getRepoCredentialHosts([]string{"@@foo//:bar=github.com"})
		require.EqualError(t, err, "--repo_credential_hosts=@@foo//:bar=github.com: \"@@foo//:bar\" is neither the name nor the canonical Starlark identifier of a module extension or repository rule")
	})

	t.Run("InvalidHost", func(t *testing.T) {
		_, err := getRepoCredentialHosts([]string{"git_repository=https://github.com"})
		require.EqualError(t, err, "--repo_credential_hosts=git_repository=https://github.com: \"https://github.com\" is not an ASCII host name")
	})
}
