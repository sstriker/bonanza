package build

import (
	"testing"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestGetRepoEnvironment(t *testing.T) {
	lookupEnv := func(name string) (string, bool) {
		if name == "CLIENT" {
			return "from client", true
		}
		return "", false
	}

	t.Run("Empty", func(t *testing.T) {
		environment, err := getRepoEnvironment(nil, lookupEnv)
		require.NoError(t, err)
		require.Empty(t, environment)
	})

	t.Run("Values", func(t *testing.T) {
		environment, err := getRepoEnvironment([]string{
			"A=1",
			"B=",
			"C=x=y",
			"A=2",
		}, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"A": "2",
			"B": "",
			"C": "x=y",
		}, environment)
	})

	t.Run("FromClientEnvironment", func(t *testing.T) {
		// Variables that are not set in the client's
		// environment are ignored, without affecting earlier
		// values.
		environment, err := getRepoEnvironment([]string{
			"CLIENT",
			"MISSING=1",
			"MISSING",
		}, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"CLIENT":  "from client",
			"MISSING": "1",
		}, environment)
	})

	t.Run("InvalidUTF8", func(t *testing.T) {
		_, err := getRepoEnvironment([]string{"A=\xff"}, lookupEnv)
		require.EqualError(t, err, "environment variable \"A\" is not valid UTF-8")
	})

	t.Run("EmptyName", func(t *testing.T) {
		_, err := getRepoEnvironment([]string{"=1"}, lookupEnv)
		require.EqualError(t, err, "environment variable name of \"=1\" is empty")
	})
}

func TestGetSecretVariables(t *testing.T) {
	lookupEnv := func(name string) (string, bool) {
		if name == "NPM_TOKEN" {
			return "e", true
		}
		return "", false
	}
	repoEnvironment := map[string]string{
		"API_KEY":      "a",
		"GITHUB_TOKEN": "b",
		"PATH":         "/bin",
	}

	t.Run("NoRepoPlatforms", func(t *testing.T) {
		// Values are only stored as part of repo platforms.
		variables, err := getSecretVariables(repoEnvironment, nil, nil, lookupEnv)
		require.NoError(t, err)
		require.Empty(t, variables)
	})

	t.Run("RepoPlatforms", func(t *testing.T) {
		// Variables that are propagated from --repo_env should
		// be reported once, and not under --repo_platform_env.
		// GITHUB_TOKEN is still propagated to one repo platform.
		// Variables that are not set are not stored.
		flags := []string{
			"linux=GITHUB_TOKEN=c=d",
			"linux=NPM_TOKEN",
			"linux=UNSET_TOKEN",
			"linux=HOME=/root",
		}
		repoPlatforms, err := getRepoPlatforms(
			repoPlatformFlags{
				names:       []string{"linux", "linux2"},
				environment: flags,
			},
			repoEnvironment,
			lookupEnv,
		)
		require.NoError(t, err)
		variables, err := getSecretVariables(repoEnvironment, repoPlatforms, flags, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, []secretVariable{
			{"--repo_env", "API_KEY"},
			{"--repo_env", "GITHUB_TOKEN"},
			{"--repo_platform_env of repo platform linux", "GITHUB_TOKEN"},
			{"--repo_platform_env of repo platform linux", "NPM_TOKEN"},
		}, variables)
	})

	t.Run("Overridden", func(t *testing.T) {
		// If every repo platform overrides a variable, the value
		// provided through --repo_env is not stored.
		variables, err := getSecretVariables(
			map[string]string{"API_KEY": "a"},
			[]repoPlatform{{name: path.MustNewComponent("linux")}},
			[]string{"linux=API_KEY=b"},
			lookupEnv,
		)
		require.NoError(t, err)
		require.Equal(t, []secretVariable{
			{"--repo_platform_env of repo platform linux", "API_KEY"},
		}, variables)
	})
}

func TestLooksLikeSecret(t *testing.T) {
	for _, name := range []string{"GITHUB_TOKEN", "AWS_SECRET_ACCESS_KEY", "npm_auth_token", "DB_PASSWD", "githubToken", "APIKEY", "GITHUB_ACCESSTOKEN", "ClientSecret"} {
		require.True(t, looksLikeSecret(name), name)
	}
	for _, name := range []string{"PATH", "HOME", "TOKENIZER_PATH", "KEYBOARD", "MONKEY", "CC", "SSH_KEY_PATH", "NETRC_FILE", "", "_"} {
		require.False(t, looksLikeSecret(name), name)
	}
}
