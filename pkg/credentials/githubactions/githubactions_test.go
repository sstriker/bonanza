package githubactions_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bonanza.build/pkg/credentials/githubactions"

	"github.com/stretchr/testify/require"
)

func TestRun(t *testing.T) {
	// A token whose payload only contains an expiration time.
	token := "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1700000000}`)) + ".signature"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer request-token", r.Header.Get("Authorization"))
		require.Equal(t, "grpcs://credentials.example.org:443", r.URL.Query().Get("audience"))
		require.Equal(t, "1", r.URL.Query().Get("api-version"))
		w.Write([]byte(`{"value":"` + token + `"}`))
	}))
	defer server.Close()

	env := map[string]string{
		"ACTIONS_ID_TOKEN_REQUEST_URL":   server.URL + "/token?api-version=1",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": "request-token",
		"BONANZA_CREDENTIAL_SERVICE":     "grpcs://credentials.example.org:443",
	}
	run := func(env map[string]string, args []string, request string) (string, error) {
		var stdout bytes.Buffer
		err := githubactions.Run(context.Background(), args, strings.NewReader(request), &stdout, func(name string) string { return env[name] }, server.Client())
		return stdout.String(), err
	}

	t.Run("CredentialService", func(t *testing.T) {
		// The token is returned for the credential service,
		// together with its expiration time.
		output, err := run(env, []string{"get"}, `{"uri":"grpcs://credentials.example.org:443"}`)
		require.NoError(t, err)
		require.JSONEq(t, `{"headers":{"Authorization":["Bearer `+token+`"]},"expires":"2023-11-14T22:13:20Z"}`, output)
	})

	t.Run("OtherURI", func(t *testing.T) {
		// The token is never sent anywhere else.
		output, err := run(env, []string{"get"}, `{"uri":"grpcs://cache.example.org:443"}`)
		require.NoError(t, err)
		require.JSONEq(t, `{}`, output)
	})

	t.Run("NoPermission", func(t *testing.T) {
		// Jobs without "id-token: write" can't obtain tokens.
		_, err := run(map[string]string{
			"BONANZA_CREDENTIAL_SERVICE": "grpcs://credentials.example.org:443",
		}, []string{"get"}, `{"uri":"grpcs://credentials.example.org:443"}`)
		require.EqualError(t, err, "environment variables ACTIONS_ID_TOKEN_REQUEST_URL and ACTIONS_ID_TOKEN_REQUEST_TOKEN are not set, meaning that the job lacks the \"id-token: write\" permission")
	})

	t.Run("NoCredentialService", func(t *testing.T) {
		_, err := run(map[string]string{}, []string{"get"}, `{"uri":"grpcs://credentials.example.org:443"}`)
		require.EqualError(t, err, "environment variable BONANZA_CREDENTIAL_SERVICE is not set")
	})

	t.Run("Usage", func(t *testing.T) {
		_, err := run(env, nil, "")
		require.EqualError(t, err, "usage: bonanza_github_actions_credential_helper get < request.json")
	})
}
