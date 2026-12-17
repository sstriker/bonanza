package fetch_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
