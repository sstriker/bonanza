package credentials_test

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"testing"
	"time"

	"bonanza.build/pkg/credentials"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/auth"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// newMetadataAuthorizer creates an authorizer that permits requests
// whose private authentication metadata has a given value for "role".
func newMetadataAuthorizer(role string) auth.Authorizer {
	return authorizerFunc(func(ctx context.Context) bool {
		private, ok := auth.AuthenticationMetadataFromContext(ctx).GetRaw()["private"].(map[string]any)
		return ok && private["role"] == role
	})
}

type authorizerFunc func(ctx context.Context) bool

func (f authorizerFunc) Authorize(ctx context.Context, instanceNames []digest.InstanceName) []error {
	errs := make([]error, len(instanceNames))
	for i := range errs {
		if !f(ctx) {
			errs[i] = status.Error(codes.PermissionDenied, "Permission denied")
		}
	}
	return errs
}

func contextWithRole(t *testing.T, role string) context.Context {
	metadata, err := auth.NewAuthenticationMetadataFromRaw(map[string]any{
		"private": map[string]any{"role": role},
	})
	require.NoError(t, err)
	return auth.NewContextWithAuthenticationMetadata(context.Background(), metadata)
}

func headerValues(response *credentials_pb.GetCredentialsResponse) http.Header {
	headers := http.Header{}
	for _, header := range response.GetHeaders() {
		for _, value := range header.GetValues() {
			headers.Add(header.GetName(), value)
		}
	}
	return headers
}

func TestServer(t *testing.T) {
	ctrl := gomock.NewController(t)

	clock := NewMockClock(ctrl)
	signingKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	server := credentials.NewServer(
		clock,
		time.Hour,
		5*time.Minute,
		[]credentials.HostPolicy{
			{
				Hosts:            []string{"github.com", "*.internal.example.com"},
				BuildAuthorizer:  newMetadataAuthorizer("developer"),
				WorkerAuthorizer: newMetadataAuthorizer("fetcher"),
			},
		},
		map[string]http.Header{
			"artifacts.internal.example.com": {"Authorization": {"Bearer server-token"}},
			"internal.example.com":           {"Authorization": {"Bearer domain-token"}},
			"unlisted.example.org":           {"Authorization": {"Bearer unlisted-token"}},
		},
		signingKey,
		newMetadataAuthorizer("builder"),
	)
	developerCtx := contextWithRole(t, "developer")
	fetcherCtx := contextWithRole(t, "fetcher")

	createGrantResponse := func(t *testing.T, ctx context.Context, lifetime time.Duration) *credentials_pb.CreateGrantResponse {
		clock.EXPECT().Now().Return(time.Unix(1000, 0))
		response, err := server.CreateGrant(ctx, credentials_pb.CreateGrantRequest_builder{
			HostCredentials: []*credentials_pb.HostCredentials{
				credentials_pb.HostCredentials_builder{
					Host: "github.com",
					Headers: []*credentials_pb.Header{
						credentials_pb.Header_builder{
							Name:   "Authorization",
							Values: []string{"Basic client-token"},
						}.Build(),
					},
				}.Build(),
			},
			Lifetime: durationpb.New(lifetime),
		}.Build())
		require.NoError(t, err)
		require.Len(t, response.GetGrant(), 32)
		return response
	}
	createGrant := func(t *testing.T, ctx context.Context, lifetime time.Duration) []byte {
		return createGrantResponse(t, ctx, lifetime).GetGrant()
	}
	// requireSignedAuthorization requires that a statement is
	// signed, lists the provided hosts and expires at the provided
	// time.
	requireSignedAuthorization := func(t *testing.T, authorizationData, signature []byte, hosts []string, expirationTime time.Time) {
		t.Helper()
		require.True(t, ed25519.Verify(signingKey.Public().(ed25519.PublicKey), authorizationData, signature))
		var authorization credentials_pb.Authorization
		require.NoError(t, proto.Unmarshal(authorizationData, &authorization))
		require.Equal(t, hosts, authorization.GetHosts())
		require.True(t, expirationTime.Equal(authorization.GetExpirationTime().AsTime()))
	}
	// requireAuthorization requires that a grant comes with a
	// signed statement listing the provided hosts, which expires
	// after the authorization lifetime.
	requireAuthorization := func(t *testing.T, response *credentials_pb.CreateGrantResponse, hosts []string) {
		t.Helper()
		requireSignedAuthorization(t, response.GetAuthorization(), response.GetAuthorizationSignature(), hosts, time.Unix(1000, 0).Add(5*time.Minute))
	}
	getCredentials := func(ctx context.Context, grant []byte, uri string) (*credentials_pb.GetCredentialsResponse, error) {
		clock.EXPECT().Now().Return(time.Unix(1100, 0))
		return server.GetCredentials(ctx, credentials_pb.GetCredentialsRequest_builder{
			Grant: grant,
			Uri:   uri,
		}.Build())
	}

	t.Run("UnknownGrant", func(t *testing.T) {
		_, err := server.GetCredentials(fetcherCtx, credentials_pb.GetCredentialsRequest_builder{
			Grant: []byte("unknown"),
			Uri:   "https://github.com/acme/app.tar.gz",
		}.Build())
		require.Equal(t, status.Error(codes.NotFound, "Grant is unknown or has expired"), err)
	})

	t.Run("ExpiredGrant", func(t *testing.T) {
		grant := createGrant(t, developerCtx, time.Minute)
		_, err := getCredentials(fetcherCtx, grant, "https://github.com/acme/app.tar.gz")
		require.Equal(t, status.Error(codes.NotFound, "Grant is unknown or has expired"), err)
	})

	grant := createGrant(t, developerCtx, 24*time.Hour)

	t.Run("ClientCredentials", func(t *testing.T) {
		// Credentials provided by the client are handed to
		// workers that the policy permits. The lifetime of the
		// grant is capped to the maximum.
		response, err := getCredentials(fetcherCtx, grant, "https://github.com/acme/app.tar.gz")
		require.NoError(t, err)
		require.Equal(t, http.Header{"Authorization": {"Basic client-token"}}, headerValues(response))
		require.True(t, time.Unix(1000, 0).Add(time.Hour).Equal(response.GetExpires().AsTime()))
	})

	t.Run("ServerCredentials", func(t *testing.T) {
		response, err := getCredentials(fetcherCtx, grant, "https://artifacts.internal.example.com/file")
		require.NoError(t, err)
		require.Equal(t, http.Header{"Authorization": {"Bearer server-token"}}, headerValues(response))
	})

	t.Run("NoCredentialsNeeded", func(t *testing.T) {
		// Hosts for which no credentials exist can be accessed
		// without them, regardless of the policy.
		response, err := getCredentials(contextWithRole(t, "other"), grant, "https://mirror.bazel.build/file")
		require.NoError(t, err)
		require.Empty(t, response.GetHeaders())
	})

	t.Run("WorkerNotPermitted", func(t *testing.T) {
		_, err := getCredentials(contextWithRole(t, "builder"), grant, "https://github.com/acme/app.tar.gz")
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Contains(t, err.Error(), "Worker is not permitted to receive credentials for host \"github.com\"")
	})

	t.Run("BuildNotPermitted", func(t *testing.T) {
		otherGrant := createGrant(t, contextWithRole(t, "fork"), time.Hour)
		_, err := getCredentials(fetcherCtx, otherGrant, "https://artifacts.internal.example.com/file")
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Contains(t, err.Error(), "Build is not permitted to obtain credentials for host \"artifacts.internal.example.com\"")
	})

	t.Run("NoPolicy", func(t *testing.T) {
		_, err := getCredentials(fetcherCtx, grant, "https://unlisted.example.org/file")
		require.Equal(t, status.Error(codes.PermissionDenied, "No policy permits handing out credentials for host \"unlisted.example.org\""), err)
	})

	t.Run("NonASCIIHost", func(t *testing.T) {
		// "İ" lower-cases to "i", but HTTP clients connect to
		// a punycode host instead.
		_, err := getCredentials(fetcherCtx, grant, "https://g\u0130thub.com/acme/app.tar.gz")
		require.Equal(t, status.Error(codes.InvalidArgument, "URI \"https://g\u0130thub.com/acme/app.tar.gz\" has a host name containing non-ASCII characters"), err)
	})

	t.Run("PlainHTTP", func(t *testing.T) {
		// Credentials are never handed out to be sent in plain
		// text, also not for hosts that need none.
		_, err := getCredentials(fetcherCtx, grant, "http://github.com/acme/app.tar.gz")
		require.Equal(t, status.Error(codes.InvalidArgument, "Credentials are only provided for HTTPS, while URI \"http://github.com/acme/app.tar.gz\" uses scheme \"http\""), err)
	})

	t.Run("SubdomainPatternDoesNotMatchDomain", func(t *testing.T) {
		// "*.internal.example.com" only matches subdomains, so
		// the credentials the server holds for the domain
		// itself are not handed out.
		_, err := getCredentials(fetcherCtx, grant, "https://internal.example.com/file")
		require.Equal(t, status.Error(codes.PermissionDenied, "No policy permits handing out credentials for host \"internal.example.com\""), err)
	})

	t.Run("Authorization", func(t *testing.T) {
		// The statement lists the hosts for which credentials
		// exist, either provided by the client or held by the
		// server, that the policy lets the build obtain. Hosts
		// that no policy lists are left out.
		requireAuthorization(t, createGrantResponse(t, developerCtx, time.Hour), []string{
			"artifacts.internal.example.com",
			"github.com",
		})
		requireAuthorization(t, createGrantResponse(t, contextWithRole(t, "fork"), time.Hour), nil)
	})

	t.Run("HostNamesAreCaseInsensitive", func(t *testing.T) {
		// Host names are converted to lower case, both when
		// credentials are provided and when they are requested.
		clock.EXPECT().Now().Return(time.Unix(1000, 0))
		response, err := server.CreateGrant(developerCtx, credentials_pb.CreateGrantRequest_builder{
			HostCredentials: []*credentials_pb.HostCredentials{
				credentials_pb.HostCredentials_builder{
					Host: "GitHub.com",
					Headers: []*credentials_pb.Header{
						credentials_pb.Header_builder{
							Name:   "Authorization",
							Values: []string{"Basic client-token"},
						}.Build(),
					},
				}.Build(),
			},
			Lifetime: durationpb.New(time.Hour),
		}.Build())
		require.NoError(t, err)
		requireAuthorization(t, response, []string{
			"artifacts.internal.example.com",
			"github.com",
		})

		credentials, err := getCredentials(fetcherCtx, response.GetGrant(), "https://GITHUB.COM/acme/app.tar.gz")
		require.NoError(t, err)
		require.Equal(t, http.Header{"Authorization": {"Basic client-token"}}, headerValues(credentials))
	})

	t.Run("RenewAuthorization", func(t *testing.T) {
		renew := func(ctx context.Context, grant []byte) (*credentials_pb.RenewAuthorizationResponse, error) {
			clock.EXPECT().Now().Return(time.Unix(1200, 0)).Times(2)
			return server.RenewAuthorization(ctx, credentials_pb.RenewAuthorizationRequest_builder{
				Grant: grant,
			}.Build())
		}

		// Builders obtain a new statement, which expires after
		// the authorization lifetime.
		response, err := renew(contextWithRole(t, "builder"), grant)
		require.NoError(t, err)
		requireSignedAuthorization(t, response.GetAuthorization(), response.GetAuthorizationSignature(), []string{
			"artifacts.internal.example.com",
			"github.com",
		}, time.Unix(1200, 0).Add(5*time.Minute))

		// Statements never outlive the grant.
		shortGrant := createGrant(t, developerCtx, 4*time.Minute)
		response, err = renew(contextWithRole(t, "builder"), shortGrant)
		require.NoError(t, err)
		requireSignedAuthorization(t, response.GetAuthorization(), response.GetAuthorizationSignature(), []string{
			"artifacts.internal.example.com",
			"github.com",
		}, time.Unix(1000, 0).Add(4*time.Minute))

		// Only builders may renew statements.
		_, err = server.RenewAuthorization(fetcherCtx, credentials_pb.RenewAuthorizationRequest_builder{
			Grant: grant,
		}.Build())
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Contains(t, err.Error(), "Caller is not permitted to renew credential authorizations")

		// Grants that are unknown can't be renewed.
		_, err = server.RenewAuthorization(contextWithRole(t, "builder"), credentials_pb.RenewAuthorizationRequest_builder{
			Grant: []byte("unknown"),
		}.Build())
		require.Equal(t, status.Error(codes.NotFound, "Grant is unknown or has expired"), err)
	})

	t.Run("RevokeGrant", func(t *testing.T) {
		// Revoked grants can no longer be used.
		revokedGrant := createGrant(t, developerCtx, time.Hour)
		_, err := server.RevokeGrant(context.Background(), credentials_pb.RevokeGrantRequest_builder{
			Grant: revokedGrant,
		}.Build())
		require.NoError(t, err)

		_, err = server.GetCredentials(fetcherCtx, credentials_pb.GetCredentialsRequest_builder{
			Grant: revokedGrant,
			Uri:   "https://github.com/acme/app.tar.gz",
		}.Build())
		require.Equal(t, status.Error(codes.NotFound, "Grant is unknown or has expired"), err)

		// Revoking grants that are not known succeeds.
		_, err = server.RevokeGrant(context.Background(), credentials_pb.RevokeGrantRequest_builder{
			Grant: revokedGrant,
		}.Build())
		require.NoError(t, err)

		// Other grants are not affected.
		_, err = getCredentials(fetcherCtx, grant, "https://github.com/acme/app.tar.gz")
		require.NoError(t, err)
	})

	t.Run("InvalidHostName", func(t *testing.T) {
		_, err := server.CreateGrant(developerCtx, credentials_pb.CreateGrantRequest_builder{
			HostCredentials: []*credentials_pb.HostCredentials{
				credentials_pb.HostCredentials_builder{Host: "github.com/acme"}.Build(),
			},
		}.Build())
		require.Equal(t, status.Error(codes.InvalidArgument, "Invalid host name \"github.com/acme\""), err)
	})

	t.Run("InvalidHeader", func(t *testing.T) {
		_, err := server.CreateGrant(developerCtx, credentials_pb.CreateGrantRequest_builder{
			HostCredentials: []*credentials_pb.HostCredentials{
				credentials_pb.HostCredentials_builder{
					Host: "github.com",
					Headers: []*credentials_pb.Header{
						credentials_pb.Header_builder{
							Name:   "Authorization",
							Values: []string{"Basic client-token\n"},
						}.Build(),
					},
				}.Build(),
			},
		}.Build())
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid credentials for host \"github.com\": Invalid value of header \"Authorization\""), err)
	})

	t.Run("NegativeLifetime", func(t *testing.T) {
		_, err := server.CreateGrant(developerCtx, credentials_pb.CreateGrantRequest_builder{
			Lifetime: durationpb.New(-time.Hour),
		}.Build())
		require.Equal(t, status.Error(codes.InvalidArgument, "Lifetime must not be negative"), err)
	})
}
