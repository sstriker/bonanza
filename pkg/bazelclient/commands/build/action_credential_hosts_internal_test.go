package build

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetActionCredentialHosts(t *testing.T) {
	t.Run("Valid", func(t *testing.T) {
		entries, err := getActionCredentialHosts([]string{
			"SignBinary=KMS.example.org,time.example.org",
			"OCIPush=registry.example.org",
			"OCIPush=registry.example.org,mirror.example.org",
		})
		require.NoError(t, err)
		require.Equal(t, []actionCredentialHostsEntry{
			{mnemonic: "OCIPush", hosts: []string{"mirror.example.org", "registry.example.org"}},
			{mnemonic: "SignBinary", hosts: []string{"kms.example.org", "time.example.org"}},
		}, entries)
	})

	t.Run("NoMnemonic", func(t *testing.T) {
		// Unlike --repo_credential_hosts, there is no default.
		for _, flag := range []string{"github.com", "=github.com"} {
			_, err := getActionCredentialHosts([]string{flag})
			require.EqualError(t, err, "--action_credential_hosts="+flag+": value is not of shape <mnemonic>=<host>[,<host>...]")
		}
	})
}
