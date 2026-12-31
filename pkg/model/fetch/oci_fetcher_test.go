package fetch_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_fetch "bonanza.build/pkg/model/fetch"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const testOCIContents = "contents"

var testOCIDigest = func() string {
	digest := sha256.Sum256([]byte(testOCIContents))
	return "sha256:" + hex.EncodeToString(digest[:])
}()

// testOCIRegistry is an HTTPS server that serves a single manifest
// and a single blob, optionally behind a token.
type testOCIRegistry struct {
	server        *httptest.Server
	host          string
	realmHost     string
	repository    string
	requireToken  bool
	statusCode    int
	contents      string
	tokenRequests atomic.Int32
	requests      atomic.Int32
	lastAccept    atomic.Value
	authorization atomic.Value
}

func newTestOCIRegistry(t *testing.T, repository string) *testOCIRegistry {
	r := &testOCIRegistry{repository: repository, statusCode: http.StatusOK, contents: testOCIContents}
	r.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			r.tokenRequests.Add(1)
			if req.URL.Query().Get("scope") != "repository:"+r.repository+":pull" || req.URL.Query().Get("service") != "test-registry" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Write([]byte(`{"token": "secret"}`))
		case "/v2/" + r.repository + "/manifests/" + testOCIDigest, "/v2/" + r.repository + "/blobs/" + testOCIDigest:
			r.requests.Add(1)
			r.authorization.Store(req.Header.Get("Authorization"))
			if r.requireToken && req.Header.Get("Authorization") != "Bearer secret" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+r.realmHost+`/token",service="test-registry",scope="repository:`+r.repository+`:pull"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			r.lastAccept.Store(req.Header.Get("Accept"))
			w.WriteHeader(r.statusCode)
			w.Write([]byte(r.contents))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(r.server.Close)
	r.host = strings.TrimPrefix(r.server.URL, "https://")
	r.realmHost = r.host
	return r
}

// testOCIClient returns an HTTP client that trusts the certificates of
// all provided registries.
func testOCIClient(registries ...*testOCIRegistry) *http.Client {
	transport := registries[0].server.Client().Transport.(*http.Transport).Clone()
	for _, r := range registries[1:] {
		transport.TLSClientConfig.RootCAs.AddCert(r.server.Certificate())
	}
	return &http.Client{Transport: transport}
}

func fetchAll(t *testing.T, fetcher model_fetch.Fetcher, rawURL string, credentials model_fetch.CredentialSource) (string, error) {
	body, _, err := fetcher.Fetch(t.Context(), rawURL, protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]{}, credentials)
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	return string(data), err
}

func TestOCIFetcher(t *testing.T) {
	t.Run("InvalidURLs", func(t *testing.T) {
		fetcher := model_fetch.NewOCIFetcher(nil, http.DefaultClient)
		for _, rawURL := range []string{
			"oci:///library/ubuntu/blobs/" + testOCIDigest,
			"oci://registry.example.com/library/ubuntu/blobs/latest",
			"oci://registry.example.com/library/ubuntu/blobs/sha256:0123",
			"oci://registry.example.com/library/ubuntu/tags/" + testOCIDigest,
			"oci://registry.example.com/blobs/" + testOCIDigest,
			"oci://registry.example.com/library//ubuntu/blobs/" + testOCIDigest,
			"oci://registry.example.com/library/../blobs/" + testOCIDigest,
			"oci://registry.example.com/library/ubuntu/blobs/" + testOCIDigest + "?x=y",
		} {
			_, err := fetchAll(t, fetcher, rawURL, model_fetch.EmptyCredentialSource)
			require.Equal(t, codes.InvalidArgument, status.Code(err), rawURL)
		}
	})

	t.Run("ManifestWithToken", func(t *testing.T) {
		// Registries that require a token should be accessed
		// with a token obtained from the realm. Tokens are not
		// retained, so every fetch requests one.
		registry := newTestOCIRegistry(t, "library/ubuntu")
		registry.requireToken = true
		fetcher := model_fetch.NewOCIFetcher(nil, testOCIClient(registry))
		for i := 0; i < 2; i++ {
			data, err := fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/manifests/"+testOCIDigest, model_fetch.EmptyCredentialSource)
			require.NoError(t, err)
			require.Equal(t, testOCIContents, data)
		}
		require.Equal(t, int32(2), registry.tokenRequests.Load())
		require.Contains(t, registry.lastAccept.Load(), "application/vnd.oci.image.index.v1+json")
	})

	t.Run("BlobWithoutToken", func(t *testing.T) {
		registry := newTestOCIRegistry(t, "p/img")
		fetcher := model_fetch.NewOCIFetcher(nil, testOCIClient(registry))
		data, err := fetchAll(t, fetcher, "oci://"+registry.host+"/p/img/blobs/"+testOCIDigest, model_fetch.EmptyCredentialSource)
		require.NoError(t, err)
		require.Equal(t, testOCIContents, data)
		require.Equal(t, "", registry.lastAccept.Load())
	})

	t.Run("MirrorWithRepositoryPrefix", func(t *testing.T) {
		// Mirrors are tried before the registry itself, with
		// their repository prefix.
		registry := newTestOCIRegistry(t, "library/ubuntu")
		mirror := newTestOCIRegistry(t, "proxy-dockerhub/library/ubuntu")
		mirror.requireToken = true
		fetcher := model_fetch.NewOCIFetcher(map[string][]model_fetch.OCIRegistryMirror{
			registry.host: {{Host: mirror.host, RepositoryPrefix: "proxy-dockerhub"}},
		}, testOCIClient(registry, mirror))
		data, err := fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/blobs/"+testOCIDigest, model_fetch.EmptyCredentialSource)
		require.NoError(t, err)
		require.Equal(t, testOCIContents, data)
		require.Equal(t, int32(0), registry.requests.Load())
	})

	t.Run("FallThrough", func(t *testing.T) {
		// Any response of a mirror other than 200 causes the
		// next endpoint to be tried, including a 401 that
		// remains after the token was obtained.
		for _, statusCode := range []int{http.StatusNotFound, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusUnauthorized} {
			registry := newTestOCIRegistry(t, "library/ubuntu")
			mirror := newTestOCIRegistry(t, "library/ubuntu")
			mirror.statusCode = statusCode
			mirror.requireToken = statusCode == http.StatusUnauthorized
			fetcher := model_fetch.NewOCIFetcher(map[string][]model_fetch.OCIRegistryMirror{
				registry.host: {{Host: mirror.host}},
			}, testOCIClient(registry, mirror))
			data, err := fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/blobs/"+testOCIDigest, model_fetch.EmptyCredentialSource)
			require.NoError(t, err, statusCode)
			require.Equal(t, testOCIContents, data)
			require.NotZero(t, mirror.requests.Load(), statusCode)
			require.Equal(t, int32(1), registry.requests.Load(), statusCode)
		}
	})

	t.Run("AllEndpointsFail", func(t *testing.T) {
		// If no endpoint returns the contents, the error
		// should list what each of them answered.
		registry := newTestOCIRegistry(t, "library/ubuntu")
		registry.statusCode = http.StatusTooManyRequests
		mirror := newTestOCIRegistry(t, "library/ubuntu")
		mirror.statusCode = http.StatusNotFound
		fetcher := model_fetch.NewOCIFetcher(map[string][]model_fetch.OCIRegistryMirror{
			registry.host: {{Host: mirror.host}},
		}, testOCIClient(registry, mirror))
		_, err := fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/blobs/"+testOCIDigest, model_fetch.EmptyCredentialSource)
		require.EqualError(t, err, "rpc error: code = Internal desc = "+
			"Endpoint \"https://"+mirror.host+"/v2/library/ubuntu/blobs/"+testOCIDigest+"\": File not found, "+
			"Endpoint \"https://"+registry.host+"/v2/library/ubuntu/blobs/"+testOCIDigest+"\": Received unexpected HTTP response \"429 Too Many Requests\"")

		// If all endpoints report that the file does not
		// exist, NOT_FOUND is returned.
		registry.statusCode = http.StatusNotFound
		_, err = fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/blobs/"+testOCIDigest, model_fetch.EmptyCredentialSource)
		require.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("WrongContents", func(t *testing.T) {
		// Contents that don't match the digest should cause
		// reading them to fail, also if they are returned by a
		// mirror.
		registry := newTestOCIRegistry(t, "library/ubuntu")
		mirror := newTestOCIRegistry(t, "library/ubuntu")
		mirror.contents = "other contents"
		fetcher := model_fetch.NewOCIFetcher(map[string][]model_fetch.OCIRegistryMirror{
			registry.host: {{Host: mirror.host}},
		}, testOCIClient(registry, mirror))
		_, err := fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/blobs/"+testOCIDigest, model_fetch.EmptyCredentialSource)
		otherDigest := sha256.Sum256([]byte("other contents"))
		require.EqualError(t, err, "rpc error: code = InvalidArgument desc = Endpoint \"https://"+mirror.host+"/v2/library/ubuntu/blobs/"+testOCIDigest+"\" returned contents with SHA-256 hash "+hex.EncodeToString(otherDigest[:])+", while "+testOCIDigest[len("sha256:"):]+" was expected")
	})

	t.Run("RegistryDeniesAccess", func(t *testing.T) {
		// If the registry itself denies access, its error
		// should be returned as is, so that the builder can
		// explain how to provide credentials for it.
		registry := newTestOCIRegistry(t, "library/ubuntu")
		registry.statusCode = http.StatusForbidden
		mirror := newTestOCIRegistry(t, "library/ubuntu")
		mirror.statusCode = http.StatusNotFound
		fetcher := model_fetch.NewOCIFetcher(map[string][]model_fetch.OCIRegistryMirror{
			registry.host: {{Host: mirror.host}},
		}, testOCIClient(registry, mirror))
		_, err := fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/blobs/"+testOCIDigest, model_fetch.EmptyCredentialSource)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.EqualError(t, err, "rpc error: code = PermissionDenied desc = Received HTTP response \"403 Forbidden\"")
	})

	t.Run("RegistryRejectsCredentials", func(t *testing.T) {
		// If the registry rejects the credentials of the build,
		// the error should be returned as is, so that no result
		// is stored that depends on the credentials.
		registry := newTestOCIRegistry(t, "library/ubuntu")
		registry.statusCode = http.StatusForbidden
		fetcher := model_fetch.NewOCIFetcher(nil, testOCIClient(registry))
		_, err := fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/blobs/"+testOCIDigest, credentialSourceFunc(func(url *url.URL) (http.Header, error) {
			return http.Header{"Authorization": {"Bearer expired-token"}}, nil
		}))
		blobURL := "https://" + registry.host + "/v2/library/ubuntu/blobs/" + testOCIDigest
		require.EqualError(t, err, "rpc error: code = PermissionDenied desc = Received HTTP response \"403 Forbidden\" for \""+blobURL+"\", which was sent with credentials")
	})

	t.Run("Credentials", func(t *testing.T) {
		// Credentials of the build should only be obtained for
		// the registry, and not for its mirrors.
		registry := newTestOCIRegistry(t, "library/ubuntu")
		mirror := newTestOCIRegistry(t, "library/ubuntu")
		mirror.statusCode = http.StatusNotFound
		fetcher := model_fetch.NewOCIFetcher(map[string][]model_fetch.OCIRegistryMirror{
			registry.host: {{Host: mirror.host}},
		}, testOCIClient(registry, mirror))
		var requestedHosts []string
		data, err := fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/blobs/"+testOCIDigest, credentialSourceFunc(func(url *url.URL) (http.Header, error) {
			requestedHosts = append(requestedHosts, url.Host)
			return http.Header{"Authorization": {"Basic dXNlcjpwYXNz"}}, nil
		}))
		require.NoError(t, err)
		require.Equal(t, testOCIContents, data)
		require.Equal(t, []string{registry.host}, requestedHosts)
		require.Equal(t, "", mirror.authorization.Load())
		require.Equal(t, "Basic dXNlcjpwYXNz", registry.authorization.Load())
	})

	t.Run("CredentialsUnavailable", func(t *testing.T) {
		// If credentials can't be obtained for the registry,
		// the fetch should fail with that error, after the
		// mirrors were tried without credentials.
		registry := newTestOCIRegistry(t, "library/ubuntu")
		mirror := newTestOCIRegistry(t, "library/ubuntu")
		mirror.statusCode = http.StatusNotFound
		fetcher := model_fetch.NewOCIFetcher(map[string][]model_fetch.OCIRegistryMirror{
			registry.host: {{Host: mirror.host}},
		}, testOCIClient(registry, mirror))
		_, err := fetchAll(t, fetcher, "oci://"+registry.host+"/library/ubuntu/blobs/"+testOCIDigest, credentialSourceFunc(func(url *url.URL) (http.Header, error) {
			return nil, status.Error(codes.Unavailable, "Credential service unavailable")
		}))
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.ErrorContains(t, err, "Credential service unavailable")
		require.Equal(t, int32(1), mirror.requests.Load())
		require.Equal(t, int32(0), registry.requests.Load())
	})
}
