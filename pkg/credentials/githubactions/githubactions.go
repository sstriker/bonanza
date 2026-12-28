// Package githubactions implements a credential helper that lets
// bonanza_bazel identify itself to a credential service using the
// OpenID Connect token of the GitHub Actions job in which it runs.
package githubactions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// CredentialServiceEnvironmentVariable names the environment
	// variable containing the URI of the credential service, being
	// the value of bonanza_bazel's --credential_service. Tokens are
	// only returned for this URI, and are requested with this URI as
	// their audience.
	CredentialServiceEnvironmentVariable = "BONANZA_CREDENTIAL_SERVICE"

	// Environment variables that GitHub Actions sets for jobs that
	// have the "id-token: write" permission.
	requestURLEnvironmentVariable   = "ACTIONS_ID_TOKEN_REQUEST_URL"
	requestTokenEnvironmentVariable = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"
)

type getCredentialsRequest struct {
	URI string `json:"uri"`
}

type getCredentialsResponse struct {
	Headers map[string][]string `json:"headers,omitempty"`
	Expires string              `json:"expires,omitempty"`
}

// Run the credential helper, implementing the "get" command of the
// Credential Helper Specification. For the URI of the credential
// service it requests an OpenID Connect token from GitHub, having the
// URI as its audience, and returns it as an "Authorization: Bearer"
// header. For any other URI it returns no headers, so that the token
// is never sent anywhere else.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, getenv func(string) string, client *http.Client) error {
	if len(args) != 1 || args[0] != "get" {
		return errors.New("usage: bonanza_github_actions_credential_helper get < request.json")
	}
	var request getCredentialsRequest
	if err := json.NewDecoder(stdin).Decode(&request); err != nil {
		return fmt.Errorf("invalid request: %w", err)
	}
	credentialService := getenv(CredentialServiceEnvironmentVariable)
	if credentialService == "" {
		return fmt.Errorf("environment variable %s is not set", CredentialServiceEnvironmentVariable)
	}

	var response getCredentialsResponse
	if request.URI == credentialService {
		token, expires, err := getIDToken(ctx, getenv, client, credentialService)
		if err != nil {
			return err
		}
		response.Headers = map[string][]string{
			"Authorization": {"Bearer " + token},
		}
		if !expires.IsZero() {
			response.Expires = expires.UTC().Format(time.RFC3339)
		}
	}
	return json.NewEncoder(stdout).Encode(&response)
}

// getIDToken requests an OpenID Connect token for the job from GitHub,
// having a given audience.
func getIDToken(ctx context.Context, getenv func(string) string, client *http.Client, audience string) (string, time.Time, error) {
	requestURL, requestToken := getenv(requestURLEnvironmentVariable), getenv(requestTokenEnvironmentVariable)
	if requestURL == "" || requestToken == "" {
		return "", time.Time{}, fmt.Errorf("environment variables %s and %s are not set, meaning that the job lacks the \"id-token: write\" permission", requestURLEnvironmentVariable, requestTokenEnvironmentVariable)
	}
	parsedURL, err := url.Parse(requestURL)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("invalid %s: %w", requestURLEnvironmentVariable, err)
	}
	query := parsedURL.Query()
	query.Set("audience", audience)
	parsedURL.RawQuery = query.Encode()

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return "", time.Time{}, err
	}
	httpRequest.Header.Set("Authorization", "Bearer "+requestToken)
	httpResponse, err := client.Do(httpRequest)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to request token: %w", err)
	}
	defer httpResponse.Body.Close()
	if httpResponse.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("failed to request token: received HTTP response %#v", httpResponse.Status)
	}
	var tokenResponse struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(httpResponse.Body).Decode(&tokenResponse); err != nil {
		return "", time.Time{}, fmt.Errorf("invalid token response: %w", err)
	}
	if tokenResponse.Value == "" {
		return "", time.Time{}, errors.New("token response contains no token")
	}
	return tokenResponse.Value, getExpirationTime(tokenResponse.Value), nil
}

// getExpirationTime returns the expiration time of a JSON Web Token,
// so that the client doesn't cache it for longer than it is valid. The
// signature is not checked, as the credential service does that. The
// zero time is returned if the token has no expiration time.
func getExpirationTime(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}
