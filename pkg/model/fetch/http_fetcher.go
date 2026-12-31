package fetch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	bonanza_credentials "bonanza.build/pkg/credentials"
	"bonanza.build/pkg/encoding/protorecord"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type httpFetcher struct {
	client *http.Client
}

// NewHTTPFetcher creates a Fetcher that is capable of fetching files
// via HTTP and HTTPS. The Transport of the client must be set.
func NewHTTPFetcher(client *http.Client) Fetcher {
	return &httpFetcher{
		client: client,
	}
}

func (f *httpFetcher) Fetch(ctx context.Context, url string, headers protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView], credentials CredentialSource) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to create HTTP request")
	}
	for entry := range headers.Values() {
		req.Header.Set(entry.GetName(), entry.GetValue())
	}
	return f.fetchRequest(req, credentials)
}

// fetchRequest sends an HTTP request, answering a token challenge of a
// registry if one is received, and returns the body of the response.
func (f *httpFetcher) fetchRequest(req *http.Request, credentials CredentialSource) (io.ReadCloser, int64, error) {
	ctx := req.Context()

	// Obtain credentials for each request that is sent, including
	// requests that follow redirects, as each of them may be sent
	// to a different host.
	client := *f.client
	client.Transport = &credentialAddingRoundTripper{
		base:        f.client.Transport,
		credentials: credentials,
	}
	resp, err := doRequest(&client, req)
	if err != nil {
		return nil, 0, err
	}

	// Registries of container images and Helm charts answer
	// requests without a token with a challenge, also for public
	// content. Obtain a token from the authorization server it
	// names, as Docker clients do, and retry once at the URL that
	// issued the challenge. Only challenges received over HTTPS are
	// answered, and the token is only sent to the host that issued
	// the challenge. The token is never stored.
	if resp.StatusCode == http.StatusUnauthorized && resp.Request.URL.Scheme == "https" {
		if challenge, ok := parseBearerChallenge(resp.Header.Values("WWW-Authenticate")); ok {
			resp.Body.Close()
			challengeURL := resp.Request.URL

			// Only send credentials to the authorization
			// server if it runs on the host that issued the
			// challenge. Otherwise only send them if the build
			// may access both hosts, the authorization server
			// is known to issue tokens for the registry, such
			// as auth.docker.io for registry-1.docker.io, and
			// the token is only requested to pull. A registry
			// can thus not obtain a token for another party
			// with the credentials of the build, even if both
			// are on the same domain, as is the case for
			// container registry services. Credentials are
			// only sent for the host of the authorization
			// server, also if it redirects. They are never
			// sent to hosts whose names contain non-ASCII
			// characters.
			challengeHost, challengeHostOK := canonicalHost(challengeURL)
			realmHost, realmHostOK := canonicalHost(challenge.realm)
			realmHostWithoutCredentials := ""
			sendCredentials := false
			if challengeHostOK && realmHostOK && realmHost == challengeHost {
				sendCredentials = true
			} else if credentials.CoversHost(challengeURL) &&
				isKnownAuthorizationServer(challengeURL, challenge.realm) &&
				isPullOnlyScope(challenge.scope) {
				if credentials.CoversHost(challenge.realm) {
					sendCredentials = true
				} else {
					// Report the host of the
					// authorization server if access
					// is denied, so that the fetch
					// can be retried with credentials
					// for it, if the build may access
					// it.
					realmHostWithoutCredentials = realmHost
				}
			}
			tokenClient := f.client
			if sendCredentials {
				clientWithCredentials := *f.client
				clientWithCredentials.Transport = &credentialAddingRoundTripper{
					base: f.client.Transport,
					credentials: singleHostCredentialSource{
						base: credentials,
						host: realmHost,
					},
				}
				tokenClient = &clientWithCredentials
			}
			// If the build may obtain credentials for the
			// authorization server, the token depends on
			// them. Access being denied then means that the
			// credentials don't grant it, so the fetch fails
			// like when a server rejects credentials.
			tokenUsesCredentials := sendCredentials && credentials.CoversHost(challenge.realm)
			token, err := getBearerToken(ctx, tokenClient, challenge)
			if err != nil {
				var accessDenied accessDeniedError
				if errors.As(err, &accessDenied) {
					if tokenUsesCredentials {
						return nil, 0, credentialsRejectedError{err: status.Errorf(accessDeniedGRPCCode(accessDenied.statusCode), "Received HTTP response %#v for %#v, which was sent with credentials", accessDenied.status, challenge.realm.String())}
					}
					accessDenied.realmHostWithoutCredentials = realmHostWithoutCredentials
					return nil, 0, accessDenied
				}
				return nil, 0, err
			}

			retryReq, err := http.NewRequestWithContext(ctx, http.MethodGet, challengeURL.String(), nil)
			if err != nil {
				return nil, 0, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to create HTTP request")
			}
			retryReq.Header = req.Header.Clone()
			clientWithToken := client
			clientWithToken.Transport = &tokenAddingRoundTripper{
				base:  client.Transport,
				host:  challengeHost,
				token: token,
			}
			resp, err = doRequest(&clientWithToken, retryReq)
			if err != nil {
				return nil, 0, err
			}
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				resp.Body.Close()
				code := accessDeniedGRPCCode(resp.StatusCode)
				if tokenUsesCredentials {
					return nil, 0, credentialsRejectedError{err: status.Errorf(code, "Received HTTP response %#v for %#v, using a token obtained with credentials", resp.Status, resp.Request.URL.String())}
				}
				// If the retry was redirected to a
				// host that the build has credentials
				// for, the request carried them, and the
				// host challenged it.
				if respHost, ok := canonicalHost(resp.Request.URL); ok && respHost != challengeHost && credentials.CoversHost(resp.Request.URL) {
					return nil, 0, credentialsRejectedError{err: status.Errorf(code, "Received HTTP response %#v for %#v, which was sent with credentials", resp.Status, resp.Request.URL.String())}
				}
				// If the build has credentials for the
				// registry, the request that it
				// challenged carried them. Whether access
				// is denied then depends on whether they
				// are valid, unless no credentials were
				// obtained for its known authorization
				// server, which the error names.
				if realmHostWithoutCredentials == "" && credentials.CoversHost(challengeURL) {
					return nil, 0, credentialsRejectedError{err: status.Errorf(code, "Received HTTP response %#v for %#v, after credentials were sent to %#v", resp.Status, resp.Request.URL.String(), challengeURL.String())}
				}
				return nil, 0, accessDeniedError{
					statusCode:                  resp.StatusCode,
					status:                      resp.Status,
					realmHostWithoutCredentials: realmHostWithoutCredentials,
				}
			}
		}
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, resp.ContentLength, nil
	case http.StatusNotFound:
		return nil, 0, status.Error(codes.NotFound, "File not found")
	case http.StatusUnauthorized, http.StatusForbidden:
		resp.Body.Close()
		return nil, 0, accessDeniedError{statusCode: resp.StatusCode, status: resp.Status}
	default:
		return nil, 0, status.Errorf(codes.Internal, "Received unexpected HTTP response %#v", resp.Status)
	}
}

// doRequest sends an HTTP request, converting errors to gRPC statuses.
func doRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		var credentialsErr credentialsError
		if errors.As(err, &credentialsErr) {
			return nil, credentialsErr
		}
		var credentialsRejectedErr credentialsRejectedError
		if errors.As(err, &credentialsRejectedErr) {
			return nil, credentialsRejectedErr
		}
		return nil, util.StatusWrapfWithCode(err, codes.Internal, "Failed to download file %#v", req.URL.String())
	}
	return resp, nil
}

// bearerChallenge contains the parameters of a "Bearer" challenge in
// a WWW-Authenticate header, as used by the token authentication of
// the OCI distribution specification.
type bearerChallenge struct {
	realm   *url.URL
	service string
	scope   string
}

// parseBearerChallenge parses the first "Bearer" challenge in the
// WWW-Authenticate headers of a response. Only challenges whose realm
// is an HTTPS URL are accepted, so that tokens are never requested in
// plain text.
func parseBearerChallenge(values []string) (bearerChallenge, bool) {
	for _, value := range values {
		scheme, parameters, _ := strings.Cut(strings.TrimSpace(value), " ")
		if !strings.EqualFold(scheme, "Bearer") {
			continue
		}
		var challenge bearerChallenge
		for name, value := range parseAuthParameters(parameters) {
			switch strings.ToLower(name) {
			case "realm":
				realm, err := url.Parse(value)
				if err != nil || realm.Scheme != "https" || realm.Host == "" {
					return bearerChallenge{}, false
				}
				challenge.realm = realm
			case "service":
				challenge.service = value
			case "scope":
				challenge.scope = value
			}
		}
		return challenge, challenge.realm != nil
	}
	return bearerChallenge{}, false
}

// parseAuthParameters parses the comma separated auth-params of a
// challenge (RFC 9110, section 11.2), whose values may be quoted
// strings containing commas.
func parseAuthParameters(s string) map[string]string {
	parameters := map[string]string{}
	for {
		s = strings.TrimLeft(s, " \t,")
		name, rest, ok := strings.Cut(s, "=")
		if !ok {
			return parameters
		}
		name = strings.TrimSpace(name)
		rest = strings.TrimLeft(rest, " \t")
		var value strings.Builder
		if strings.HasPrefix(rest, "\"") {
			i := 1
			for ; i < len(rest) && rest[i] != '"'; i++ {
				if rest[i] == '\\' && i+1 < len(rest) {
					i++
				}
				value.WriteByte(rest[i])
			}
			s = rest[min(i+1, len(rest)):]
		} else {
			token, remainder, _ := strings.Cut(rest, ",")
			value.WriteString(strings.TrimSpace(token))
			s = remainder
		}
		parameters[name] = value.String()
	}
}

// maximumTokenResponseSizeBytes limits the size of the response of an
// authorization server that is read.
const maximumTokenResponseSizeBytes = 1 << 20

// getBearerToken obtains a token from the authorization server named
// by a challenge. Credentials are only sent to the authorization
// server if the provided client is configured to obtain them for its
// host.
func getBearerToken(ctx context.Context, client *http.Client, challenge bearerChallenge) (string, error) {
	tokenURL := *challenge.realm
	query := tokenURL.Query()
	if challenge.service != "" {
		query.Set("service", challenge.service)
	}
	if challenge.scope != "" {
		query.Set("scope", challenge.scope)
	}
	tokenURL.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL.String(), nil)
	if err != nil {
		return "", util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to create token request")
	}
	resp, err := doRequest(client, req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", accessDeniedError{statusCode: resp.StatusCode, status: resp.Status}
		}
		return "", status.Errorf(codes.Internal, "Authorization server %#v responded with %#v", challenge.realm.Host, resp.Status)
	}
	var tokenResponse struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maximumTokenResponseSizeBytes)).Decode(&tokenResponse); err != nil {
		return "", util.StatusWrapfWithCode(err, codes.Internal, "Invalid response of authorization server %#v", challenge.realm.Host)
	}
	if tokenResponse.Token != "" {
		return tokenResponse.Token, nil
	}
	if tokenResponse.AccessToken != "" {
		return tokenResponse.AccessToken, nil
	}
	return "", status.Errorf(codes.Internal, "Authorization server %#v returned no token", challenge.realm.Host)
}

// accessDeniedError is returned by httpFetcher if the server responds
// with HTTP 401 or 403. Such errors are reported with gRPC status codes
// UNAUTHENTICATED and PERMISSION_DENIED in the result of the fetch, so
// that the builder can explain how to provide credentials. Failures to
// obtain credentials from the credential service are not reported this
// way.
type accessDeniedError struct {
	statusCode int
	status     string

	// The host of an authorization server for which no
	// credentials were obtained, while they were obtained for
	// the host that challenged the fetcher to obtain a token.
	realmHostWithoutCredentials string
}

func (e accessDeniedError) GRPCStatus() *status.Status {
	code := accessDeniedGRPCCode(e.statusCode)
	if e.realmHostWithoutCredentials != "" {
		return status.Newf(code, "Received HTTP response %#v, using a token obtained without credentials from %s", e.status, e.realmHostWithoutCredentials)
	}
	return status.Newf(code, "Received HTTP response %#v", e.status)
}

func (e accessDeniedError) Error() string {
	return e.GRPCStatus().Err().Error()
}

// accessDeniedGRPCCode returns the gRPC status code that corresponds to an
// HTTP status code of 401 or 403.
func accessDeniedGRPCCode(statusCode int) codes.Code {
	if statusCode == http.StatusUnauthorized {
		return codes.Unauthenticated
	}
	return codes.PermissionDenied
}

// credentialsError is returned by credentialAddingRoundTripper if
// credentials cannot be obtained. It allows the error to be
// distinguished from transport errors, so that its code is preserved
// and the execution fails instead of other URLs being tried: the result
// would depend on the availability of the credential service, while
// being cached under the keys of builds that have access to the host.
type credentialsError struct {
	err error
}

func (e credentialsError) GRPCStatus() *status.Status {
	return status.Convert(e.err)
}

func (e credentialsError) Error() string {
	return e.GRPCStatus().Err().Error()
}

// credentialsRejectedError is returned by credentialAddingRoundTripper
// if a server responds with HTTP 401 or 403 to a request that was sent
// with credentials, for example because they expired. Like in Bazel,
// other URLs are tried. Unlike Bazel, if none provides the file, the
// execution fails instead of returning a result, even if the build
// permits the download to fail, as the result would depend on whether
// the credentials were valid.
type credentialsRejectedError struct {
	err error
}

func (e credentialsRejectedError) GRPCStatus() *status.Status {
	return status.Convert(e.err)
}

func (e credentialsRejectedError) Error() string {
	return e.GRPCStatus().Err().Error()
}

// credentialAddingRoundTripper adds credentials to each request that
// is sent through it. Credentials are only obtained for requests sent
// over HTTPS, also after a redirect, so that they are never sent in
// plain text.
type credentialAddingRoundTripper struct {
	base        http.RoundTripper
	credentials CredentialSource
}

func (rt *credentialAddingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// Requests that already carry a token obtained by answering a
	// challenge keep it. Such tokens are only added by
	// tokenAddingRoundTripper, to HTTPS requests to the host that
	// issued the challenge.
	if req.URL.Scheme != "https" || req.Header.Get("Authorization") != "" {
		return rt.base.RoundTrip(req)
	}
	headers, err := rt.credentials.GetCredentials(req.Context(), req.URL)
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, credentialsError{err: util.StatusWrapf(err, "Failed to obtain credentials for %#v", req.URL.String())}
	}
	if len(headers) == 0 {
		return rt.base.RoundTrip(req)
	}

	// Round trippers may not modify the request they are provided,
	// so add the headers to a copy.
	req = req.Clone(req.Context())
	for name, values := range headers {
		req.Header[http.CanonicalHeaderKey(name)] = values
	}
	resp, err := rt.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		// Registries challenge requests without a token to
		// obtain one, also if they carry credentials. Let
		// Fetch() answer the challenge.
		if _, ok := parseBearerChallenge(resp.Header.Values("WWW-Authenticate")); ok && resp.StatusCode == http.StatusUnauthorized {
			return resp, nil
		}

		// The server rejected the credentials, for example
		// because they expired.
		resp.Body.Close()
		return nil, credentialsRejectedError{err: status.Errorf(accessDeniedGRPCCode(resp.StatusCode), "Received HTTP response %#v for %#v, which was sent with credentials", resp.Status, req.URL.String())}
	}
	return resp, nil
}

// tokenAddingRoundTripper adds a token obtained by answering a
// challenge to requests sent to the host that issued the challenge
// over HTTPS. Requests to other hosts, including ones that follow
// redirects, and requests in plain text don't receive it.
type tokenAddingRoundTripper struct {
	base  http.RoundTripper
	host  string
	token string
}

func (rt *tokenAddingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// TODO: Registries whose host names contain non-ASCII
	// characters don't get the anonymous token reused.
	if host, ok := canonicalHost(req.URL); ok && req.URL.Scheme == "https" && host == rt.host {
		// Round trippers may not modify the request they are
		// provided, so add the header to a copy.
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+rt.token)
	}
	return rt.base.RoundTrip(req)
}

// canonicalHost returns the host and port of an HTTPS URL in lower
// case, leaving out the default port. False is returned if the host
// name contains non-ASCII characters, as it may then refer to another
// host than its lower-cased form.
func canonicalHost(u *url.URL) (string, bool) {
	host, ok := bonanza_credentials.CanonicalHost(u.Hostname())
	if !ok {
		return "", false
	}
	if port := u.Port(); port != "" && port != "443" {
		return net.JoinHostPort(host, port), true
	}
	return host, true
}

// singleHostCredentialSource only provides credentials for a single
// host. It is used to obtain tokens from an authorization server, so
// that redirects to other hosts don't receive credentials.
type singleHostCredentialSource struct {
	base CredentialSource
	host string
}

func (cs singleHostCredentialSource) CoversHost(url *url.URL) bool {
	host, ok := canonicalHost(url)
	return ok && url.Scheme == "https" && host == cs.host && cs.base.CoversHost(url)
}

func (cs singleHostCredentialSource) GetCredentials(ctx context.Context, url *url.URL) (http.Header, error) {
	if host, ok := canonicalHost(url); !ok || url.Scheme != "https" || host != cs.host {
		return nil, nil
	}
	return cs.base.GetCredentials(ctx, url)
}

// knownAuthorizationServers contains the hosts of authorization servers
// that issue tokens for registries on other hosts, operated by the same
// party.
var knownAuthorizationServers = map[string]string{
	"registry-1.docker.io": "auth.docker.io",
	"registry.gitlab.com":  "gitlab.com",
}

// GetKnownAuthorizationServer returns the host of the authorization
// server that is known to issue tokens for a registry on another host,
// if any. Hosts are in lower case, without a port. The fetcher only
// sends credentials to an authorization server that runs on another
// host than the registry if it is listed here, so that builders can
// request access to it before fetching.
func GetKnownAuthorizationServer(registryHost string) (string, bool) {
	authorizationServer, ok := knownAuthorizationServers[registryHost]
	return authorizationServer, ok
}

// isKnownAuthorizationServer returns true if the realm of a challenge
// issued by a registry is known to issue tokens for it.
func isKnownAuthorizationServer(registry, realm *url.URL) bool {
	registryHost, registryHostOK := canonicalHost(registry)
	realmHost, realmHostOK := canonicalHost(realm)
	authorizationServer, ok := knownAuthorizationServers[registryHost]
	return registryHostOK && realmHostOK && ok && realmHost == authorizationServer
}

// isPullOnlyScope returns true if the scope of a token challenge only
// requests permission to pull from repositories, such as
// "repository:library/ubuntu:pull".
func isPullOnlyScope(scope string) bool {
	scopes := strings.Split(scope, " ")
	for _, s := range scopes {
		fields := strings.Split(s, ":")
		if len(fields) != 3 || fields[0] != "repository" || fields[1] == "" || fields[2] != "pull" {
			return false
		}
	}
	return true
}
