package integrationtest_test

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	"bonanza.build/pkg/bazelclient/credentialhelper"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// TestGitHubActions checks that bonanza_credential_service accepts the
// OpenID Connect tokens of GitHub Actions jobs, as obtained by
// bonanza_github_actions_credential_helper, and that host policies can
// check their claims.
//
// It can only run as part of a GitHub Actions job that has the
// "id-token: write" permission, with BONANZA_GITHUB_JWKS pointing to a
// copy of GitHub's JSON Web Key Set, which is why it is tagged
// "manual".
func TestGitHubActions(t *testing.T) {
	jwksPath := os.Getenv("BONANZA_GITHUB_JWKS")
	if jwksPath == "" {
		t.Skip("BONANZA_GITHUB_JWKS is not set, meaning that this test does not run in a GitHub Actions job")
	}
	repository := os.Getenv("GITHUB_REPOSITORY")
	require.NotEmpty(t, repository, "GITHUB_REPOSITORY is not set")
	require.NotEmpty(t, os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), "ACTIONS_ID_TOKEN_REQUEST_URL is not set, meaning that the job lacks the \"id-token: write\" permission")
	// resolvePath resolves a path relative to a directory, and
	// returns it as a string.
	resolvePath := func(directory *path.Builder, p string) (*path.Builder, string) {
		resolved, scopeWalker := directory.Join(path.VoidScopeWalker)
		require.NoError(t, path.Resolve(path.LocalFormat.NewParser(p), scopeWalker))
		resolvedString, err := path.LocalFormat.GetString(resolved)
		require.NoError(t, err)
		return resolved, resolvedString
	}

	// Paths of the binaries, relative to the root of the
	// workspace in the runfiles directory.
	runfilesRoot, _ := resolvePath(&path.EmptyBuilder, os.Getenv("TEST_SRCDIR"))
	runfilesRoot, _ = resolvePath(runfilesRoot, os.Getenv("TEST_WORKSPACE"))
	_, credentialServicePath := resolvePath(runfilesRoot, os.Getenv("CREDENTIAL_SERVICE_PATH"))
	_, helperPath := resolvePath(runfilesRoot, os.Getenv("CREDENTIAL_HELPER_PATH"))
	jwks, err := os.ReadFile(jwksPath)
	require.NoError(t, err)

	// UNIX socket paths are limited in length, so don't place it
	// in the test's temporary directory.
	stateDirectoryString, err := os.MkdirTemp("", "bonanza")
	require.NoError(t, err)
	defer os.RemoveAll(stateDirectoryString)
	stateDirectory, _ := resolvePath(&path.EmptyBuilder, stateDirectoryString)
	_, socketPath := resolvePath(stateDirectory, "credential_service.sock")
	credentialService := "unix://" + socketPath

	_, signingKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signingKeyDER, err := x509.MarshalPKCS8PrivateKey(signingKey)
	require.NoError(t, err)

	// Two hosts, one of which only builds of the repository in
	// which this job runs may obtain credentials for, while the
	// other requires another repository.
	newPolicy := func(host, repository string) map[string]any {
		return map[string]any{
			"hosts": []string{host},
			"buildAuthorizer": map[string]any{"jmespathExpression": map[string]any{
				"expression": "authenticationMetadata.private.repository == '" + repository + "'",
			}},
			"workerAuthorizer": map[string]any{"deny": map[string]any{}},
		}
	}
	configuration, err := json.Marshal(map[string]any{
		"grpcServers": []any{map[string]any{
			"listenPaths": []string{socketPath},
			"authenticationPolicy": map[string]any{"jwt": map[string]any{
				"jwksInline":             json.RawMessage(jwks),
				"maximumCacheSize":       100,
				"cacheReplacementPolicy": "LEAST_RECENTLY_USED",
				"claimsValidationJmespathExpression": map[string]any{
					"expression": "payload.iss == 'https://token.actions.githubusercontent.com' && payload.aud == '" + credentialService + "'",
				},
				"metadataExtractionJmespathExpression": map[string]any{
					"expression": "{private: {repository: payload.repository}}",
				},
			}},
		}},
		"maximumGrantLifetime":           "3600s",
		"authorizationSigningPrivateKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: signingKeyDER})),
		// The test doesn't renew statements.
		"builderAuthorizer": map[string]any{"deny": map[string]any{}},
		"hostPolicies": []any{
			newPolicy("first.example.com", repository),
			newPolicy("second.example.com", repository+"-other"),
		},
	})
	require.NoError(t, err)
	_, configurationPath := resolvePath(stateDirectory, "bonanza_credential_service.json")
	require.NoError(t, os.WriteFile(configurationPath, configuration, 0o600))

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	service := exec.CommandContext(ctx, credentialServicePath, configurationPath)
	service.Stdout = os.Stdout
	service.Stderr = os.Stderr
	require.NoError(t, service.Start())
	defer service.Wait()
	defer service.Process.Kill()
	for {
		if _, err := os.Stat(socketPath); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("Credential service did not start")
		case <-time.After(100 * time.Millisecond):
		}
	}

	// The helper only returns a token for the URI of the
	// credential service.
	t.Setenv("BONANZA_CREDENTIAL_SERVICE", credentialService)
	provider, err := credentialhelper.NewProviderFromFlags([]string{helperPath}, 30*time.Second, time.Minute, path.LocalFormat.NewParser(stateDirectoryString), clock.SystemClock)
	require.NoError(t, err)
	credentialServiceURL, err := url.Parse(credentialService)
	require.NoError(t, err)

	request := credentials_pb.CreateGrantRequest_builder{
		HostCredentials: []*credentials_pb.HostCredentials{
			credentials_pb.HostCredentials_builder{
				Host: "first.example.com",
				Headers: []*credentials_pb.Header{
					credentials_pb.Header_builder{Name: "Authorization", Values: []string{"Bearer made-up"}}.Build(),
				},
			}.Build(),
			credentials_pb.HostCredentials_builder{
				Host: "second.example.com",
				Headers: []*credentials_pb.Header{
					credentials_pb.Header_builder{Name: "Authorization", Values: []string{"Bearer made-up"}}.Build(),
				},
			}.Build(),
		},
	}.Build()

	t.Run("WithHelper", func(t *testing.T) {
		connection, err := grpc.NewClient(
			credentialService,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithPerRPCCredentials(credentialhelper.NewGRPCCredentials(provider, credentialServiceURL)),
		)
		require.NoError(t, err)
		defer connection.Close()

		response, err := credentials_pb.NewCredentialsClient(connection).CreateGrant(ctx, request)
		require.NoError(t, err)
		require.True(t, ed25519.Verify(signingKey.Public().(ed25519.PublicKey), response.GetAuthorization(), response.GetAuthorizationSignature()))
		var authorization credentials_pb.Authorization
		require.NoError(t, proto.Unmarshal(response.GetAuthorization(), &authorization))
		require.Equal(t, []string{"first.example.com"}, authorization.GetHosts())
	})

	t.Run("WithoutHelper", func(t *testing.T) {
		connection, err := grpc.NewClient(credentialService, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer connection.Close()

		_, err = credentials_pb.NewCredentialsClient(connection).CreateGrant(ctx, request)
		require.Equal(t, codes.Unauthenticated, status.Code(err), err)
	})
}
