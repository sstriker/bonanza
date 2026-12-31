package analysis

import (
	"testing"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAddCredentialsHint(t *testing.T) {
	err := status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\"")

	t.Run("NoAccess", func(t *testing.T) {
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\". Credentials provided through auth, headers or URLs are not used, as they would be stored. The build has no credentials for pkg.example.org. Provide --credential_host=pkg.example.org, or if it was provided, see the warning of the client for why the credential service refused it"),
			addCredentialsHint(err, []string{"pkg.example.org"}, nil, []string{"pkg.example.org"}),
		)
	})

	t.Run("Mirrors", func(t *testing.T) {
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\". Credentials provided through auth, headers or URLs are not used, as they would be stored. The build has no credentials for mirror.example.org, pkg.example.org. Provide --credential_host for those that require them, or if they were provided, see the warnings of the client for why the credential service refused them"),
			addCredentialsHint(err, []string{"mirror.example.org", "pkg.example.org"}, nil, []string{"mirror.example.org", "pkg.example.org"}),
		)
	})

	t.Run("Access", func(t *testing.T) {
		// The response came from a host for which the build
		// has no credentials, as fetchers fail the execution if
		// the credentials of the build are rejected.
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\". The build has no credentials for mirror.example.org. Provide --credential_host=mirror.example.org, or if it was provided, see the warning of the client for why the credential service refused it"),
			addCredentialsHint(err, []string{"mirror.example.org", "pkg.example.org"}, []string{"pkg.example.org"}, nil),
		)
	})

	t.Run("UnusedCredentialsAndMirror", func(t *testing.T) {
		// A mirror for which no credentials were provided is
		// not named.
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\". Credentials provided through auth, headers or URLs are not used, as they would be stored. The build has no credentials for pkg.example.org. Provide --credential_host=pkg.example.org, or if it was provided, see the warning of the client for why the credential service refused it"),
			addCredentialsHint(err, []string{"mirror.example.org", "pkg.example.org"}, nil, []string{"pkg.example.org"}),
		)
	})

	t.Run("NoStarlarkCredentials", func(t *testing.T) {
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\". The build has no credentials for pkg.example.org. Provide --credential_host=pkg.example.org, or if it was provided, see the warning of the client for why the credential service refused it"),
			addCredentialsHint(err, []string{"pkg.example.org"}, nil, nil),
		)
	})

	t.Run("NotFound", func(t *testing.T) {
		// Hosts such as github.com answer 404 to requests
		// without credentials. Only hosts for which Starlark
		// code provided credentials are named.
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.NotFound, "File not found. Credentials provided through auth, headers or URLs are not used, as they would be stored. The build has no credentials for mirror.example.org. Provide --credential_host=mirror.example.org, or if it was provided, see the warning of the client for why the credential service refused it"),
			addCredentialsHint(status.Error(codes.NotFound, "File not found"), nil, []string{"github.com"}, []string{"mirror.example.org"}),
		)
	})
}

func TestGetFetchFailureError(t *testing.T) {
	unauthenticated := status.Error(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\"")
	notFound := status.Error(codes.NotFound, "File not found")
	mismatch := status.Error(codes.InvalidArgument, "File has hash 01, while 02 was expected")
	internal := status.Error(codes.Internal, "Received unexpected HTTP response \"500 Internal Server Error\"")
	hosts := []string{"github.com", "mirror.example.org"}
	authorizedHosts := []string{"github.com"}
	unusedHint := ". Credentials provided through auth, headers or URLs are not used, as they would be stored. The build has no credentials for mirror.example.org. Provide --credential_host=mirror.example.org, or if it was provided, see the warning of the client for why the credential service refused it"

	t.Run("NoStarlarkCredentials", func(t *testing.T) {
		// Without credentials provided by Starlark code, a 404
		// and any failure with allow_fail yield no file.
		require.NoError(t, getFetchFailureError(notFound, false, hosts, authorizedHosts, nil))
		require.NoError(t, getFetchFailureError(unauthenticated, true, hosts, authorizedHosts, nil))
		require.NoError(t, getFetchFailureError(mismatch, true, hosts, authorizedHosts, nil))
		testutil.RequireEqualStatus(t, mismatch, getFetchFailureError(mismatch, false, hosts, authorizedHosts, nil))
	})

	t.Run("CredentialsUsed", func(t *testing.T) {
		// If the build has credentials for the hosts for which
		// Starlark code provided them, those were used.
		require.NoError(t, getFetchFailureError(notFound, false, hosts, authorizedHosts, []string{"github.com"}))
		require.NoError(t, getFetchFailureError(unauthenticated, true, hosts, authorizedHosts, []string{"github.com"}))
	})

	t.Run("CredentialsNotUsed", func(t *testing.T) {
		// 401 and 403 are reported even with allow_fail.
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Received HTTP response \"401 Unauthorized\""+unusedHint),
			getFetchFailureError(unauthenticated, true, hosts, authorizedHosts, []string{"mirror.example.org"}),
		)
		// 404 and checksum mismatches only without allow_fail.
		require.NoError(t, getFetchFailureError(notFound, true, hosts, authorizedHosts, []string{"mirror.example.org"}))
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.NotFound, "File not found"+unusedHint),
			getFetchFailureError(notFound, false, hosts, authorizedHosts, []string{"mirror.example.org"}),
		)
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "File has hash 01, while 02 was expected"+unusedHint),
			getFetchFailureError(mismatch, false, hosts, authorizedHosts, []string{"mirror.example.org"}),
		)
		// Other failures are unrelated to credentials.
		testutil.RequireEqualStatus(t, internal, getFetchFailureError(internal, false, hosts, authorizedHosts, []string{"mirror.example.org"}))
	})
}
