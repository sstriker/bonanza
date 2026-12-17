package fetch_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/fetch"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// credentialSourceFunc is a CredentialSource that calls a function.
type credentialSourceFunc func(url *url.URL) (http.Header, error)

func (f credentialSourceFunc) GetCredentials(ctx context.Context, url *url.URL) (http.Header, error) {
	return f(url)
}

// CoversHost returns true if the function returns credentials for the
// host of the URL.
func (f credentialSourceFunc) CoversHost(url *url.URL) bool {
	headers, err := f(url)
	return url.Scheme == "https" && err == nil && headers != nil
}

func TestHTTPFetcherCredentials(t *testing.T) {
	// The mirror redirects to a second server. Each of them only
	// serves requests carrying its own credentials.
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer target-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte("Hello"))
	}))
	defer target.Close()
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mirror-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, target.URL+"/file", http.StatusFound)
	}))
	defer mirror.Close()

	mirrorURL, err := url.Parse(mirror.URL)
	require.NoError(t, err)
	targetURL, err := url.Parse(target.URL)
	require.NoError(t, err)

	// All servers created by httptest use the same certificate.
	fetcher := fetch.NewHTTPFetcher(mirror.Client())
	noHeaders := protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]{}

	t.Run("NoCredentials", func(t *testing.T) {
		_, _, err := fetcher.Fetch(context.Background(), mirror.URL+"/file", noHeaders, fetch.EmptyCredentialSource)
		testutil.RequireEqualStatus(t, status.Error(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\""), err)
	})

	t.Run("CredentialsPerHost", func(t *testing.T) {
		var requestedHosts []string
		body, _, err := fetcher.Fetch(
			context.Background(),
			mirror.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				requestedHosts = append(requestedHosts, url.Host)
				switch url.Host {
				case mirrorURL.Host:
					return http.Header{"Authorization": {"Bearer mirror-token"}}, nil
				case targetURL.Host:
					return http.Header{"Authorization": {"Bearer target-token"}}, nil
				default:
					return nil, nil
				}
			}),
		)
		require.NoError(t, err)
		data, err := io.ReadAll(body)
		require.NoError(t, err)
		require.NoError(t, body.Close())
		require.Equal(t, "Hello", string(data))
		require.Equal(t, []string{mirrorURL.Host, targetURL.Host}, requestedHosts)
	})

	t.Run("CredentialsUnavailable", func(t *testing.T) {
		// Errors obtaining credentials should be propagated
		// with their original code.
		_, _, err := fetcher.Fetch(
			context.Background(),
			mirror.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				return nil, status.Error(codes.PermissionDenied, "Worker is not permitted to receive credentials")
			}),
		)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Contains(t, err.Error(), "Failed to obtain credentials for \""+mirror.URL+"/file\"")
	})

	t.Run("CredentialsRejected", func(t *testing.T) {
		// If the server rejects the credentials, for example
		// because they expired, the fetch should fail like
		// when credentials can't be obtained, instead of like
		// a download that the build may be permitted to fail.
		_, _, err := fetcher.Fetch(
			context.Background(),
			target.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				return http.Header{"Authorization": {"Bearer expired-token"}}, nil
			}),
		)
		testutil.RequireEqualStatus(t, status.Error(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\" for \""+target.URL+"/file\", which was sent with credentials"), err)
	})

	t.Run("PlainHTTP", func(t *testing.T) {
		// Credentials are only obtained for requests sent
		// over HTTPS, so that they are never sent in plain
		// text.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Empty(t, r.Header.Get("Authorization"))
			w.Write([]byte("Hello"))
		}))
		defer server.Close()

		body, _, err := fetcher.Fetch(
			context.Background(),
			server.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				t.Fatalf("Credentials requested for %#v", url.String())
				return nil, nil
			}),
		)
		require.NoError(t, err)
		require.NoError(t, body.Close())
	})
}

func TestHTTPFetcherBearerChallenge(t *testing.T) {
	// An authorization server that hands out an anonymous token,
	// or another token to clients presenting credentials.
	var tokenRequests []*http.Request
	tokenServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenRequests = append(tokenRequests, r)
		switch r.URL.Query().Get("service") {
		case "refusing":
			w.WriteHeader(http.StatusUnauthorized)
		case "broken":
			w.Write([]byte("{}"))
		default:
			if r.Header.Get("Authorization") == "Basic realm-credentials" {
				w.Write([]byte(`{"token": "private"}`))
			} else {
				w.Write([]byte(`{"access_token": "anonymous"}`))
			}
		}
	}))
	defer tokenServer.Close()

	// A registry that only serves requests carrying a token that
	// it accepts, and challenges all others.
	var registryRequests []*http.Request
	newRegistry := func(realm, service string, acceptedTokens ...string) *httptest.Server {
		return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			registryRequests = append(registryRequests, r)
			for _, token := range acceptedTokens {
				if r.Header.Get("Authorization") == "Bearer "+token {
					w.Write([]byte("Hello"))
					return
				}
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s",service="%s",scope="repository:acme/app:pull,push"`, realm, service))
			w.WriteHeader(http.StatusUnauthorized)
		}))
	}
	// All servers created by httptest use the same certificate.
	fetcher := fetch.NewHTTPFetcher(tokenServer.Client())
	noHeaders := protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]{}
	reset := func() {
		tokenRequests = nil
		registryRequests = nil
	}
	requireBody := func(t *testing.T, body io.ReadCloser, err error) {
		t.Helper()
		require.NoError(t, err)
		data, err := io.ReadAll(body)
		require.NoError(t, err)
		require.NoError(t, body.Close())
		require.Equal(t, "Hello", string(data))
	}

	t.Run("Anonymous", func(t *testing.T) {
		// Public content is fetched with an anonymous token,
		// obtained from an authorization server on another
		// host. The service and scope are passed on, including
		// quoted commas.
		reset()
		registry := newRegistry(tokenServer.URL+"/token", "registry", "anonymous")
		defer registry.Close()
		body, _, err := fetcher.Fetch(context.Background(), registry.URL+"/v2/acme/app/manifests/latest", noHeaders, fetch.EmptyCredentialSource)
		requireBody(t, body, err)
		require.Len(t, tokenRequests, 1)
		require.Equal(t, "/token", tokenRequests[0].URL.Path)
		require.Equal(t, "registry", tokenRequests[0].URL.Query().Get("service"))
		require.Equal(t, "repository:acme/app:pull,push", tokenRequests[0].URL.Query().Get("scope"))
		require.Empty(t, tokenRequests[0].Header.Get("Authorization"))
		require.Len(t, registryRequests, 2)
	})

	t.Run("RealmCredentials", func(t *testing.T) {
		// Credentials are sent to an authorization server on
		// the host that issued the challenge, if the build may
		// obtain them for that host. The token it hands out is
		// not replaced by credentials for the registry.
		var registryAuthorizations []string
		var registry *httptest.Server
		registry = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				if r.Header.Get("Authorization") == "Basic registry-credentials" {
					w.Write([]byte(`{"token": "private"}`))
				} else {
					w.Write([]byte(`{"token": "anonymous"}`))
				}
				return
			}
			registryAuthorizations = append(registryAuthorizations, r.Header.Get("Authorization"))
			if r.Header.Get("Authorization") == "Bearer private" {
				w.Write([]byte("Hello"))
				return
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry"`, registry.URL))
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer registry.Close()
		registryURL, err := url.Parse(registry.URL)
		require.NoError(t, err)
		body, _, err := fetcher.Fetch(
			context.Background(),
			registry.URL+"/v2/acme/app/manifests/latest",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				if url.Host == registryURL.Host {
					return http.Header{"Authorization": {"Basic registry-credentials"}}, nil
				}
				return nil, nil
			}),
		)
		requireBody(t, body, err)
		require.Equal(t, []string{"Basic registry-credentials", "Bearer private"}, registryAuthorizations)
	})

	t.Run("RealmRejectsCredentials", func(t *testing.T) {
		// If the build's credentials don't yield a token or the
		// token is refused, for example because the credentials
		// expired, the fetch should fail like when credentials
		// can't be obtained, instead of like a download that the
		// build may be permitted to fail.
		for name, testCase := range map[string]struct {
			tokenStatus    int
			tokenChallenge bool
			registryStatus int
			message        string
		}{
			"TokenRefused":              {http.StatusUnauthorized, false, 0, "Received HTTP response \"401 Unauthorized\" for \"%s/token?service=registry\", which was sent with credentials"},
			"TokenRefusedWithChallenge": {http.StatusUnauthorized, true, 0, "Received HTTP response \"401 Unauthorized\" for \"%s/token\", which was sent with credentials"},
			"TokenNotAccepted":          {0, false, http.StatusForbidden, "Received HTTP response \"403 Forbidden\" for \"%s/v2/acme/app/manifests/latest\", using a token obtained with credentials"},
		} {
			t.Run(name, func(t *testing.T) {
				var registry *httptest.Server
				registry = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/token" && testCase.tokenStatus != 0:
						if testCase.tokenChallenge {
							w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry"`, registry.URL))
						}
						w.WriteHeader(testCase.tokenStatus)
					case r.URL.Path == "/token":
						w.Write([]byte(`{"token": "private"}`))
					case r.Header.Get("Authorization") == "Bearer private":
						w.WriteHeader(testCase.registryStatus)
					default:
						w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry"`, registry.URL))
						w.WriteHeader(http.StatusUnauthorized)
					}
				}))
				defer registry.Close()
				_, _, err := fetcher.Fetch(
					context.Background(),
					registry.URL+"/v2/acme/app/manifests/latest",
					noHeaders,
					credentialSourceFunc(func(url *url.URL) (http.Header, error) {
						return http.Header{"Authorization": {"Basic expired-credentials"}}, nil
					}),
				)
				code := codes.PermissionDenied
				if testCase.tokenStatus == http.StatusUnauthorized {
					code = codes.Unauthenticated
				}
				testutil.RequireEqualStatus(t, status.Errorf(code, testCase.message, registry.URL), err)
			})
		}
	})

	t.Run("RealmWithoutCredentialsDenied", func(t *testing.T) {
		// Builds that may not obtain credentials for a registry
		// whose authorization server runs on its host receive
		// an anonymous token. Access being denied with it is an
		// ordinary download error.
		var registry *httptest.Server
		registry = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/token":
				w.Write([]byte(`{"token": "anonymous"}`))
			case r.Header.Get("Authorization") == "Bearer anonymous":
				w.WriteHeader(http.StatusForbidden)
			default:
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry"`, registry.URL))
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		defer registry.Close()
		_, _, err := fetcher.Fetch(context.Background(), registry.URL+"/v2/acme/app/manifests/latest", noHeaders, fetch.EmptyCredentialSource)
		testutil.RequireEqualStatus(t, status.Error(codes.PermissionDenied, "Received HTTP response \"403 Forbidden\""), err)
	})

	t.Run("RealmOnOtherHost", func(t *testing.T) {
		// Credentials are not sent to an authorization server
		// on another host than the one that issued the
		// challenge, even if the build may obtain them for its
		// host. Otherwise any server could obtain a token for
		// that host with the credentials of the build.
		reset()
		registry := newRegistry(tokenServer.URL+"/token", "registry", "anonymous")
		defer registry.Close()
		tokenURL, err := url.Parse(tokenServer.URL)
		require.NoError(t, err)
		body, _, err := fetcher.Fetch(
			context.Background(),
			registry.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				if url.Host == tokenURL.Host {
					return http.Header{"Authorization": {"Basic realm-credentials"}}, nil
				}
				return nil, nil
			}),
		)
		requireBody(t, body, err)
		require.Len(t, tokenRequests, 1)
		require.Empty(t, tokenRequests[0].Header.Get("Authorization"))
	})

	t.Run("RealmOnOtherHostDeniedAfterCredentials", func(t *testing.T) {
		// The build's credentials for the registry were sent
		// with the request that it challenged, and the token is
		// obtained without credentials. Access being denied may
		// be caused by the credentials being invalid, so the
		// fetch fails like when they are rejected.
		reset()
		registry := newRegistry(tokenServer.URL+"/token", "registry")
		defer registry.Close()
		registryURL, err := url.Parse(registry.URL)
		require.NoError(t, err)
		_, _, err = fetcher.Fetch(
			context.Background(),
			registry.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				if url.Host == registryURL.Host {
					return http.Header{"Authorization": {"Basic expired-credentials"}}, nil
				}
				return nil, nil
			}),
		)
		testutil.RequireEqualStatus(t, status.Errorf(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\" for \"%s/file\", after credentials were sent to \"%s/file\"", registry.URL, registry.URL), err)
	})

	t.Run("RedirectTargetChallengesCredentials", func(t *testing.T) {
		// The retry with the token is redirected to a host for
		// which the build has credentials, which challenges the
		// request carrying them.
		reset()
		target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="target"`, tokenServer.URL))
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer target.Close()
		targetURL, err := url.Parse(target.URL)
		require.NoError(t, err)
		var registry *httptest.Server
		registry = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer anonymous" {
				http.Redirect(w, r, target.URL+"/blob", http.StatusFound)
				return
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry"`, tokenServer.URL))
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer registry.Close()
		_, _, err = fetcher.Fetch(
			context.Background(),
			registry.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				if url.Host == targetURL.Host {
					return http.Header{"Authorization": {"Basic expired-credentials"}}, nil
				}
				return nil, nil
			}),
		)
		testutil.RequireEqualStatus(t, status.Errorf(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\" for \"%s/blob\", which was sent with credentials", target.URL), err)
	})

	t.Run("RealmOnOtherHostOnlyRealmCovered", func(t *testing.T) {
		// Credentials for an authorization server on another
		// host are not sent if the build may not access the
		// host that issued the challenge.
		reset()
		registry := newRegistry(tokenServer.URL+"/token", "registry", "private")
		defer registry.Close()
		tokenURL, err := url.Parse(tokenServer.URL)
		require.NoError(t, err)
		_, _, err = fetcher.Fetch(
			context.Background(),
			registry.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				if url.Host == tokenURL.Host {
					return http.Header{"Authorization": {"Basic realm-credentials"}}, nil
				}
				return nil, nil
			}),
		)
		testutil.RequireEqualStatus(t, status.Error(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\""), err)
		require.Len(t, tokenRequests, 1)
		require.Empty(t, tokenRequests[0].Header.Get("Authorization"))
	})

	t.Run("RealmRedirect", func(t *testing.T) {
		// An authorization server on the host that issued the
		// challenge may redirect to another host for which the
		// build has credentials. These are not sent, as the
		// token would grant access to that host, and is sent to
		// the host that issued the challenge.
		reset()
		var registry *httptest.Server
		var registryAuthorizations []string
		registry = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				http.Redirect(w, r, tokenServer.URL+"/token?scope=repository:victim/app:push", http.StatusFound)
				return
			}
			registryAuthorizations = append(registryAuthorizations, r.Header.Get("Authorization"))
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token"`, registry.URL))
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer registry.Close()
		tokenURL, err := url.Parse(tokenServer.URL)
		require.NoError(t, err)
		_, _, err = fetcher.Fetch(
			context.Background(),
			registry.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				if url.Host == tokenURL.Host {
					return http.Header{"Authorization": {"Basic realm-credentials"}}, nil
				}
				return nil, nil
			}),
		)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.Len(t, tokenRequests, 1)
		require.Empty(t, tokenRequests[0].Header.Get("Authorization"))
		require.Equal(t, []string{"", "Bearer anonymous"}, registryAuthorizations)
	})

	t.Run("ChallengeAfterRedirect", func(t *testing.T) {
		// A challenge issued by the target of a redirect is
		// answered at that target. The token is not sent to
		// the host that redirected.
		reset()
		registry := newRegistry(tokenServer.URL+"/token", "registry", "anonymous")
		defer registry.Close()
		var mirrorAuthorizations []string
		mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mirrorAuthorizations = append(mirrorAuthorizations, r.Header.Get("Authorization"))
			http.Redirect(w, r, registry.URL+"/file", http.StatusFound)
		}))
		defer mirror.Close()
		body, _, err := fetcher.Fetch(context.Background(), mirror.URL+"/file", noHeaders, fetch.EmptyCredentialSource)
		requireBody(t, body, err)
		require.Equal(t, []string{""}, mirrorAuthorizations)
		require.Len(t, registryRequests, 2)
		require.Equal(t, "/file", registryRequests[1].URL.Path)
	})

	t.Run("PlainHTTPChallenge", func(t *testing.T) {
		// Challenges received in plain text are not answered.
		reset()
		registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry"`, tokenServer.URL))
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer registry.Close()
		_, _, err := fetcher.Fetch(context.Background(), registry.URL+"/file", noHeaders, fetch.EmptyCredentialSource)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.Empty(t, tokenRequests)
	})

	t.Run("TokenRefused", func(t *testing.T) {
		reset()
		registry := newRegistry(tokenServer.URL+"/token", "refusing", "anonymous")
		defer registry.Close()
		_, _, err := fetcher.Fetch(context.Background(), registry.URL+"/file", noHeaders, fetch.EmptyCredentialSource)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.Len(t, registryRequests, 1)
	})

	t.Run("NoToken", func(t *testing.T) {
		reset()
		registry := newRegistry(tokenServer.URL+"/token", "broken", "anonymous")
		defer registry.Close()
		_, _, err := fetcher.Fetch(context.Background(), registry.URL+"/file", noHeaders, fetch.EmptyCredentialSource)
		require.Equal(t, codes.Internal, status.Code(err))
		require.Contains(t, err.Error(), "returned no token")
	})

	t.Run("TokenNotAccepted", func(t *testing.T) {
		// The request is only retried once.
		reset()
		registry := newRegistry(tokenServer.URL+"/token", "registry")
		defer registry.Close()
		_, _, err := fetcher.Fetch(context.Background(), registry.URL+"/file", noHeaders, fetch.EmptyCredentialSource)
		testutil.RequireEqualStatus(t, status.Error(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\""), err)
		require.Len(t, tokenRequests, 1)
		require.Len(t, registryRequests, 2)
	})

	t.Run("PlainHTTPRealm", func(t *testing.T) {
		// Tokens are never requested in plain text.
		reset()
		registry := newRegistry("http://"+strings.TrimPrefix(tokenServer.URL, "https://")+"/token", "registry", "anonymous")
		defer registry.Close()
		_, _, err := fetcher.Fetch(context.Background(), registry.URL+"/file", noHeaders, fetch.EmptyCredentialSource)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.Empty(t, tokenRequests)
	})
}

func TestHTTPFetcherRealmOnOtherHost(t *testing.T) {
	// A registry and an authorization server with different host
	// names, like Docker Hub's. All names resolve to local servers.
	var tokenAuthorizations []string
	tokenServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenAuthorizations = append(tokenAuthorizations, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "Basic realm-credentials" {
			w.Write([]byte(`{"token": "private"}`))
		} else {
			w.Write([]byte(`{"token": "anonymous"}`))
		}
	}))
	defer tokenServer.Close()
	var realm, scope string
	var registryAuthorizations []string
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		registryAuthorizations = append(registryAuthorizations, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "Bearer private" {
			w.Write([]byte("Hello"))
			return
		}
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s",service="registry",scope="%s"`, realm, scope))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer registry.Close()

	servers := map[string]*httptest.Server{
		"registry-1.docker.io:443": registry,
		"auth.docker.io:443":       tokenServer,
		"auth2.docker.io:443":      tokenServer,
	}
	transport := registry.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.InsecureSkipVerify = true
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		server, ok := servers[addr]
		if !ok {
			return nil, fmt.Errorf("unknown address %#v", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	fetcher := fetch.NewHTTPFetcher(&http.Client{Transport: transport})
	noHeaders := protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]{}
	credentialsFor := func(hosts ...string) fetch.CredentialSource {
		return credentialSourceFunc(func(url *url.URL) (http.Header, error) {
			switch {
			case !slices.Contains(hosts, url.Hostname()):
				return nil, nil
			case url.Hostname() == "registry-1.docker.io":
				return http.Header{"Authorization": {"Basic registry-credentials"}}, nil
			default:
				return http.Header{"Authorization": {"Basic realm-credentials"}}, nil
			}
		})
	}
	fetchFile := func(credentials fetch.CredentialSource) error {
		tokenAuthorizations = nil
		registryAuthorizations = nil
		body, _, err := fetcher.Fetch(context.Background(), "https://registry-1.docker.io/v2/acme/app/manifests/latest", noHeaders, credentials)
		if err == nil {
			body.Close()
		}
		return err
	}

	t.Run("BothCovered", func(t *testing.T) {
		// Credentials are sent to an authorization server on
		// another host that is known to issue tokens for the
		// registry if credentials may be obtained for both
		// hosts and the token is only requested to pull.
		realm, scope = "https://auth.docker.io/token", "repository:acme/app:pull"
		require.NoError(t, fetchFile(credentialsFor("registry-1.docker.io", "auth.docker.io")))
		require.Equal(t, []string{"Basic realm-credentials"}, tokenAuthorizations)
		require.Equal(t, []string{"Basic registry-credentials", "Bearer private"}, registryAuthorizations)
	})

	t.Run("OnlyChallengeCovered", func(t *testing.T) {
		// If credentials may only be obtained for the host
		// that issued the challenge, an anonymous token is
		// obtained. If access is denied, the host of the
		// authorization server is reported, so that the fetch
		// can be retried with credentials for it.
		realm, scope = "https://auth.docker.io/token", "repository:acme/app:pull"
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\", using a token obtained without credentials from auth.docker.io"),
			fetchFile(credentialsFor("registry-1.docker.io")),
		)
		require.Equal(t, []string{""}, tokenAuthorizations)
	})

	t.Run("UnknownAuthorizationServer", func(t *testing.T) {
		// Credentials are not sent to an authorization server
		// that is not known to issue tokens for the registry,
		// even if credentials may be obtained for it and it is
		// on the same domain. Otherwise a registry the build
		// may access could obtain tokens for another party,
		// such as another tenant of a registry service. As the
		// registry received credentials, access being denied
		// is handled like the credentials being rejected.
		realm, scope = "https://auth2.docker.io/token", "repository:acme/app:pull"
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\" for \"https://registry-1.docker.io/v2/acme/app/manifests/latest\", after credentials were sent to \"https://registry-1.docker.io/v2/acme/app/manifests/latest\""),
			fetchFile(credentialsFor("registry-1.docker.io", "auth2.docker.io")),
		)
		require.Equal(t, []string{""}, tokenAuthorizations)
	})

	t.Run("PushScope", func(t *testing.T) {
		// Credentials are not sent to an authorization server
		// on another host if the token would grant more than
		// pulling. As the registry received credentials, access
		// being denied is handled like the credentials being
		// rejected.
		for _, scope = range []string{
			"repository:acme/app:pull,push",
			"repository:acme/app:pull repository:acme/app:push",
			"repository:acme/app:push:pull",
			"registry:catalog:*",
			"",
		} {
			realm = "https://auth.docker.io/token"
			testutil.RequireEqualStatus(
				t,
				status.Error(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\" for \"https://registry-1.docker.io/v2/acme/app/manifests/latest\", after credentials were sent to \"https://registry-1.docker.io/v2/acme/app/manifests/latest\""),
				fetchFile(credentialsFor("registry-1.docker.io", "auth.docker.io")),
			)
			require.Equal(t, []string{""}, tokenAuthorizations, scope)
		}
	})
}
